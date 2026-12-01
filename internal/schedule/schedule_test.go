package schedule

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/config"
)

func mustLoadLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%q) failed: %v", name, err)
	}
	return loc
}

func TestParseTimeOfDay(t *testing.T) {
	valid := []struct {
		in     string
		hour   int
		minute int
		str    string
	}{
		{"00:00", 0, 0, "00:00"},
		{"6:30", 6, 30, "06:30"},
		{"06:30", 6, 30, "06:30"},
		{"18:05", 18, 5, "18:05"},
		{"23:59", 23, 59, "23:59"},
		{" 07:00 ", 7, 0, "07:00"},
	}
	for _, tc := range valid {
		got, err := ParseTimeOfDay(tc.in)
		if err != nil {
			t.Errorf("ParseTimeOfDay(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got.Hour != tc.hour || got.Minute != tc.minute || got.String() != tc.str {
			t.Errorf("ParseTimeOfDay(%q) = %+v (%q), want %02d:%02d", tc.in, got, got.String(), tc.hour, tc.minute)
		}
	}

	invalid := []string{"", "24:00", "25:10", "06:60", "6:5", "-1:00", "06:30:00", "abc", "06:", ":30", "+6:30"}
	for _, in := range invalid {
		if got, err := ParseTimeOfDay(in); err == nil {
			t.Errorf("ParseTimeOfDay(%q) expected error, got %+v", in, got)
		}
	}
}

func TestDailyMultipleTimesSortingAndDedup(t *testing.T) {
	loc := mustLoadLocation(t, "America/New_York")
	sched, err := NewDaily([]string{"18:00", "06:30", "18:00", "12:15"}, loc)
	if err != nil {
		t.Fatalf("NewDaily failed: %v", err)
	}
	if got := sched.Spec(); got != "06:30, 12:15, 18:00" {
		t.Fatalf("expected sorted deduplicated spec '06:30, 12:15, 18:00', got %q", got)
	}

	// 05:00 -> 06:30 same day
	ref := time.Date(2026, 5, 10, 5, 0, 0, 0, loc)
	want := time.Date(2026, 5, 10, 6, 30, 0, 0, loc)
	if got := sched.Next(ref); !got.Equal(want) {
		t.Errorf("Next(%v) = %v, want %v", ref, got, want)
	}

	// Exact boundary 06:30:00 -> must advance to 12:15 same day (strictly after)
	ref = time.Date(2026, 5, 10, 6, 30, 0, 0, loc)
	want = time.Date(2026, 5, 10, 12, 15, 0, 0, loc)
	if got := sched.Next(ref); !got.Equal(want) {
		t.Errorf("Next(%v) = %v, want %v", ref, got, want)
	}

	// Between 12:15 and 18:00 -> 18:00 same day
	ref = time.Date(2026, 5, 10, 14, 0, 0, 0, loc)
	want = time.Date(2026, 5, 10, 18, 0, 0, 0, loc)
	if got := sched.Next(ref); !got.Equal(want) {
		t.Errorf("Next(%v) = %v, want %v", ref, got, want)
	}

	// After 18:00 -> 06:30 next day
	ref = time.Date(2026, 5, 10, 18, 0, 1, 0, loc)
	want = time.Date(2026, 5, 11, 6, 30, 0, 0, loc)
	if got := sched.Next(ref); !got.Equal(want) {
		t.Errorf("Next(%v) = %v, want %v", ref, got, want)
	}
}

func TestDSTSpringForwardNormalTime(t *testing.T) {
	// America/New_York springs forward on Sunday 2026-03-08 (02:00 EST -> 03:00 EDT).
	loc := mustLoadLocation(t, "America/New_York")
	sched, err := NewDaily([]string{"06:30"}, loc)
	if err != nil {
		t.Fatal(err)
	}

	// Saturday 2026-03-07 06:30 EST -> Sunday 2026-03-08 06:30 EDT (23h elapsed, same wall clock).
	sat := time.Date(2026, 3, 7, 6, 30, 0, 0, loc)
	next := sched.Next(sat)
	want := time.Date(2026, 3, 8, 6, 30, 0, 0, loc)
	if !next.Equal(want) {
		t.Fatalf("Next(%v) = %v, want %v", sat, next, want)
	}
	if delta := next.Sub(sat); delta != 23*time.Hour {
		t.Errorf("expected 23h across spring-forward, got %s", delta)
	}
	if next.Hour() != 6 || next.Minute() != 30 {
		t.Errorf("expected 06:30 local wall-clock, got %s", next.Format("15:04 MST"))
	}
}

func TestDSTSpringForwardGapTime(t *testing.T) {
	// America/New_York skips 02:00-02:59 on 2026-03-08; 02:30 does not exist.
	loc := mustLoadLocation(t, "America/New_York")
	sched, err := NewDaily([]string{"02:30"}, loc)
	if err != nil {
		t.Fatal(err)
	}

	// Just before gap at 01:45 EST -> must fire at transition instant 03:00:00 EDT (not skip the day!).
	beforeGap := time.Date(2026, 3, 8, 1, 45, 0, 0, loc)
	next := sched.Next(beforeGap)
	wantTransition := time.Date(2026, 3, 8, 3, 0, 0, 0, loc)
	if !next.Equal(wantTransition) {
		t.Fatalf("Next(%v) during spring-forward gap = %v, want %v", beforeGap, next, wantTransition)
	}
	if next.Sub(beforeGap) != 15*time.Minute {
		t.Errorf("expected 15m wait to 03:00 EDT, got %s", next.Sub(beforeGap))
	}

	// Once fired at 03:00:00 EDT, next run must be Monday 2026-03-09 02:30 EDT (no double-fire).
	afterFire := sched.Next(next)
	wantMon := time.Date(2026, 3, 9, 2, 30, 0, 0, loc)
	if !afterFire.Equal(wantMon) {
		t.Fatalf("Next(%v) after spring-forward fire = %v, want %v", next, afterFire, wantMon)
	}

	// If both 02:30 (gap) and 03:00 (post-gap) are scheduled, both collapse to 03:00 EDT once.
	both, err := NewDaily([]string{"02:30", "03:00"}, loc)
	if err != nil {
		t.Fatal(err)
	}
	first := both.Next(beforeGap)
	if !first.Equal(wantTransition) {
		t.Fatalf("both.Next(%v) = %v, want %v", beforeGap, first, wantTransition)
	}
	second := both.Next(first)
	if !second.Equal(wantMon) {
		t.Fatalf("both.Next(%v) = %v, want %v (must not double-fire at 03:00)", first, second, wantMon)
	}
}

func TestDSTSpringForwardHalfHourShift(t *testing.T) {
	// Australia/Lord_Howe has a 30-minute DST shift: 2026-10-04 02:00 +1030 -> 02:30 +11.
	loc := mustLoadLocation(t, "Australia/Lord_Howe")
	sched, err := NewDaily([]string{"02:15"}, loc)
	if err != nil {
		t.Fatal(err)
	}
	before := time.Date(2026, 10, 4, 1, 50, 0, 0, loc)
	next := sched.Next(before)
	want := time.Date(2026, 10, 4, 2, 30, 0, 0, loc)
	if !next.Equal(want) {
		t.Fatalf("Lord Howe spring-forward Next(%v) = %v, want %v", before, next, want)
	}
}

func TestDSTFallBackNormalAndAmbiguousTime(t *testing.T) {
	// America/New_York falls back on Sunday 2026-11-01 (01:59:59 EDT -> 01:00:00 EST).
	loc := mustLoadLocation(t, "America/New_York")

	// Normal 06:30 across fall-back: 25 hours elapsed, same local wall clock.
	morning, err := NewDaily([]string{"06:30"}, loc)
	if err != nil {
		t.Fatal(err)
	}
	sat := time.Date(2026, 10, 31, 6, 30, 0, 0, loc)
	sun := morning.Next(sat)
	wantSun := time.Date(2026, 11, 1, 6, 30, 0, 0, loc)
	if !sun.Equal(wantSun) {
		t.Fatalf("Next(%v) = %v, want %v", sat, sun, wantSun)
	}
	if delta := sun.Sub(sat); delta != 25*time.Hour {
		t.Errorf("expected 25h across fall-back, got %s", delta)
	}

	// Ambiguous 01:30 occurs twice on 2026-11-01 (05:30 UTC EDT and 06:30 UTC EST).
	// Must fire ONCE at first occurrence (01:30 EDT = 05:30 UTC), NOT again at 01:30 EST!
	ambig, err := NewDaily([]string{"01:30"}, loc)
	if err != nil {
		t.Fatal(err)
	}
	beforeFirst := time.Date(2026, 11, 1, 0, 45, 0, 0, loc) // 04:45 UTC
	first := ambig.Next(beforeFirst)
	wantFirstUTC := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC)
	if !first.Equal(wantFirstUTC) {
		t.Fatalf("ambiguous Next(%v) = %v (UTC %v), want UTC %v", beforeFirst, first, first.UTC(), wantFirstUTC)
	}

	// Immediately after firing (01:30:01 EDT = 05:30:01 UTC): must advance to Monday 01:30 EST, not 01:30 EST Sunday.
	afterFirst := ambig.Next(first.Add(time.Second))
	wantMon := time.Date(2026, 11, 2, 1, 30, 0, 0, loc)
	if !afterFirst.Equal(wantMon) {
		t.Fatalf("after first 01:30 EDT, Next = %v, want Monday %v", afterFirst, wantMon)
	}

	// Even during the repeated 01:15 EST hour (06:15 UTC): must still point to Monday 01:30 EST.
	secondHour := time.Date(2026, 11, 1, 6, 15, 0, 0, time.UTC).In(loc)
	afterSecondHour := ambig.Next(secondHour)
	if !afterSecondHour.Equal(wantMon) {
		t.Fatalf("during repeated hour %v, Next = %v, want Monday %v", secondHour, afterSecondHour, wantMon)
	}
}

func TestDSTFallBackAmbiguousEuropeLondon(t *testing.T) {
	// Europe/London falls back on Sunday 2026-10-25 (01:59:59 BST -> 01:00:00 GMT).
	// Go's time.Date(2026, 10, 25, 1, 30, 0, 0, loc) resolves to the later GMT instant (01:30 UTC),
	// so resolveWallClock must explicitly select the earlier BST occurrence (00:30 UTC).
	loc := mustLoadLocation(t, "Europe/London")
	sched, err := NewDaily([]string{"01:30"}, loc)
	if err != nil {
		t.Fatal(err)
	}

	// Starting at 00:45 BST (2026-10-24 23:45 UTC): must pick 01:30 BST (2026-10-25 00:30 UTC).
	beforeFirst := time.Date(2026, 10, 24, 23, 45, 0, 0, time.UTC).In(loc)
	first := sched.Next(beforeFirst)
	wantFirstUTC := time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC)
	if !first.Equal(wantFirstUTC) {
		t.Fatalf("Europe/London ambiguous Next(%v) = %v (UTC %v), want UTC %v (01:30 BST)",
			beforeFirst, first, first.UTC(), wantFirstUTC)
	}
	if name, _ := first.Zone(); name != "BST" {
		t.Errorf("expected BST zone for first occurrence, got %q", name)
	}

	// After firing at 01:30 BST (00:30:01 UTC): must advance to Monday 2026-10-26 01:30 GMT (not Sunday 01:30 GMT).
	afterFirst := sched.Next(first.Add(time.Second))
	wantMon := time.Date(2026, 10, 26, 1, 30, 0, 0, loc)
	if !afterFirst.Equal(wantMon) {
		t.Fatalf("after first 01:30 BST, Next = %v, want Monday %v", afterFirst, wantMon)
	}

	// During the repeated 01:15 GMT hour (01:15 UTC): must still point to Monday 01:30 GMT.
	secondHour := time.Date(2026, 10, 25, 1, 15, 0, 0, time.UTC).In(loc)
	if got := sched.Next(secondHour); !got.Equal(wantMon) {
		t.Fatalf("during repeated GMT hour %v, Next = %v, want Monday %v", secondHour, got, wantMon)
	}
}

func TestDSTSouthernHemisphere(t *testing.T) {
	// Pacific/Auckland springs forward last Sunday of Sept (2026-09-27: 02:00 NZST -> 03:00 NZDT)
	// and falls back first Sunday of April (2026-04-05: 03:00 NZDT -> 02:00 NZST).
	loc := mustLoadLocation(t, "Pacific/Auckland")
	sched, err := NewDaily([]string{"07:00"}, loc)
	if err != nil {
		t.Fatal(err)
	}

	// Fall-back in April (25h)
	beforeFall := time.Date(2026, 4, 4, 7, 0, 0, 0, loc)
	afterFall := sched.Next(beforeFall)
	if delta := afterFall.Sub(beforeFall); delta != 25*time.Hour {
		t.Errorf("Auckland fall-back delta = %s, want 25h (next=%v)", delta, afterFall)
	}

	// Spring-forward in September (23h)
	beforeSpring := time.Date(2026, 9, 26, 7, 0, 0, 0, loc)
	afterSpring := sched.Next(beforeSpring)
	if delta := afterSpring.Sub(beforeSpring); delta != 23*time.Hour {
		t.Errorf("Auckland spring-forward delta = %s, want 23h (next=%v)", delta, afterSpring)
	}
}

func TestTimezoneResolutionAndFromConfig(t *testing.T) {
	// Leading ":" POSIX TZ format supported.
	loc, err := ResolveLocation(":Europe/London")
	if err != nil {
		t.Fatalf("ResolveLocation(:Europe/London) failed: %v", err)
	}
	if loc.String() != "Europe/London" {
		t.Errorf("expected Europe/London, got %q", loc.String())
	}

	// Invalid timezone returns an error.
	if _, err := ResolveLocation("Mars/Olympus_Mons"); err == nil {
		t.Error("expected error for invalid timezone")
	}

	// TZ env var + OPENLEDE_RUN_AT takes precedence over default 6h interval.
	t.Setenv("TZ", "America/New_York")
	t.Setenv("OPENLEDE_RUN_AT", "06:30,18:00")
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	sched, err := FromConfig(cfg)
	if err != nil {
		t.Fatalf("FromConfig failed: %v", err)
	}
	if sched.Mode() != ModeDaily {
		t.Errorf("expected ModeDaily when OPENLEDE_RUN_AT set, got %q", sched.Mode())
	}
	if sched.Timezone() != "America/New_York" {
		t.Errorf("expected America/New_York, got %q", sched.Timezone())
	}
	if sched.Spec() != "06:30, 18:00" {
		t.Errorf("unexpected spec %q", sched.Spec())
	}

	// Reference time in UTC converts cleanly to America/New_York wall clock.
	// 2026-01-15 11:00 UTC is 06:00 EST -> next run is 06:30 EST (11:30 UTC).
	refUTC := time.Date(2026, 1, 15, 11, 0, 0, 0, time.UTC)
	next := sched.Next(refUTC)
	wantUTC := time.Date(2026, 1, 15, 11, 30, 0, 0, time.UTC)
	if !next.Equal(wantUTC) {
		t.Errorf("Next(%v) = %v (UTC %v), want UTC %v", refUTC, next, next.UTC(), wantUTC)
	}

	// Without run_at, falls back to interval mode honoring TZ.
	t.Setenv("OPENLEDE_RUN_AT", "")
	t.Setenv("TZ", "UTC")
	cfg, err = config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	sched, err = FromConfig(cfg)
	if err != nil {
		t.Fatalf("FromConfig interval failed: %v", err)
	}
	if sched.Mode() != ModeInterval || sched.Spec() != "6h" {
		t.Errorf("expected interval 6h, got mode=%q spec=%q", sched.Mode(), sched.Spec())
	}
}

func TestRunLoopDeterministicAndNoDoubleFire(t *testing.T) {
	loc := mustLoadLocation(t, "America/New_York")
	sched, err := NewDaily([]string{"06:30", "18:00"}, loc)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 5, 10, 6, 0, 0, 0, loc)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var runs []time.Time
	var scheduled []time.Time
	var waitDurations []time.Duration

	waitStep := 0
	waitFn := func(_ context.Context, d time.Duration) bool {
		waitStep++
		waitDurations = append(waitDurations, d)
		switch waitStep {
		case 1:
			// Simulate timer waking up 5ms EARLY (06:29:59.995) — loop must recheck deadline
			// and wait out the remaining 5ms before running!
			now = now.Add(d - 5*time.Millisecond)
			return true
		case 2:
			// Remaining 5ms to reach exact 06:30:00 deadline.
			now = now.Add(d)
			return true
		case 3:
			// Advance to 18:00 normally.
			now = now.Add(d)
			return true
		default:
			// Stop after 2 scheduled runs.
			cancel()
			return false
		}
	}

	sched.runWithClock(
		ctx,
		true,
		func(_ context.Context) {
			runs = append(runs, now)
		},
		func(next time.Time) {
			scheduled = append(scheduled, next)
		},
		func() time.Time { return now },
		waitFn,
		0,
	)

	// Verify the early wakeup caused a second wait of exactly 5ms before running.
	if len(waitDurations) < 2 || waitDurations[1] != 5*time.Millisecond {
		t.Fatalf("expected 5ms remainder wait after early wakeup, got waits=%v", waitDurations)
	}

	// 1 immediate run (06:00) + 2 scheduled runs at exact deadlines (06:30:00, 18:00:00)
	wantRuns := []time.Time{
		time.Date(2026, 5, 10, 6, 0, 0, 0, loc),
		time.Date(2026, 5, 10, 6, 30, 0, 0, loc),
		time.Date(2026, 5, 10, 18, 0, 0, 0, loc),
	}
	if len(runs) != len(wantRuns) {
		t.Fatalf("expected %d runs, got %d: %v", len(wantRuns), len(runs), runs)
	}
	for i := range wantRuns {
		if !runs[i].Equal(wantRuns[i]) {
			t.Errorf("runs[%d] = %v, want %v", i, runs[i], wantRuns[i])
		}
	}
	// Scheduled notifications: startup (06:30), after first scheduled run (18:00), after second (next day 06:30)
	wantScheduled := []time.Time{
		time.Date(2026, 5, 10, 6, 30, 0, 0, loc),
		time.Date(2026, 5, 10, 18, 0, 0, 0, loc),
		time.Date(2026, 5, 11, 6, 30, 0, 0, loc),
	}
	if len(scheduled) != len(wantScheduled) {
		t.Fatalf("expected %d scheduled updates, got %d: %v", len(wantScheduled), len(scheduled), scheduled)
	}
	for i := range wantScheduled {
		if !scheduled[i].Equal(wantScheduled[i]) {
			t.Errorf("scheduled[%d] = %v, want %v", i, scheduled[i], wantScheduled[i])
		}
	}
}

func TestRunLoopRechecksDeadlineAfterBackwardClockStep(t *testing.T) {
	loc := mustLoadLocation(t, "America/New_York")
	sched, err := NewDaily([]string{"06:30"}, loc)
	if err != nil {
		t.Fatal(err)
	}

	// 30s before 06:30; during the final wait the wall clock steps back 1 hour to 05:30.
	now := time.Date(2026, 5, 10, 6, 29, 30, 0, loc)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var ranAt time.Time
	step := 0
	waitFn := func(_ context.Context, d time.Duration) bool {
		step++
		switch step {
		case 1:
			// Clock steps backward 1h during final 30s wait -> must NOT fire at 05:30!
			now = time.Date(2026, 5, 10, 5, 30, 0, 0, loc)
			return true
		case 2:
			// Subsequent capped/uncapped wait reaches 06:30:00.
			now = time.Date(2026, 5, 10, 6, 30, 0, 0, loc)
			return true
		default:
			cancel()
			return false
		}
	}

	sched.runWithClock(
		ctx,
		false,
		func(_ context.Context) {
			ranAt = now
		},
		nil,
		func() time.Time { return now },
		waitFn,
		time.Minute,
	)

	wantRun := time.Date(2026, 5, 10, 6, 30, 0, 0, loc)
	if !ranAt.Equal(wantRun) {
		t.Fatalf("expected run at %v after backward clock step, got %v", wantRun, ranAt)
	}
}

func TestRunLoopIntervalFixedPeriodCadenceAndOverdue(t *testing.T) {
	loc := time.UTC
	sched, err := NewInterval(6*time.Hour, loc)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 5, 10, 0, 0, 0, 0, loc)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var scheduled []time.Time
	runIdx := 0
	waitFn := func(_ context.Context, d time.Duration) bool {
		if runIdx >= 2 {
			cancel()
			return false
		}
		now = now.Add(d)
		return true
	}

	sched.runWithClock(
		ctx,
		false,
		func(_ context.Context) {
			runIdx++
			if runIdx == 1 {
				// First scheduled run at 06:00 takes 1h (finishes at 07:00).
				// Fixed-period cadence must still schedule next tick at 12:00 (not 13:00).
				now = now.Add(1 * time.Hour)
			} else if runIdx == 2 {
				// Second run at 12:00 takes 13h (finishes at 01:00 next day, past 18:00 and 00:00).
				// Overdue ticks must be skipped while preserving the 6h cadence -> 06:00 next day.
				now = now.Add(13 * time.Hour)
			}
		},
		func(next time.Time) {
			scheduled = append(scheduled, next)
		},
		func() time.Time { return now },
		waitFn,
		0,
	)

	wantScheduled := []time.Time{
		time.Date(2026, 5, 10, 6, 0, 0, 0, loc),
		time.Date(2026, 5, 10, 12, 0, 0, 0, loc),
		time.Date(2026, 5, 11, 6, 0, 0, 0, loc),
	}
	if len(scheduled) != len(wantScheduled) {
		t.Fatalf("expected %d scheduled timestamps, got %d: %v", len(wantScheduled), len(scheduled), scheduled)
	}
	for i := range wantScheduled {
		if !scheduled[i].Equal(wantScheduled[i]) {
			t.Errorf("scheduled[%d] = %v, want %v", i, scheduled[i], wantScheduled[i])
		}
	}
}

func TestRunLoopCappedWaitSliceHandlesWallClockJump(t *testing.T) {
	loc := mustLoadLocation(t, "America/New_York")
	sched, err := NewDaily([]string{"06:30"}, loc)
	if err != nil {
		t.Fatal(err)
	}

	// Start at 00:00; nextRun is 06:30 (6h30m away).
	now := time.Date(2026, 5, 10, 0, 0, 0, 0, loc)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var waitDurations []time.Duration
	var ranAt time.Time

	waitFn := func(_ context.Context, d time.Duration) bool {
		waitDurations = append(waitDurations, d)
		if len(waitDurations) == 1 {
			// Verify sleep was capped to maxWaitSlice (1m), not 6h30m.
			// Simulate VM resume / wall-clock jump to 06:29:30.
			now = time.Date(2026, 5, 10, 6, 29, 30, 0, loc)
			return true
		}
		if len(waitDurations) == 2 {
			// Second slice should be the remaining 30s to 06:30:00.
			now = now.Add(d)
			return true
		}
		cancel()
		return false
	}

	sched.runWithClock(
		ctx,
		false,
		func(_ context.Context) {
			ranAt = now
		},
		nil,
		func() time.Time { return now },
		waitFn,
		time.Minute,
	)

	if len(waitDurations) < 2 {
		t.Fatalf("expected at least 2 wait slices, got %v", waitDurations)
	}
	if waitDurations[0] != time.Minute {
		t.Errorf("first wait slice = %s, want 1m cap", waitDurations[0])
	}
	if waitDurations[1] != 30*time.Second {
		t.Errorf("second wait slice after wall-clock jump = %s, want 30s", waitDurations[1])
	}
	wantRun := time.Date(2026, 5, 10, 6, 30, 0, 0, loc)
	if !ranAt.Equal(wantRun) {
		t.Errorf("ranAt = %v, want %v", ranAt, wantRun)
	}
}

func TestFromConfigRejectsPunctuationRunAt(t *testing.T) {
	t.Setenv("OPENLEDE_RUN_AT", " , , ")
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := FromConfig(cfg); err == nil {
		t.Error("expected FromConfig to reject punctuation-only OPENLEDE_RUN_AT")
	}

	dir := t.TempDir()
	for _, tc := range []struct {
		name string
		yaml string
	}{
		{"scalar", "schedule:\n  run_at: \",,\"\n"},
		{"sequence", "schedule:\n  run_at:\n    - \",,\"\n"},
	} {
		t.Setenv("OPENLEDE_RUN_AT", "")
		p := filepath.Join(dir, tc.name+".yaml")
		if err := os.WriteFile(p, []byte(tc.yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := FromConfig(cfg); err == nil {
			t.Errorf("expected FromConfig to reject punctuation-only YAML %s run_at", tc.name)
		}
	}
}
