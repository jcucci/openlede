package schedule

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jcucci/openlede/internal/config"
)

// Mode identifies how the scheduler computes the next run time.
type Mode string

const (
	ModeDaily    Mode = "daily"
	ModeInterval Mode = "interval"
)

// TimeOfDay represents a 24-hour local wall-clock time (HH:MM).
type TimeOfDay struct {
	Hour   int
	Minute int
}

// ParseTimeOfDay parses a 24-hour wall-clock time in "HH:MM" (or "H:MM") format.
func ParseTimeOfDay(raw string) (TimeOfDay, error) {
	s := strings.TrimSpace(raw)
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return TimeOfDay{}, fmt.Errorf("invalid run_at time %q: expected HH:MM (00:00-23:59)", raw)
	}
	if len(parts[0]) < 1 || len(parts[0]) > 2 || len(parts[1]) != 2 {
		return TimeOfDay{}, fmt.Errorf("invalid run_at time %q: expected HH:MM (00:00-23:59)", raw)
	}
	if !allASCII(parts[0]) || !allASCII(parts[1]) {
		return TimeOfDay{}, fmt.Errorf("invalid run_at time %q: expected numeric HH:MM", raw)
	}
	hour, err := strconv.Atoi(parts[0])
	if err != nil || hour < 0 || hour > 23 {
		return TimeOfDay{}, fmt.Errorf("invalid run_at hour in %q: expected 00-23", raw)
	}
	minute, err := strconv.Atoi(parts[1])
	if err != nil || minute < 0 || minute > 59 {
		return TimeOfDay{}, fmt.Errorf("invalid run_at minute in %q: expected 00-59", raw)
	}
	return TimeOfDay{Hour: hour, Minute: minute}, nil
}

func allASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

func (t TimeOfDay) String() string {
	return fmt.Sprintf("%02d:%02d", t.Hour, t.Minute)
}

func (t TimeOfDay) minutes() int {
	return t.Hour*60 + t.Minute
}

// ResolveLocation resolves an IANA timezone name (supporting an optional leading ":" per POSIX TZ).
// When tz is empty, time.Local is returned.
func ResolveLocation(tz string) (*time.Location, error) {
	tz = strings.TrimSpace(tz)
	if tz == "" {
		return time.Local, nil
	}
	tz = strings.TrimPrefix(tz, ":")
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("load timezone %q: %w", tz, err)
	}
	return loc, nil
}

// ResolveEnvLocation resolves the process timezone from the TZ environment variable,
// falling back to time.Local when TZ is unset or empty.
func ResolveEnvLocation() (*time.Location, error) {
	return ResolveLocation(os.Getenv("TZ"))
}

// Schedule computes upcoming ingestion run times either at daily wall-clock times
// (honoring a timezone) or on a fixed repeating interval.
type Schedule struct {
	mode     Mode
	times    []TimeOfDay
	interval time.Duration
	loc      *time.Location
}

// NewDaily constructs a wall-clock daily schedule from one or more HH:MM strings in loc.
// Entries are validated, deduplicated, and sorted in ascending order.
func NewDaily(rawTimes []string, loc *time.Location) (*Schedule, error) {
	if loc == nil {
		loc = time.Local
	}
	if len(rawTimes) == 0 {
		return nil, fmt.Errorf("daily schedule requires at least one run_at time")
	}
	seen := make(map[int]struct{}, len(rawTimes))
	times := make([]TimeOfDay, 0, len(rawTimes))
	for _, raw := range rawTimes {
		tod, err := ParseTimeOfDay(raw)
		if err != nil {
			return nil, err
		}
		key := tod.minutes()
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		times = append(times, tod)
	}
	slices.SortFunc(times, func(a, b TimeOfDay) int {
		return a.minutes() - b.minutes()
	})
	return &Schedule{
		mode:  ModeDaily,
		times: times,
		loc:   loc,
	}, nil
}

// NewInterval constructs a fixed repeating interval schedule.
func NewInterval(interval time.Duration, loc *time.Location) (*Schedule, error) {
	if interval <= 0 {
		return nil, fmt.Errorf("interval schedule duration must be positive, got %s", interval)
	}
	if loc == nil {
		loc = time.Local
	}
	return &Schedule{
		mode:     ModeInterval,
		interval: interval,
		loc:      loc,
	}, nil
}

// FromConfig builds the active Schedule from Config and the TZ environment variable.
// When cfg.Schedule.RunAt is non-empty, daily wall-clock scheduling takes precedence over Interval.
func FromConfig(cfg *config.Config) (*Schedule, error) {
	loc, err := ResolveEnvLocation()
	if err != nil {
		return nil, err
	}
	if len(cfg.Schedule.RunAt) > 0 {
		return NewDaily(cfg.Schedule.RunAt, loc)
	}
	return NewInterval(cfg.ScheduleDuration(), loc)
}

func (s *Schedule) Mode() Mode {
	return s.mode
}

func (s *Schedule) Location() *time.Location {
	return s.loc
}

func (s *Schedule) Timezone() string {
	return s.loc.String()
}

// Spec returns a concise human-readable specification of the schedule (e.g. "06:30, 18:00" or "6h").
func (s *Schedule) Spec() string {
	if s.mode == ModeDaily {
		parts := make([]string, len(s.times))
		for i, t := range s.times {
			parts[i] = t.String()
		}
		return strings.Join(parts, ", ")
	}
	return formatDurationShort(s.interval)
}

// Description returns a full human-readable summary suitable for startup logs.
func (s *Schedule) Description() string {
	if s.mode == ModeDaily {
		return fmt.Sprintf("daily at %s (%s)", s.Spec(), s.Timezone())
	}
	return fmt.Sprintf("every %s (%s)", s.Spec(), s.Timezone())
}

// Next returns the earliest scheduled run time strictly after ref, in the schedule's timezone.
func (s *Schedule) Next(ref time.Time) time.Time {
	localRef := ref.In(s.loc)
	if s.mode == ModeInterval {
		return localRef.Add(s.interval)
	}

	y, m, d := localRef.Date()
	// Check today, tomorrow, and the following day (handles any timezone/DST edge case).
	for dayOffset := 0; dayOffset <= 2; dayOffset++ {
		var earliest time.Time
		for _, tod := range s.times {
			candidate := resolveWallClock(y, m, d+dayOffset, tod, s.loc)
			if candidate.After(localRef) {
				if earliest.IsZero() || candidate.Before(earliest) {
					earliest = candidate
				}
			}
		}
		if !earliest.IsZero() {
			return earliest
		}
	}
	// Unreachable for valid daily schedules, but provide a safe fallback.
	return localRef.Add(24 * time.Hour)
}

// resolveWallClock converts (year, month, day, tod) in loc to a concrete instant.
//
// DST rules:
//   - Spring-forward gap (non-existent wall-clock time, e.g. 02:30 when clocks jump 02:00 -> 03:00):
//     time.Date produces a time whose wall-clock hour/minute does not match tod. We snap to the
//     exact DST transition instant (e.g. 03:00 EDT) so the daily run is never skipped and runs once.
//   - Fall-back overlap (ambiguous wall-clock time, e.g. 01:30 occurring twice):
//     Go's time.Date deterministically returns the first occurrence (e.g. 01:30 EDT), ensuring
//     a daily slot runs exactly once on fall-back days.
func resolveWallClock(year int, month time.Month, day int, tod TimeOfDay, loc *time.Location) time.Time {
	t := time.Date(year, month, day, tod.Hour, tod.Minute, 0, 0, loc)
	if t.Hour() == tod.Hour && t.Minute() == tod.Minute {
		return t
	}

	// Non-existent wall-clock time inside a spring-forward gap.
	// Pick the nearest zone boundary (within 24h), which is the exact transition instant.
	start, end := t.ZoneBounds()
	var transition time.Time
	var bestDist time.Duration
	if !start.IsZero() {
		d := t.Sub(start)
		if d < 0 {
			d = -d
		}
		if d <= 24*time.Hour {
			transition = start.In(loc)
			bestDist = d
		}
	}
	if !end.IsZero() {
		d := end.Sub(t)
		if d < 0 {
			d = -d
		}
		if d <= 24*time.Hour && (transition.IsZero() || d < bestDist) {
			transition = end.In(loc)
		}
	}
	if !transition.IsZero() {
		return transition
	}
	return t
}

const maxWaitSlice = time.Minute

// Run executes runFn on this schedule until ctx is cancelled.
// onScheduled (if non-nil) is invoked whenever the next scheduled run time is computed or updated.
func (s *Schedule) Run(ctx context.Context, runImmediately bool, runFn func(context.Context), onScheduled func(next time.Time)) {
	s.runWithClock(ctx, runImmediately, runFn, onScheduled, time.Now, waitTimer, maxWaitSlice)
}

func waitTimer(ctx context.Context, d time.Duration) bool {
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

func (s *Schedule) runWithClock(
	ctx context.Context,
	runImmediately bool,
	runFn func(context.Context),
	onScheduled func(next time.Time),
	nowFn func() time.Time,
	waitFn func(context.Context, time.Duration) bool,
	maxSlice time.Duration,
) {
	notify := func(next time.Time) {
		if onScheduled != nil {
			onScheduled(next)
		}
	}

	nextRun := s.Next(nowFn())
	notify(nextRun)

	if runImmediately {
		if ctx.Err() != nil {
			return
		}
		runFn(ctx)
		if ctx.Err() != nil {
			return
		}
		updated := s.Next(nowFn())
		if !updated.Equal(nextRun) {
			nextRun = updated
			notify(nextRun)
		}
	}

	for {
		delay := nextRun.Sub(nowFn())
		if delay > 0 {
			// Cap individual monotonic timer sleeps so host/VM suspend or NTP wall-clock jumps
			// cannot delay a daily wall-clock run by hours.
			if maxSlice > 0 && delay > maxSlice {
				if !waitFn(ctx, maxSlice) {
					return
				}
				continue
			}
			if !waitFn(ctx, delay) {
				return
			}
		}
		if ctx.Err() != nil {
			return
		}
		runFn(ctx)
		if ctx.Err() != nil {
			return
		}

		// Anchor at max(now, nextRun) so an early timer wakeup or sub-nanosecond job
		// cannot trigger the same wall-clock slot twice.
		anchor := nowFn()
		if anchor.Before(nextRun) {
			anchor = nextRun
		}
		nextRun = s.Next(anchor)
		notify(nextRun)
	}
}

func formatDurationShort(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
