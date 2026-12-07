package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/pipeline"
	"github.com/jcucci/openlede/internal/schedule"
	"github.com/jcucci/openlede/internal/store"
)

func TestDaemonSchedulerMultiUserFanOutAndDisabledSkip(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	var feedSrv *httptest.Server
	feedSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		switch r.URL.Path {
		case "/alice.xml":
			fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Alice Wire</title>
<item><title>Quantum Physics Discovery</title><link>%s/alice-1</link><description>Quantum physics breakthrough today.</description><pubDate>%s</pubDate></item>
</channel></rss>`, feedSrv.URL, now.Add(-15*time.Minute).Format(time.RFC1123Z))
		case "/bob.xml":
			fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Bob Wire</title>
<item><title>Championship Rugby Final</title><link>%s/bob-1</link><description>Rugby tournament championship highlights.</description><pubDate>%s</pubDate></item>
</channel></rss>`, feedSrv.URL, now.Add(-15*time.Minute).Format(time.RFC1123Z))
		case "/carol.xml":
			fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Carol Wire</title>
<item><title>Disabled User Story</title><link>%s/carol-1</link><description>Should never be fetched.</description><pubDate>%s</pubDate></item>
</channel></rss>`, feedSrv.URL, now.Add(-15*time.Minute).Format(time.RFC1123Z))
		default:
			fmt.Fprint(w, `<html><body><article><p>Open article content for multi-user fan-out testing with physics and rugby details.</p></article></body></html>`)
		}
	}))
	defer feedSrv.Close()

	dbPath := filepath.Join(t.TempDir(), "multiuser_fanout.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	bobID, err := st.CreateUser(ctx, store.User{ExternalSubject: "bob", DisplayName: "Bob", Role: store.UserRoleMember, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	carolID, err := st.CreateUser(ctx, store.User{ExternalSubject: "carol", DisplayName: "Carol", Role: store.UserRoleMember, Enabled: false})
	if err != nil {
		t.Fatal(err)
	}

	// Configure distinct sources and interests for Alice (user 1), Bob (enabled), and Carol (disabled).
	repoA := st.ForUser(store.DefaultUserID)
	repoB := st.ForUser(bobID)
	repoC := st.ForUser(carolID)

	if _, err := repoA.AddSource(ctx, store.Source{Name: "Alice Wire", URL: feedSrv.URL + "/alice.xml", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := repoA.AddInterest(ctx, nil, "Science", []string{"quantum", "physics"}, nil, 1.5, 0); err != nil {
		t.Fatal(err)
	}

	if _, err := repoB.AddSource(ctx, store.Source{Name: "Bob Wire", URL: feedSrv.URL + "/bob.xml", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := repoB.AddInterest(ctx, nil, "Sports", []string{"rugby", "championship"}, nil, 1.5, 0); err != nil {
		t.Fatal(err)
	}

	if _, err := repoC.AddSource(ctx, store.Source{Name: "Carol Wire", URL: feedSrv.URL + "/carol.xml", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := repoC.AddInterest(ctx, nil, "News", []string{"disabled"}, nil, 1.5, 0); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Ingest.FetchArticlePages = false
	cfg.Schedule.Interval = "6h"
	cfg.Schedule.MaxConcurrentUsers = 2

	sched, err := schedule.NewInterval(6*time.Hour, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	coord := newDaemonScheduler(cfg, st, sched)
	coord.newPipeline = func(c *config.Config, repo store.Repository, loc *time.Location) *pipeline.Pipeline {
		p := pipeline.New(c, repo)
		p.Location = loc
		p.Fetcher.AllowPrivateNetworks = true
		return p
	}

	if err := coord.runIngestForUsers(ctx, ""); err != nil {
		t.Fatalf("runIngestForUsers failed: %v", err)
	}

	edA, err := repoA.GetLatestEdition(ctx)
	if err != nil || edA == nil || len(edA.Stories) != 1 || !strings.Contains(edA.Stories[0].Title, "Quantum Physics") {
		t.Fatalf("Alice edition mismatch: (%+v, %v)", edA, err)
	}
	edB, err := repoB.GetLatestEdition(ctx)
	if err != nil || edB == nil || len(edB.Stories) != 1 || !strings.Contains(edB.Stories[0].Title, "Rugby Final") {
		t.Fatalf("Bob edition mismatch: (%+v, %v)", edB, err)
	}
	edC, err := repoC.GetLatestEdition(ctx)
	if err != nil || edC != nil {
		t.Fatalf("disabled user Carol must not receive an edition, got (%+v, %v)", edC, err)
	}
}

func TestDaemonSchedulerBoundedConcurrency(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	var active atomic.Int32
	var maxObserved atomic.Int32
	var hits atomic.Int32

	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := active.Add(1)
		for {
			prev := maxObserved.Load()
			if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
				break
			}
		}
		hits.Add(1)
		time.Sleep(60 * time.Millisecond)
		active.Add(-1)

		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Slow Feed</title>
<item><title>Topic %s</title><link>https://slow.example/%s</link><description>slow feed item</description><pubDate>%s</pubDate></item>
</channel></rss>`, r.URL.Path, r.URL.Path, now.Add(-10*time.Minute).Format(time.RFC1123Z))
	}))
	defer feedSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "bounded.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Create 3 additional enabled users (4 total enabled users) with max_concurrent_users = 2.
	userIDs := []int64{store.DefaultUserID}
	for i := 2; i <= 4; i++ {
		id, err := st.CreateUser(ctx, store.User{
			ExternalSubject: fmt.Sprintf("user-%d", i),
			DisplayName:     fmt.Sprintf("User %d", i),
			Role:            store.UserRoleMember,
			Enabled:         true,
		})
		if err != nil {
			t.Fatal(err)
		}
		userIDs = append(userIDs, id)
	}
	for _, uid := range userIDs {
		repo := st.ForUser(uid)
		if _, err := repo.AddSource(ctx, store.Source{Name: "Slow Feed", URL: fmt.Sprintf("%s/u%d.xml", feedSrv.URL, uid), Enabled: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.AddInterest(ctx, nil, "General", []string{"slow"}, nil, 1.0, 0); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.Default()
	cfg.Ingest.FetchArticlePages = false
	cfg.Schedule.MaxConcurrentUsers = 2

	sched, err := schedule.NewInterval(6*time.Hour, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	coord := newDaemonScheduler(cfg, st, sched)
	coord.newPipeline = func(c *config.Config, repo store.Repository, loc *time.Location) *pipeline.Pipeline {
		p := pipeline.New(c, repo)
		p.Location = loc
		p.Fetcher.AllowPrivateNetworks = true
		return p
	}

	if err := coord.runIngestForUsers(ctx, ""); err != nil {
		t.Fatalf("runIngestForUsers failed: %v", err)
	}
	if gotHits := hits.Load(); gotHits != 4 {
		t.Fatalf("expected all 4 users fetched, got %d hits", gotHits)
	}
	if peak := maxObserved.Load(); peak > 2 {
		t.Fatalf("bounded concurrency violated: maxObserved=%d, want <= 2", peak)
	} else if peak < 2 {
		t.Fatalf("expected concurrent fan-out up to 2 workers, got maxObserved=%d", peak)
	}
}

func TestDaemonSchedulerPerUserTimezones(t *testing.T) {
	ctx := context.Background()

	// Choose a deterministic instant right before Europe/London 06:30 (2026-06-15 05:30 UTC in BST = 06:30 BST),
	// while America/New_York is still 01:30 EDT (so New York's 06:30 EDT is 5 hours later at 10:30 UTC).
	londonLoc, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	nyLoc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}

	// Start clock 5 seconds before 06:30 BST (05:29:55 UTC).
	startUTC := time.Date(2026, 6, 15, 5, 29, 55, 0, time.UTC)

	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>TZ Feed</title>
<item><title>Morning Briefing Item</title><link>https://tz.example/item-1</link><description>morning news</description><pubDate>%s</pubDate></item>
</channel></rss>`, startUTC.Add(-time.Hour).Format(time.RFC1123Z))
	}))
	defer feedSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "tz.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Set User 1 (Alice) to America/New_York and create User 2 (Bob) in Europe/London.
	if err := st.UpdateUser(ctx, store.User{
		ID:          store.DefaultUserID,
		DisplayName: "Alice NY",
		Role:        store.UserRoleAdmin,
		Timezone:    "America/New_York",
		Enabled:     true,
	}); err != nil {
		t.Fatal(err)
	}
	bobID, err := st.CreateUser(ctx, store.User{
		ExternalSubject: "bob-london",
		DisplayName:     "Bob London",
		Role:            store.UserRoleMember,
		Timezone:        "Europe/London",
		Enabled:         true,
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, uid := range []int64{store.DefaultUserID, bobID} {
		repo := st.ForUser(uid)
		if _, err := repo.AddSource(ctx, store.Source{Name: "TZ Feed", URL: feedSrv.URL + "/feed.xml", Enabled: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.AddInterest(ctx, nil, "News", []string{"morning"}, nil, 1.0, 0); err != nil {
			t.Fatal(err)
		}
	}

	var clockMu sync.Mutex
	currentTime := startUTC
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentTime
	}
	setNow := func(tm time.Time) {
		clockMu.Lock()
		currentTime = tm
		clockMu.Unlock()
	}

	cfg := config.Default()
	cfg.Ingest.FetchArticlePages = false
	cfg.Schedule.RunAt = config.StringList{"06:30"}
	cfg.Schedule.RunImmediately = false

	baseSched, err := schedule.NewDaily([]string{"06:30"}, time.UTC)
	if err != nil {
		t.Fatal(err)
	}

	coord := newDaemonScheduler(cfg, st, baseSched)
	coord.tickSlice = 15 * time.Millisecond
	coord.nowFunc = getNow
	coord.newPipeline = func(c *config.Config, repo store.Repository, loc *time.Location) *pipeline.Pipeline {
		p := pipeline.New(c, repo)
		p.Location = loc
		p.Now = getNow
		p.Fetcher.AllowPrivateNetworks = true
		return p
	}

	daemonCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		coord.Run(daemonCtx, false, 0)
	}()

	// Wait for both users' initial SchedulerState to be persisted in their respective timezones.
	deadline := time.Now().Add(3 * time.Second)
	var schedA, schedB *store.SchedulerState
	for time.Now().Before(deadline) {
		schedA, _ = st.ForUser(store.DefaultUserID).GetSchedulerState(ctx)
		schedB, _ = st.ForUser(bobID).GetSchedulerState(ctx)
		if schedA != nil && schedB != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if schedA == nil || schedB == nil {
		cancel()
		<-done
		t.Fatalf("expected initial SchedulerState for both Alice and Bob, got A=%+v B=%+v", schedA, schedB)
	}
	wantA := time.Date(2026, 6, 15, 6, 30, 0, 0, nyLoc)
	wantB := time.Date(2026, 6, 15, 6, 30, 0, 0, londonLoc)
	if schedA.Timezone != "America/New_York" || !schedA.NextRunAt.Equal(wantA) {
		cancel()
		<-done
		t.Fatalf("Alice SchedulerState mismatch: got tz=%q next=%v, want tz=America/New_York next=%v", schedA.Timezone, schedA.NextRunAt, wantA)
	}
	if schedB.Timezone != "Europe/London" || !schedB.NextRunAt.Equal(wantB) {
		cancel()
		<-done
		t.Fatalf("Bob SchedulerState mismatch: got tz=%q next=%v, want tz=Europe/London next=%v", schedB.Timezone, schedB.NextRunAt, wantB)
	}

	// Advance clock to 06:30:01 BST (05:30:01 UTC): Bob is due, Alice is NOT due (01:30 EDT).
	setNow(time.Date(2026, 6, 15, 5, 30, 1, 0, time.UTC))

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if lr, _ := st.ForUser(bobID).GetLastRunStats(ctx); lr != nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	cancel()
	<-done

	lrB, _ := st.ForUser(bobID).GetLastRunStats(ctx)
	lrA, _ := st.ForUser(store.DefaultUserID).GetLastRunStats(ctx)
	if lrB == nil || lrB.EditionDate != "2026-06-15" || lrB.StoriesBuilt != 1 {
		t.Fatalf("expected Bob's scheduled 06:30 BST run to complete, got %+v", lrB)
	}
	if lrA != nil {
		t.Fatalf("Alice (America/New_York) must NOT run at Bob's 06:30 BST slot, got %+v", lrA)
	}
}

func TestDaemonSchedulerPerUserRemoteRefreshCoordination(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Remote Wire</title>
<item><title>Remote Refresh Item</title><link>https://remote.example/item-1</link><description>remote refresh story</description><pubDate>%s</pubDate></item>
</channel></rss>`, now.Add(-10*time.Minute).Format(time.RFC1123Z))
	}))
	defer feedSrv.Close()

	dbPath := filepath.Join(t.TempDir(), "remote_multiuser.db")
	stAgg, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stAgg.Close()
	stWeb, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stWeb.Close()

	bobID, err := stAgg.CreateUser(ctx, store.User{ExternalSubject: "bob", DisplayName: "Bob", Role: store.UserRoleMember, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, uid := range []int64{store.DefaultUserID, bobID} {
		repo := stAgg.ForUser(uid)
		if _, err := repo.AddSource(ctx, store.Source{Name: "Remote Wire", URL: feedSrv.URL + "/feed.xml", Enabled: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.AddInterest(ctx, nil, "Tech", []string{"remote"}, nil, 1.0, 0); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.Default()
	cfg.Ingest.FetchArticlePages = false
	cfg.Schedule.Interval = "6h"
	cfg.Schedule.RunImmediately = false

	sched, err := schedule.NewInterval(6*time.Hour, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	coord := newDaemonScheduler(cfg, stAgg, sched)
	coord.newPipeline = func(c *config.Config, repo store.Repository, loc *time.Location) *pipeline.Pipeline {
		p := pipeline.New(c, repo)
		p.Location = loc
		p.Fetcher.AllowPrivateNetworks = true
		return p
	}

	daemonCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		coord.Run(daemonCtx, false, 15*time.Millisecond)
	}()

	// Queue a remote refresh ONLY for Bob via the separate web store handle.
	if _, queued, err := stWeb.ForUser(bobID).RequestRefresh(ctx); err != nil || !queued {
		cancel()
		<-done
		t.Fatalf("Bob RequestRefresh failed: queued=%v err=%v", queued, err)
	}

	deadline := time.Now().Add(4 * time.Second)
	var bobLastRun *store.LastRunStats
	for time.Now().Before(deadline) {
		lr, _ := stWeb.ForUser(bobID).GetLastRunStats(ctx)
		req, _ := stWeb.ForUser(bobID).GetRefreshRequest(ctx)
		if lr != nil && req == nil {
			bobLastRun = lr
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	<-done

	if bobLastRun == nil || bobLastRun.StoriesBuilt != 1 {
		t.Fatalf("expected Bob's remote refresh to complete with 1 story, got %+v", bobLastRun)
	}
	// Alice must NOT have been refreshed by Bob's refresh trigger.
	if aliceLastRun, err := stWeb.ForUser(store.DefaultUserID).GetLastRunStats(ctx); err != nil || aliceLastRun != nil {
		t.Fatalf("Alice must not be refreshed by Bob's trigger, got (%+v, %v)", aliceLastRun, err)
	}
	if aliceEd, err := stWeb.ForUser(store.DefaultUserID).GetLatestEdition(ctx); err != nil || aliceEd != nil {
		t.Fatalf("Alice must not receive an edition from Bob's refresh, got (%+v, %v)", aliceEd, err)
	}
}

func TestDaemonSchedulerCancelWhileSemaphoreFullDoesNotDeadlock(t *testing.T) {
	ctx := context.Background()
	started := make(chan struct{}, 4)

	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(5 * time.Second):
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Slow</title></channel></rss>`)
	}))
	defer feedSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "cancel_sem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	for i := 2; i <= 3; i++ {
		id, err := st.CreateUser(ctx, store.User{
			ExternalSubject: fmt.Sprintf("u-%d", i),
			DisplayName:     fmt.Sprintf("U %d", i),
			Role:            store.UserRoleMember,
			Enabled:         true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.ForUser(id).AddSource(ctx, store.Source{Name: "Slow", URL: fmt.Sprintf("%s/u%d.xml", feedSrv.URL, id), Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.ForUser(store.DefaultUserID).AddSource(ctx, store.Source{Name: "Slow", URL: feedSrv.URL + "/u1.xml", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Ingest.FetchArticlePages = false
	cfg.Schedule.MaxConcurrentUsers = 1

	sched, err := schedule.NewInterval(6*time.Hour, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	coord := newDaemonScheduler(cfg, st, sched)
	coord.newPipeline = func(c *config.Config, repo store.Repository, loc *time.Location) *pipeline.Pipeline {
		p := pipeline.New(c, repo)
		p.Location = loc
		p.Fetcher.AllowPrivateNetworks = true
		return p
	}

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- coord.runIngestForUsers(runCtx, "")
	}()

	// Wait until worker 1 has filled the 1-slot semaphore, concurrently update location, then cancel.
	<-started
	nyLoc, _ := time.LoadLocation("America/New_York")
	coord.PipelineForUser(store.DefaultUserID).SetLocation(nyLoc)
	cancel()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("runIngestForUsers deadlocked on context cancellation while semaphore was full")
	}
}
