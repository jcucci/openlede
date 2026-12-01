package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/store"
)

func TestWebSecurityCSRFAndForms(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv, err := NewServer("OpenLede Test", st, nil, context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// Security headers + flash allowlist (arbitrary ?msg= must NOT render).
	req := httptest.NewRequest(http.MethodGet, "/?msg=SPOOFED_PHISHING", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / returned %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "SPOOFED_PHISHING") {
		t.Error("arbitrary ?msg= query param must not render in HTML")
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing expected security headers: %v", rec.Header())
	}

	// Cross-origin POST must be blocked by CSRF protection.
	form := url.Values{"name": {"Evil"}, "url": {"https://example.org/rss.xml"}}
	req = httptest.NewRequest(http.MethodPost, "/sources", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden for cross-origin POST, got %d", rec.Code)
	}

	// Same-origin POST with non-HTTP URL rejected with 400.
	badForm := url.Values{"name": {"Bad"}, "url": {"javascript:alert(1)"}}
	req = httptest.NewRequest(http.MethodPost, "/sources", strings.NewReader(badForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for javascript: source URL, got %d", rec.Code)
	}

	// Valid same-origin POST adds source and redirects.
	req = httptest.NewRequest(http.MethodPost, "/sources", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Errorf("expected 303 redirect on valid POST /sources, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Invalid parent_id on POST /interests rejected with 400 (must not silently create root topic).
	badInt := url.Values{"parent_id": {"not-a-number"}, "name": {"Rugby"}, "keywords": {"rugby"}}
	req = httptest.NewRequest(http.MethodPost, "/interests", strings.NewReader(badInt.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid parent_id, got %d", rec.Code)
	}
}

func TestWebStatusBarAndHealthSchedule(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv, err := NewServer("OpenLede Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// Before scheduler state is recorded, status bar is omitted.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if strings.Contains(rec.Body.String(), "status-bar") {
		t.Error("expected status-bar omitted when no scheduler state exists")
	}

	// Record a daily schedule in America/New_York and verify status bar + /healthz.
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	nextRun := time.Date(2026, 3, 8, 6, 30, 0, 0, loc)
	currentTime := time.Date(2026, 3, 8, 6, 0, 0, 0, loc)
	srv.nowFunc = func() time.Time { return currentTime }

	if err := st.SetSchedulerState(ctx, store.SchedulerState{
		Mode:      "daily",
		Spec:      "06:30, 18:00",
		Timezone:  "America/New_York",
		NextRunAt: nextRun,
	}); err != nil {
		t.Fatal(err)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	body := rec.Body.String()
	wantText := "Next edition: Sun, Mar 8, 06:30 EDT (daily at 06:30, 18:00)"
	if !strings.Contains(body, wantText) {
		t.Errorf("expected status bar to contain %q, got body snippet:\n%s", wantText, body)
	}

	// Recently past NextRunAt (e.g. during an active ingest pass) shows "in progress".
	currentTime = nextRun.Add(2 * time.Minute)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	wantInProgress := "Edition refresh in progress (daily at 06:30, 18:00)"
	if !strings.Contains(rec.Body.String(), wantInProgress) {
		t.Errorf("expected status bar to contain %q when recently past nextRun", wantInProgress)
	}

	// Stale NextRunAt (e.g. daemon stopped/crashed hours ago) hides the status bar.
	currentTime = nextRun.Add(2 * time.Hour)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if strings.Contains(rec.Body.String(), "status-bar") {
		t.Error("expected status-bar omitted when scheduler state is stale")
	}

	// Reset clock before verifying /healthz and interval formatting.
	currentTime = time.Date(2026, 3, 8, 6, 0, 0, 0, loc)

	// Verify /healthz exposes next_run_at and schedule metadata.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	var health map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode /healthz: %v", err)
	}
	if health["status"] != "ok" || health["schedule_mode"] != "daily" || health["schedule_spec"] != "06:30, 18:00" {
		t.Errorf("unexpected /healthz payload: %+v", health)
	}
	if health["next_run_at"] != nextRun.Format(time.RFC3339) {
		t.Errorf("unexpected next_run_at: got %v want %s", health["next_run_at"], nextRun.Format(time.RFC3339))
	}

	// Interval mode status bar formatting.
	if err := st.SetSchedulerState(ctx, store.SchedulerState{
		Mode:      "interval",
		Spec:      "6h",
		Timezone:  "UTC",
		NextRunAt: time.Date(2026, 3, 8, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sources", nil))
	wantInterval := "Next edition: Sun, Mar 8, 12:00 UTC (every 6h)"
	if !strings.Contains(rec.Body.String(), wantInterval) {
		t.Errorf("expected /sources status bar to contain %q", wantInterval)
	}
}
