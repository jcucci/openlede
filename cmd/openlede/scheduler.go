package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/pipeline"
	"github.com/jcucci/openlede/internal/schedule"
	"github.com/jcucci/openlede/internal/store"
)

const (
	defaultMaxConcurrentUsers = 4
	defaultSchedulerTickSlice = time.Minute
)

type trackedUserSchedule struct {
	user     store.User
	timezone string
	sched    *schedule.Schedule
	nextRun  time.Time
}

// daemonScheduler coordinates single-user and multi-user scheduled ingestion and remote
// refresh polling. When only a single local user is enabled (the zero-ops default), it
// runs inline with identical behavior and footprint to single-user mode. When multiple
// enabled users exist, it fans out per-user pipelines with bounded concurrency while
// honoring each user's timezone and independent refresh requests.
type daemonScheduler struct {
	cfg                *config.Config
	baseRepo           store.Repository
	baseSched          *schedule.Schedule
	maxConcurrentUsers int
	tickSlice          time.Duration
	nowFunc            func() time.Time
	newPipeline        func(cfg *config.Config, repo store.Repository, loc *time.Location) *pipeline.Pipeline

	mu            sync.Mutex
	pipelines     map[int64]*pipeline.Pipeline
	tracked       map[int64]*trackedUserSchedule
	schedInFlight map[int64]bool
	pollInFlight  map[int64]bool
}

func newDaemonScheduler(cfg *config.Config, baseRepo store.Repository, baseSched *schedule.Schedule) *daemonScheduler {
	maxUsers := defaultMaxConcurrentUsers
	if cfg != nil && cfg.Schedule.MaxConcurrentUsers > 0 {
		maxUsers = cfg.Schedule.MaxConcurrentUsers
	}
	return &daemonScheduler{
		cfg:                cfg,
		baseRepo:           baseRepo,
		baseSched:          baseSched,
		maxConcurrentUsers: maxUsers,
		tickSlice:          defaultSchedulerTickSlice,
		nowFunc:            time.Now,
		newPipeline: func(c *config.Config, repo store.Repository, loc *time.Location) *pipeline.Pipeline {
			p := pipeline.New(c, repo)
			p.Location = loc
			return p
		},
		pipelines:     make(map[int64]*pipeline.Pipeline),
		tracked:       make(map[int64]*trackedUserSchedule),
		schedInFlight: make(map[int64]bool),
		pollInFlight:  make(map[int64]bool),
	}
}

func (d *daemonScheduler) now() time.Time {
	if d.nowFunc != nil {
		return d.nowFunc()
	}
	return time.Now()
}

func (d *daemonScheduler) resolveUserLocation(u store.User) *time.Location {
	if tz := strings.TrimSpace(u.Timezone); tz != "" {
		if loc, err := schedule.ResolveLocation(tz); err == nil && loc != nil {
			return loc
		} else if err != nil {
			log.Printf("warning: user %d (%s) has invalid timezone %q (%v); falling back to %s",
				u.ID, u.ExternalSubject, tz, err, d.baseSched.Timezone())
		}
	}
	if d.baseSched != nil && d.baseSched.Location() != nil {
		return d.baseSched.Location()
	}
	return time.Local
}

func (d *daemonScheduler) scheduleForUser(u store.User) *schedule.Schedule {
	return d.baseSched.WithLocation(d.resolveUserLocation(u))
}

// PipelineForUser returns the cached per-user Pipeline instance for userID, creating one
// bound to baseRepo.ForUser(userID) and the user's timezone if not yet cached.
func (d *daemonScheduler) PipelineForUser(userID int64) *pipeline.Pipeline {
	if userID <= 0 {
		userID = store.DefaultUserID
	}
	loc := d.baseSched.Location()
	lookupCtx, cancel := context.WithTimeout(context.Background(), refreshPollTimeout)
	defer cancel()
	if u, err := d.baseRepo.GetUser(lookupCtx, userID); err == nil && u != nil {
		loc = d.resolveUserLocation(*u)
	}
	return d.pipelineForUserWithLoc(userID, loc)
}

func (d *daemonScheduler) pipelineForUserWithLoc(userID int64, loc *time.Location) *pipeline.Pipeline {
	if userID <= 0 {
		userID = store.DefaultUserID
	}
	d.mu.Lock()
	existing, ok := d.pipelines[userID]
	if !ok {
		p := d.newPipeline(d.cfg, d.baseRepo.ForUser(userID), loc)
		d.pipelines[userID] = p
		d.mu.Unlock()
		return p
	}
	d.mu.Unlock()
	existing.SetLocation(loc)
	return existing
}

// persistAIConfig publishes the aggregator's active AI configuration into shared storage so
// split-container web instances can show configured providers before the first run completes.
func (d *daemonScheduler) persistAIConfig(ctx context.Context) {
	if d == nil || d.baseRepo == nil || d.cfg == nil {
		return
	}
	if err := d.baseRepo.SetAIConfig(ctx, pipeline.ConfiguredAIStatusFromConfig(d.cfg)); err != nil && ctx.Err() == nil {
		log.Printf("warning: failed to persist aggregator AI config: %v", err)
	}
}

// PrepareInitialState clears stale "running" refresh flags and persists initial SchedulerState
// for all enabled users before starting the HTTP server in single-process `openlede run` mode.
func (d *daemonScheduler) PrepareInitialState(ctx context.Context) {
	d.persistAIConfig(ctx)
	users, err := d.baseRepo.ListUsers(ctx, true)
	if err != nil {
		log.Printf("warning: list enabled users for initial scheduler state: %v", err)
		return
	}
	now := d.now()
	for _, u := range users {
		userRepo := d.baseRepo.ForUser(u.ID)
		_ = userRepo.ClearRunningRefresh(ctx)
		uSched := d.scheduleForUser(u)
		next := uSched.Next(now)
		persistSchedulerState(ctx, userRepo, uSched, next)
	}
}

func (d *daemonScheduler) syncTrackedUsers(ctx context.Context, now time.Time) ([]*trackedUserSchedule, error) {
	users, err := d.baseRepo.ListUsers(ctx, true)
	if err != nil {
		return nil, err
	}

	activeIDs := make(map[int64]struct{}, len(users))
	for _, u := range users {
		activeIDs[u.ID] = struct{}{}
	}

	var removedIDs []int64
	d.mu.Lock()
	for id := range d.tracked {
		if _, ok := activeIDs[id]; !ok {
			delete(d.tracked, id)
			removedIDs = append(removedIDs, id)
		}
	}

	out := make([]*trackedUserSchedule, 0, len(users))
	type stateUpdate struct {
		userID int64
		sched  *schedule.Schedule
		next   time.Time
	}
	var updates []stateUpdate

	type pipeLocUpdate struct {
		pipe *pipeline.Pipeline
		loc  *time.Location
	}
	var pipeUpdates []pipeLocUpdate

	for _, u := range users {
		cur, exists := d.tracked[u.ID]
		if !exists || cur.timezone != u.Timezone {
			uSched := d.scheduleForUser(u)
			next := uSched.Next(now)
			cur = &trackedUserSchedule{
				user:     u,
				timezone: u.Timezone,
				sched:    uSched,
				nextRun:  next,
			}
			d.tracked[u.ID] = cur
			if pipe, ok := d.pipelines[u.ID]; ok {
				pipeUpdates = append(pipeUpdates, pipeLocUpdate{pipe: pipe, loc: uSched.Location()})
			}
			updates = append(updates, stateUpdate{userID: u.ID, sched: uSched, next: next})
		} else {
			cur.user = u
		}
		out = append(out, cur)
	}
	d.mu.Unlock()

	for _, pu := range pipeUpdates {
		pu.pipe.SetLocation(pu.loc)
	}

	for _, id := range removedIDs {
		_ = d.baseRepo.ForUser(id).ClearSchedulerState(ctx)
	}
	for _, upd := range updates {
		persistSchedulerState(ctx, d.baseRepo.ForUser(upd.userID), upd.sched, upd.next)
	}
	return out, nil
}

func logUserRunResult(runCtx context.Context, u store.User, multiUser bool, trigger string, stats pipeline.RunStats, err error) {
	prefix := ""
	if multiUser {
		prefix = fmt.Sprintf("[user %d:%s] ", u.ID, u.ExternalSubject)
	}
	if errors.Is(err, pipeline.ErrAlreadyRunning) {
		log.Printf("%s%s ingest skipped: another run is already in progress", prefix, trigger)
		return
	}
	if err != nil {
		if runCtx.Err() == nil {
			log.Printf("%s%s ingest failed: %v", prefix, trigger, err)
		}
		return
	}
	log.Printf("%sedition %s updated (%s): %d stories (%d summaries cached) from %d articles (%d sources ok, %d failed, %d paywalled skipped%s) in %s",
		prefix, stats.EditionDate, trigger, stats.StoriesBuilt, stats.SummariesReused, stats.ArticlesIngest,
		stats.SourcesFetched, stats.SourcesFailed, stats.PaywalledSkip, formatFunnelLogSuffix(stats), stats.Duration.Round(time.Millisecond))
}

func formatFunnelLogSuffix(stats pipeline.RunStats) string {
	var parts []string
	if stats.RecentArticlesEvaluated > 0 {
		parts = append(parts, fmt.Sprintf("%d/%d recent eligible", stats.EligibleArticles, stats.RecentArticlesEvaluated))
	}
	if prior := stats.PriorArticlesSkipped + stats.PriorStoriesSkipped; prior > 0 {
		parts = append(parts, fmt.Sprintf("%d prior skipped", prior))
	}
	if stats.DroppedByCaps > 0 {
		parts = append(parts, fmt.Sprintf("%d capped", stats.DroppedByCaps))
	}
	if len(parts) == 0 {
		return ""
	}
	return ", " + strings.Join(parts, ", ")
}

// Run executes the scheduled ingestion loop and (when pollInterval > 0) per-user remote
// refresh request polling until ctx is cancelled.
func (d *daemonScheduler) Run(ctx context.Context, runImmediately bool, pollInterval time.Duration) {
	sem := make(chan struct{}, d.maxConcurrentUsers)
	var workerWG sync.WaitGroup
	var pollWG sync.WaitGroup

	defer func() {
		pollWG.Wait()
		workerWG.Wait()

		clearCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		userIDs := make(map[int64]struct{})
		d.mu.Lock()
		for id := range d.tracked {
			userIDs[id] = struct{}{}
		}
		for id := range d.pipelines {
			userIDs[id] = struct{}{}
		}
		d.mu.Unlock()

		if users, err := d.baseRepo.ListUsers(clearCtx, false); err == nil {
			for _, u := range users {
				userIDs[u.ID] = struct{}{}
			}
		}
		if len(userIDs) == 0 {
			userIDs[store.DefaultUserID] = struct{}{}
		}
		for id := range userIDs {
			userRepo := d.baseRepo.ForUser(id)
			_ = userRepo.ClearSchedulerState(clearCtx)
			_ = userRepo.ClearRunningRefresh(clearCtx)
		}
	}()

	d.persistAIConfig(ctx)
	initialTracked, err := d.syncTrackedUsers(ctx, d.now())
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("warning: failed to list enabled users at startup: %v", err)
		}
		return
	}

	if pollInterval > 0 {
		for _, t := range initialTracked {
			_ = d.baseRepo.ForUser(t.user.ID).ClearRunningRefresh(ctx)
		}
	}

	if len(initialTracked) == 1 {
		t := initialTracked[0]
		wait := max(t.nextRun.Sub(d.now()).Round(time.Second), 0)
		log.Printf("scheduler started (%s); next run at %s (in %s)",
			t.sched.Description(), t.nextRun.Format("2006-01-02 15:04:05 MST"), wait)
	} else {
		log.Printf("multi-user scheduler started (%s; %d enabled users, max_concurrent_users=%d)",
			d.baseSched.Description(), len(initialTracked), d.maxConcurrentUsers)
	}

	if pollInterval > 0 {
		pollWG.Add(1)
		go func() {
			defer pollWG.Done()
			d.pollRefreshLoop(ctx, pollInterval, sem, &workerWG)
		}()
	}

	if runImmediately && len(initialTracked) > 0 && ctx.Err() == nil {
		d.runImmediateBatch(ctx, initialTracked, sem)
	}

	for {
		if ctx.Err() != nil {
			return
		}
		now := d.now()
		tracked, err := d.syncTrackedUsers(ctx, now)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("warning: failed to refresh enabled user list: %v", err)
			if !waitSchedulerSlice(ctx, min(d.tickSlice, 5*time.Second)) {
				return
			}
			continue
		}

		multiUser := len(tracked) > 1
		var due []*trackedUserSchedule
		d.mu.Lock()
		for _, t := range tracked {
			if !d.schedInFlight[t.user.ID] && !now.Before(t.nextRun) {
				due = append(due, t)
			}
		}
		d.mu.Unlock()

		if len(due) > 0 {
			if !multiUser && len(due) == 1 {
				// Single-user inline fast path: identical footprint to single-user mode.
				t := due[0]
				scheduledAt := t.nextRun
				pipe := d.pipelineForUserWithLoc(t.user.ID, t.sched.Location())
				stats, runErr := pipe.RunOnce(ctx)
				logUserRunResult(ctx, t.user, false, "scheduled", stats, runErr)
				if ctx.Err() != nil {
					return
				}
				next := t.sched.AdvanceAfterRun(scheduledAt, d.now())
				d.mu.Lock()
				t.nextRun = next
				d.mu.Unlock()
				persistSchedulerState(ctx, d.baseRepo.ForUser(t.user.ID), t.sched, next)
				wait := max(next.Sub(d.now()).Round(time.Second), 0)
				log.Printf("next scheduled run at %s (in %s)", next.Format("2006-01-02 15:04:05 MST"), wait)
				continue
			}

			// Multi-user bounded fan-out.
			for _, t := range due {
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					return
				}
				d.mu.Lock()
				d.schedInFlight[t.user.ID] = true
				scheduledAt := t.nextRun
				u := t.user
				uSched := t.sched
				d.mu.Unlock()

				workerWG.Add(1)
				go func(target *trackedUserSchedule, user store.User, userSched *schedule.Schedule, slot time.Time) {
					defer workerWG.Done()
					defer func() {
						d.mu.Lock()
						delete(d.schedInFlight, user.ID)
						d.mu.Unlock()
						<-sem
					}()

					pipe := d.pipelineForUserWithLoc(user.ID, userSched.Location())
					stats, runErr := pipe.RunOnce(ctx)
					logUserRunResult(ctx, user, true, "scheduled", stats, runErr)
					if ctx.Err() != nil {
						return
					}
					next := userSched.AdvanceAfterRun(slot, d.now())
					d.mu.Lock()
					if cur, ok := d.tracked[user.ID]; ok && cur == target {
						cur.nextRun = next
					}
					d.mu.Unlock()
					persistSchedulerState(ctx, d.baseRepo.ForUser(user.ID), userSched, next)
				}(t, u, uSched, scheduledAt)
			}
			continue
		}

		// Compute sleep until earliest upcoming scheduled run, capped at tickSlice.
		sleepFor := d.tickSlice
		now = d.now()
		d.mu.Lock()
		for _, t := range tracked {
			if d.schedInFlight[t.user.ID] {
				continue
			}
			delay := t.nextRun.Sub(now)
			if delay < sleepFor {
				sleepFor = delay
			}
		}
		d.mu.Unlock()
		if sleepFor <= 0 {
			sleepFor = 10 * time.Millisecond
		}
		if !waitSchedulerSlice(ctx, sleepFor) {
			return
		}
	}
}

func (d *daemonScheduler) runImmediateBatch(ctx context.Context, tracked []*trackedUserSchedule, sem chan struct{}) {
	if len(tracked) == 1 {
		t := tracked[0]
		pipe := d.pipelineForUserWithLoc(t.user.ID, t.sched.Location())
		stats, err := pipe.RunOnce(ctx)
		logUserRunResult(ctx, t.user, false, "scheduled", stats, err)
		if ctx.Err() != nil {
			return
		}
		updated := t.sched.Next(d.now())
		if !updated.Equal(t.nextRun) {
			d.mu.Lock()
			t.nextRun = updated
			d.mu.Unlock()
			persistSchedulerState(ctx, d.baseRepo.ForUser(t.user.ID), t.sched, updated)
		}
		return
	}

	var batchWG sync.WaitGroup
batchLoop:
	for _, t := range tracked {
		if ctx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break batchLoop
		}
		if ctx.Err() != nil {
			<-sem
			break
		}
		batchWG.Add(1)
		go func(target *trackedUserSchedule) {
			defer batchWG.Done()
			defer func() { <-sem }()

			pipe := d.pipelineForUserWithLoc(target.user.ID, target.sched.Location())
			stats, err := pipe.RunOnce(ctx)
			logUserRunResult(ctx, target.user, true, "scheduled", stats, err)
			if ctx.Err() != nil {
				return
			}
			updated := target.sched.Next(d.now())
			d.mu.Lock()
			changed := !updated.Equal(target.nextRun)
			if changed {
				target.nextRun = updated
			}
			d.mu.Unlock()
			if changed {
				persistSchedulerState(ctx, d.baseRepo.ForUser(target.user.ID), target.sched, updated)
			}
		}(t)
	}
	batchWG.Wait()
}

func (d *daemonScheduler) pollRefreshLoop(ctx context.Context, interval time.Duration, sem chan struct{}, workerWG *sync.WaitGroup) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	d.pollRefreshOnce(ctx, sem, workerWG)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.pollRefreshOnce(ctx, sem, workerWG)
		}
	}
}

func (d *daemonScheduler) pollRefreshOnce(ctx context.Context, sem chan struct{}, workerWG *sync.WaitGroup) {
	pollCtx, cancel := context.WithTimeout(ctx, refreshPollTimeout)
	users, err := d.baseRepo.ListUsers(pollCtx, true)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("warning: failed to list enabled users during refresh poll: %v", err)
		}
		return
	}
	multiUser := len(users) > 1
	for _, u := range users {
		if ctx.Err() != nil {
			return
		}
		d.mu.Lock()
		busy := d.pollInFlight[u.ID]
		d.mu.Unlock()
		if busy {
			continue
		}

		// Lock-free peek so idle users incur zero SQLite writes or worker goroutines.
		userRepo := d.baseRepo.ForUser(u.ID)
		peekCtx, peekCancel := context.WithTimeout(ctx, refreshPollTimeout)
		req, peekErr := userRepo.GetRefreshRequest(peekCtx)
		peekCancel()
		if peekErr != nil {
			if ctx.Err() == nil {
				log.Printf("warning: failed to poll refresh_requested for user %d: %v", u.ID, peekErr)
			}
			continue
		}
		if req == nil || req.State != store.RefreshStatePending {
			continue
		}

		// Try to acquire a bounded worker slot without blocking the poll loop.
		select {
		case sem <- struct{}{}:
		default:
			return
		}

		d.mu.Lock()
		if d.pollInFlight[u.ID] {
			d.mu.Unlock()
			<-sem
			continue
		}
		d.pollInFlight[u.ID] = true
		d.mu.Unlock()

		workerWG.Add(1)
		go func(user store.User, repo store.Repository, multi bool) {
			defer workerWG.Done()
			defer func() {
				d.mu.Lock()
				delete(d.pollInFlight, user.ID)
				d.mu.Unlock()
				<-sem
			}()

			pipe := d.pipelineForUserWithLoc(user.ID, d.resolveUserLocation(user))
			stats, ran, runErr := pipe.RunIfTriggered(ctx, func(claimCtx context.Context) (bool, error) {
				claimTimeoutCtx, claimCancel := context.WithTimeout(claimCtx, refreshPollTimeout)
				defer claimCancel()
				claimed, claimErr := repo.ClaimRefreshRequest(claimTimeoutCtx)
				if claimErr != nil || !claimed {
					return false, claimErr
				}
				if multi {
					log.Printf("[user %d:%s] remote refresh request claimed", user.ID, user.ExternalSubject)
				} else {
					log.Printf("remote refresh request claimed")
				}
				return true, nil
			})
			if !ran {
				if runErr != nil && ctx.Err() == nil {
					log.Printf("warning: failed to claim refresh_requested for user %d: %v", user.ID, runErr)
				}
				return
			}
			logUserRunResult(ctx, user, multi, "remote", stats, runErr)
		}(u, userRepo, multiUser)
	}
}

func waitSchedulerSlice(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// runIngestForUsers runs a one-shot ingestion pass for a specific user (by ID or external_subject)
// or fans out across all enabled users with bounded concurrency when userFilter is empty.
func (d *daemonScheduler) runIngestForUsers(ctx context.Context, userFilter string) error {
	d.persistAIConfig(ctx)
	var targets []store.User
	if filter := strings.TrimSpace(userFilter); filter != "" {
		var (
			u   *store.User
			err error
		)
		if id, parseErr := strconv.ParseInt(filter, 10, 64); parseErr == nil && id > 0 {
			u, err = d.baseRepo.GetUser(ctx, id)
		} else {
			u, err = d.baseRepo.GetUserBySubject(ctx, filter)
		}
		if err != nil {
			return err
		}
		if u == nil {
			return fmt.Errorf("user %q not found", filter)
		}
		targets = []store.User{*u}
	} else {
		var err error
		targets, err = d.baseRepo.ListUsers(ctx, true)
		if err != nil {
			return err
		}
		if len(targets) == 0 {
			return nil
		}
	}

	if len(targets) == 1 {
		u := targets[0]
		pipe := d.pipelineForUserWithLoc(u.ID, d.resolveUserLocation(u))
		stats, err := pipe.RunOnce(ctx)
		if err != nil {
			return err
		}
		log.Printf("edition %s ready: %d stories (%d summaries cached) from %d articles (%d sources ok, %d failed, %d paywalled skipped, %d fetch errors%s) in %s",
			stats.EditionDate, stats.StoriesBuilt, stats.SummariesReused, stats.ArticlesIngest,
			stats.SourcesFetched, stats.SourcesFailed, stats.PaywalledSkip, stats.FetchErrorSkip, formatFunnelLogSuffix(stats), stats.Duration.Round(time.Millisecond))
		return nil
	}

	sem := make(chan struct{}, d.maxConcurrentUsers)
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var errs []error

ingestLoop:
	for _, u := range targets {
		if ctx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break ingestLoop
		}
		if ctx.Err() != nil {
			<-sem
			break
		}
		wg.Add(1)
		go func(user store.User) {
			defer wg.Done()
			defer func() { <-sem }()

			pipe := d.pipelineForUserWithLoc(user.ID, d.resolveUserLocation(user))
			stats, err := pipe.RunOnce(ctx)
			if err != nil {
				errMu.Lock()
				errs = append(errs, fmt.Errorf("user %d (%s): %w", user.ID, user.ExternalSubject, err))
				errMu.Unlock()
				return
			}
			log.Printf("[user %d:%s] edition %s ready: %d stories (%d summaries cached) from %d articles (%d sources ok, %d failed, %d paywalled skipped, %d fetch errors%s) in %s",
				user.ID, user.ExternalSubject, stats.EditionDate, stats.StoriesBuilt, stats.SummariesReused, stats.ArticlesIngest,
				stats.SourcesFetched, stats.SourcesFailed, stats.PaywalledSkip, stats.FetchErrorSkip, formatFunnelLogSuffix(stats), stats.Duration.Round(time.Millisecond))
		}(u)
	}
	wg.Wait()
	return errors.Join(errs...)
}
