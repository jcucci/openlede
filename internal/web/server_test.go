package web

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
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

func TestWebTopicFilteringReadSavedAndSearch(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srcRNZ, err := st.AddSource(ctx, store.Source{Name: "RNZ Sport", URL: "https://rnz.example/sport.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	srcTech, err := st.AddSource(ctx, store.Source{Name: "Go Weekly", URL: "https://goweekly.example/rss.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}

	day1 := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)

	insertArt := func(srcID int64, u, title string, pub time.Time) store.Article {
		t.Helper()
		id, err := st.UpsertArticle(ctx, store.Article{
			SourceID: srcID, CanonicalURL: u, OriginalURL: u, Title: title,
			PublishedAt: pub, PaywallStatus: "free", ContentHash: "h:" + u, RelevanceScore: 4.0,
		})
		if err != nil {
			t.Fatal(err)
		}
		return store.Article{ID: id, CanonicalURL: u}
	}

	artArchive := insertArt(srcRNZ, "https://rnz.example/archive", "Archive All Blacks victory", day1)
	artRugby := insertArt(srcRNZ, "https://rnz.example/rugby", "All Blacks Eden Park squad", day2)
	artFootball := insertArt(srcRNZ, "https://rnz.example/football", "Football cup draw", day2)
	artGo := insertArt(srcTech, "https://goweekly.example/go", "Go SQLite FTS5 guide", day2)

	// Archived edition (2026-12-01)
	if err := st.SaveEdition(ctx, store.Edition{
		Date: "2026-12-01", GeneratedAt: day1, StoryCount: 1, ArticleCount: 1,
		Stories: []store.Story{{
			PrimaryTopic:    "Sports > Rugby > NZ All Blacks",
			Title:           "Archive All Blacks victory",
			BriefSummary:    "Historic test victory in Wellington.",
			DetailedSummary: "Full match breakdown from Wellington.",
			Score:           5.0,
			Provider:        "extractive",
			Articles:        []store.Article{artArchive},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Latest edition (2026-12-02)
	if err := st.SaveEdition(ctx, store.Edition{
		Date: "2026-12-02", GeneratedAt: day2, StoryCount: 3, ArticleCount: 3,
		Stories: []store.Story{
			{
				PrimaryTopic:    "Sports > Rugby > NZ All Blacks",
				Title:           "All Blacks Eden Park squad",
				BriefSummary:    "Squad named ahead of Saturday kickoff.",
				DetailedSummary: "Detailed rugby squad analysis.",
				Score:           5.0,
				Provider:        "extractive",
				Articles:        []store.Article{artRugby},
			},
			{
				PrimaryTopic:    "Sports > Football",
				Title:           "Football cup draw",
				BriefSummary:    "Group stage matchups announced.",
				DetailedSummary: "Full draw details for the tournament.",
				Score:           4.0,
				Provider:        "extractive",
				Articles:        []store.Article{artFootball},
			},
			{
				PrimaryTopic:    "Technology > Go",
				Title:           "Go SQLite FTS5 guide",
				BriefSummary:    "Fast search with <script>alert(1)</script> escaping test.",
				DetailedSummary: "How to safely index stories with FTS5 and escape <script>alert(1)</script>.",
				Score:           3.5,
				Provider:        "extractive",
				Articles:        []store.Article{artGo},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	edLatest, err := st.GetEdition(ctx, "2026-12-02")
	if err != nil || edLatest == nil || len(edLatest.Stories) != 3 {
		t.Fatalf("GetEdition(2026-12-02) failed: %+v err=%v", edLatest, err)
	}
	rugbyStoryID := edLatest.Stories[0].ID
	goStoryID := edLatest.Stories[2].ID

	srv, err := NewServer("OpenLede Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// 1. Edition view shows topic prefix pills and all stories.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / returned %d", rec.Code)
	}
	body := rec.Body.String()
	unescapedBody := html.UnescapeString(body)
	for _, want := range []string{
		`href="/?topic=Sports"`,
		`href="/?topic=Sports+%3E+Rugby"`,
		`href="/?topic=Sports+%3E+Rugby+%3E+NZ+All+Blacks"`,
		`href="/?topic=Technology"`,
		"All Blacks Eden Park squad",
		"Football cup draw",
		"Go SQLite FTS5 guide",
	} {
		if !strings.Contains(unescapedBody, want) {
			t.Errorf("expected GET / body to contain %q", want)
		}
	}

	// 2. Filtering by parent branch "Sports" includes Rugby + Football, excludes Technology.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/?topic=Sports", nil))
	body = rec.Body.String()
	if !strings.Contains(body, "All Blacks Eden Park squad") || !strings.Contains(body, "Football cup draw") {
		t.Error("expected Sports filter to include both Rugby and Football stories")
	}
	if strings.Contains(body, "Go SQLite FTS5 guide") {
		t.Error("expected Sports filter to exclude Technology story")
	}

	// 3. Filtering by deeper branch "Sports > Rugby" narrows further.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/?topic=Sports+%3E+Rugby", nil))
	body = rec.Body.String()
	if !strings.Contains(body, "All Blacks Eden Park squad") {
		t.Error("expected Sports > Rugby filter to include All Blacks story")
	}
	if strings.Contains(body, "Football cup draw") || strings.Contains(body, "Go SQLite FTS5 guide") {
		t.Error("expected Sports > Rugby filter to exclude Football and Technology stories")
	}

	// 4. Archived edition topic filtering keeps pill links on /editions/{date}.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/editions/2026-12-01?topic=Sports", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /editions/2026-12-01?topic=Sports returned %d", rec.Code)
	}
	body = html.UnescapeString(rec.Body.String())
	if !strings.Contains(body, "Archive All Blacks victory") || !strings.Contains(body, `href="/editions/2026-12-01?topic=Sports+%3E+Rugby"`) {
		t.Error("expected archived edition to show archive story and scoped topic pill URLs")
	}

	// 5. Cross-origin POST to read/save endpoints must be rejected by CSRF protection.
	for _, ep := range []struct {
		path string
		form url.Values
	}{
		{fmt.Sprintf("/stories/%d/read", rugbyStoryID), url.Values{"read": {"1"}}},
		{fmt.Sprintf("/stories/%d/save", rugbyStoryID), url.Values{"saved": {"1"}}},
	} {
		req := httptest.NewRequest(http.MethodPost, ep.path, strings.NewReader(ep.form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Origin", "https://evil.example")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("expected 403 for cross-origin POST %s, got %d", ep.path, rec.Code)
		}
	}

	// 6. Invalid form values and missing story IDs return 400 / 404.
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/stories/%d/read", rugbyStoryID), strings.NewReader("read=maybe"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid read value, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/stories/999999/save", strings.NewReader("saved=1"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("expected 404 for unknown story ID, got %d", rec.Code)
	}

	// 7. Open-redirect values in return_to must fall back to /stories/{id}.
	for _, badTarget := range []string{"https://evil.example/phish", "//evil.example/phish", `/\evil.example`, "javascript:alert(1)"} {
		form := url.Values{"read": {"1"}, "return_to": {badTarget}}
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/stories/%d/read", rugbyStoryID), strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		wantLoc := fmt.Sprintf("/stories/%d", rugbyStoryID)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != wantLoc {
			t.Errorf("return_to=%q expected 303 -> %q, got %d -> %q", badTarget, wantLoc, rec.Code, rec.Header().Get("Location"))
		}
	}

	// 8. Valid same-origin POST marks story read & saved and redirects to safe local return_to.
	readForm := url.Values{"read": {"1"}, "return_to": {"/?topic=Sports"}}
	req = httptest.NewRequest(http.MethodPost, fmt.Sprintf("/stories/%d/read", rugbyStoryID), strings.NewReader(readForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?topic=Sports" {
		t.Fatalf("expected 303 -> /?topic=Sports, got %d -> %q", rec.Code, rec.Header().Get("Location"))
	}

	saveForm := url.Values{"saved": {"1"}, "return_to": {fmt.Sprintf("/stories/%d", goStoryID)}}
	req = httptest.NewRequest(http.MethodPost, fmt.Sprintf("/stories/%d/save", goStoryID), strings.NewReader(saveForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != fmt.Sprintf("/stories/%d", goStoryID) {
		t.Fatalf("expected 303 -> story page, got %d -> %q", rec.Code, rec.Header().Get("Location"))
	}

	// Verify story detail page displays Saved badge and Unsave control.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d", goStoryID), nil))
	body = rec.Body.String()
	if !strings.Contains(body, "saved-badge") || !strings.Contains(body, "Unsave") {
		t.Error("expected story page to display saved badge and Unsave button")
	}

	// Verify edition filter=unread hides read rugby story, and filter=saved shows only saved Go story.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/?filter=unread", nil))
	body = rec.Body.String()
	if strings.Contains(body, "All Blacks Eden Park squad") {
		t.Error("expected ?filter=unread to hide read rugby story")
	}
	if !strings.Contains(body, "Football cup draw") || !strings.Contains(body, "Go SQLite FTS5 guide") {
		t.Error("expected ?filter=unread to keep unread stories")
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/?filter=saved", nil))
	body = rec.Body.String()
	if !strings.Contains(body, "Go SQLite FTS5 guide") || strings.Contains(body, "Football cup draw") {
		t.Error("expected ?filter=saved to show only saved Go story")
	}

	// 9. /search returns FTS5 results across archived & current editions with XSS-safe <mark> snippets.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/search?q=All+Blacks", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /search?q=All+Blacks returned %d", rec.Code)
	}
	body = rec.Body.String()
	if !strings.Contains(body, "Archive All Blacks victory") || !strings.Contains(body, "All Blacks Eden Park squad") {
		t.Error("expected /search?q=All+Blacks to return both archived (2026-12-01) and current (2026-12-02) stories")
	}
	if !strings.Contains(body, "<mark>") {
		t.Error("expected FTS5 search results to contain <mark> snippet highlight")
	}

	// Verify XSS escaping in highlighted FTS5 snippet.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/search?q=escaping", nil))
	body = rec.Body.String()
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Error("raw <script> tag must NEVER appear unescaped in search snippet HTML")
	}
	if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Error("expected escaped script text in search result snippet")
	}

	// Verify /search?saved=1 lists saved stories across editions without requiring q.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/search?saved=1", nil))
	body = rec.Body.String()
	if !strings.Contains(body, "Go SQLite FTS5 guide") || strings.Contains(body, "Football cup draw") {
		t.Error("expected /search?saved=1 to show only saved stories")
	}

	// Verify tricky FTS5 syntax query returns 200 OK cleanly.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, `/search?q=C%2B%2B+OR+%22unclosed`, nil))
	if rec.Code != http.StatusOK {
		t.Errorf("expected 200 OK for tricky FTS5 search query, got %d", rec.Code)
	}
}

func TestWebRemoteRefreshAndLastRunDisplay(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Serve-only mode (Pipeline == nil), matching the Portainer/Docker web container.
	srv, err := NewServer("OpenLede Homelab", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	currentTime := time.Date(2026, 3, 8, 6, 0, 0, 0, loc)
	srv.nowFunc = func() time.Time { return currentTime }
	h := srv.Handler()

	// Refresh Edition button must be visible even when Pipeline == nil.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(rec.Body.String(), `action="/ingest"`) || !strings.Contains(rec.Body.String(), "Refresh Edition") {
		t.Fatalf("expected Refresh Edition form in serve-only mode")
	}

	// Clicking Refresh Edition enqueues a pending refresh request in SQLite and redirects.
	postRefresh := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/ingest", nil)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		r := httptest.NewRecorder()
		h.ServeHTTP(r, req)
		return r
	}

	// Record scheduler state so next scheduled run is also visible.
	nextRun := time.Date(2026, 3, 8, 18, 0, 0, 0, loc)
	if err := st.SetSchedulerState(ctx, store.SchedulerState{
		Mode:      "daily",
		Spec:      "06:30, 18:00",
		Timezone:  "America/New_York",
		NextRunAt: nextRun,
	}); err != nil {
		t.Fatal(err)
	}

	// Use real clock for RequestRefresh/ClaimRefreshRequest freshness checks.
	nowReal := time.Now().In(loc)
	currentTime = nowReal
	nextRun = nowReal.Add(4 * time.Hour)
	if err := st.SetSchedulerState(ctx, store.SchedulerState{
		Mode:      "daily",
		Spec:      "06:30, 18:00",
		Timezone:  "America/New_York",
		NextRunAt: nextRun,
	}); err != nil {
		t.Fatal(err)
	}

	rec = postRefresh()
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?status=refresh_queued" {
		t.Fatalf("expected 303 -> /?status=refresh_queued, got %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// Status bar shows queued state + flash banner renders + /healthz reports refresh_state=pending.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/?status=refresh_queued", nil))
	body := rec.Body.String()
	if !strings.Contains(body, "Edition refresh requested") {
		t.Errorf("expected queued flash banner in HTML")
	}
	if !strings.Contains(body, "Edition refresh queued for aggregator") || !strings.Contains(body, "status-dot-pending") {
		t.Errorf("expected queued status bar indicator, got:\n%s", body)
	}
	if !strings.Contains(body, "Next scheduled run:") {
		t.Errorf("expected footer to show next scheduled run while refresh is queued")
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	var health map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode /healthz: %v", err)
	}
	if health["refresh_state"] != "pending" {
		t.Errorf("expected refresh_state=pending in /healthz, got %+v", health)
	}

	// Duplicate POST while pending returns refresh_already_queued.
	rec = postRefresh()
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?status=refresh_already_queued" {
		t.Fatalf("expected 303 -> /?status=refresh_already_queued, got %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// Aggregator claims request -> POST returns refresh_busy, header shows in progress.
	claimed, err := st.ClaimRefreshRequest(ctx)
	if err != nil || !claimed {
		t.Fatalf("ClaimRefreshRequest: claimed=%v err=%v", claimed, err)
	}
	rec = postRefresh()
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?status=refresh_busy" {
		t.Fatalf("expected 303 -> /?status=refresh_busy, got %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(rec.Body.String(), "Edition refresh in progress (daily at 06:30, 18:00)") ||
		!strings.Contains(rec.Body.String(), "status-dot-running") {
		t.Errorf("expected running status bar indicator")
	}
	if !strings.Contains(rec.Body.String(), "Next scheduled run:") {
		t.Errorf("expected footer to show next scheduled run while refresh is running before first completed run")
	}

	// Aggregator finishes: persists LastRunStats and clears running flag.
	completedAt := time.Date(2026, 3, 8, 6, 31, 0, 0, loc)
	if err := st.SetLastRunStats(ctx, store.LastRunStats{
		CompletedAt:    completedAt.UTC(),
		EditionDate:    "2026-03-08",
		StoriesBuilt:   5,
		ArticlesIngest: 14,
		SourcesOK:      4,
		SourcesFailed:  1,
		DurationMs:     2400,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.ClearRunningRefresh(ctx); err != nil {
		t.Fatal(err)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	body = rec.Body.String()
	wantShort := "Last run: Sun, Mar 8, 06:31 EDT (5 stories, 4 sources ok, 1 failed)"
	wantDetail := "Last ingestion: Sun, Mar 8, 06:31 EDT · 5 stories built · 4 sources ok, 1 failed"
	if !strings.Contains(body, wantShort) {
		t.Errorf("expected header to contain %q", wantShort)
	}
	if !strings.Contains(body, wantDetail) {
		t.Errorf("expected footer to contain %q", wantDetail)
	}
	if !strings.Contains(body, "site-footer") || !strings.Contains(body, "Next scheduled run:") {
		t.Errorf("expected site-footer with next scheduled run")
	}

	// /healthz exposes last_run and omits refresh_state once cleared.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	health = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode /healthz: %v", err)
	}
	if _, hasRefresh := health["refresh_state"]; hasRefresh {
		t.Errorf("expected refresh_state omitted after completion, got %+v", health)
	}
	lastRunMap, ok := health["last_run"].(map[string]any)
	if !ok || lastRunMap["ok"] != true || lastRunMap["stories_built"] != float64(5) || lastRunMap["sources_ok"] != float64(4) || lastRunMap["sources_failed"] != float64(1) {
		t.Errorf("unexpected last_run in /healthz: %+v", health["last_run"])
	}

	// Failed last run reports failure status without leaking internal/SQLite error details.
	if err := st.SetLastRunStats(ctx, store.LastRunStats{
		CompletedAt: completedAt.Add(time.Hour).UTC(),
		EditionDate: "2026-03-08",
		Error:       "sqlite /data/openlede.db <script>alert(1)</script> locked",
	}); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	body = rec.Body.String()
	if !strings.Contains(body, "Last run failed (Sun, Mar 8, 07:31 EDT)") {
		t.Errorf("expected failed last run in header")
	}
	if !strings.Contains(body, "Last ingestion failed (Sun, Mar 8, 07:31 EDT) — check aggregator logs") {
		t.Errorf("expected sanitized failure message in footer")
	}
	if strings.Contains(body, "/data/openlede.db") || strings.Contains(body, "<script>") {
		t.Errorf("internal error details must not be leaked in HTML")
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	health = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode failed /healthz: %v", err)
	}
	if strings.Contains(rec.Body.String(), "/data/openlede.db") || strings.Contains(rec.Body.String(), "<script>") {
		t.Errorf("internal error details must not be leaked in /healthz: %s", rec.Body.String())
	}
	lastRunMap, ok = health["last_run"].(map[string]any)
	if !ok || lastRunMap["ok"] != false {
		t.Errorf("expected last_run.ok=false in /healthz, got %+v", health["last_run"])
	}
}

func TestWebRemoteRefreshOfflineAggregatorWarning(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv, err := NewServer("OpenLede Homelab", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// Without scheduler_state, POST /ingest still queues the refresh but warns that the aggregator appears offline.
	req := httptest.NewRequest(http.MethodPost, "/ingest", nil)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?status=refresh_queued_offline" {
		t.Fatalf("expected 303 -> /?status=refresh_queued_offline, got %d %q", rec.Code, rec.Header().Get("Location"))
	}

	pending, err := st.GetRefreshRequest(ctx)
	if err != nil || pending == nil || pending.State != store.RefreshStatePending {
		t.Fatalf("expected pending refresh persisted even when aggregator offline, got (%+v, %v)", pending, err)
	}

	// Flash banner displays the offline warning message.
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/?status=refresh_queued_offline", nil))
	if !strings.Contains(getRec.Body.String(), "aggregator does not appear to be running") {
		t.Errorf("expected offline aggregator warning flash banner")
	}
}

func TestWebInterestsEditToggleAndCSRF(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sportsID, err := st.AddInterest(ctx, nil, "Sports", []string{"championship"}, nil, 1.0)
	if err != nil {
		t.Fatal(err)
	}
	rugbyID, err := st.AddInterest(ctx, &sportsID, "Rugby", []string{"rugby"}, []string{"nrl"}, 1.4)
	if err != nil {
		t.Fatal(err)
	}
	abID, err := st.AddInterest(ctx, &rugbyID, "NZ All Blacks", []string{"all blacks", "eden park"}, nil, 2.0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddInterest(ctx, nil, "Technology", []string{"golang"}, nil, 1.2); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer("OpenLede Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	postForm := func(path string, form url.Values, crossSite bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if crossSite {
			req.Header.Set("Sec-Fetch-Site", "cross-site")
			req.Header.Set("Origin", "https://evil.example")
		} else {
			req.Header.Set("Sec-Fetch-Site", "same-origin")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. GET /interests renders edit and toggle forms with current values.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/interests", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /interests returned %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		fmt.Sprintf(`action="/interests/%d"`, sportsID),
		fmt.Sprintf(`action="/interests/%d/toggle"`, sportsID),
		"Sports &gt; Rugby &gt; NZ All Blacks",
		"Active",
		"Save Changes",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected GET /interests HTML to contain %q", want)
		}
	}

	// 2. Cross-origin POSTs to edit and toggle endpoints are blocked by CSRF protection.
	editPath := fmt.Sprintf("/interests/%d", sportsID)
	togglePath := fmt.Sprintf("/interests/%d/toggle", sportsID)
	if rec := postForm(editPath, url.Values{"name": {"Hacked"}, "keywords": {"x"}, "weight": {"1.0"}}, true); rec.Code != http.StatusForbidden {
		t.Errorf("expected 403 for cross-origin POST %s, got %d", editPath, rec.Code)
	}
	if rec := postForm(togglePath, url.Values{"enabled": {"0"}}, true); rec.Code != http.StatusForbidden {
		t.Errorf("expected 403 for cross-origin POST %s, got %d", togglePath, rec.Code)
	}

	// 3. Invalid submissions and missing IDs return 400 / 404.
	for name, form := range map[string]url.Values{
		"empty name":        {"name": {"   "}, "keywords": {"rugby"}, "weight": {"1.5"}},
		"delimiter in name": {"name": {"Sports > Fake"}, "keywords": {"rugby"}, "weight": {"1.5"}},
		"missing weight":    {"name": {"Sports"}, "keywords": {"rugby"}, "weight": {""}},
		"zero weight":       {"name": {"Sports"}, "keywords": {"rugby"}, "weight": {"0"}},
		"excessive weight":  {"name": {"Sports"}, "keywords": {"rugby"}, "weight": {"25"}},
		"NaN weight":        {"name": {"Sports"}, "keywords": {"rugby"}, "weight": {"NaN"}},
		"path conflict":     {"name": {"Technology"}, "keywords": {"rugby"}, "weight": {"1.5"}},
	} {
		if rec := postForm(editPath, form, false); rec.Code != http.StatusBadRequest {
			t.Errorf("edit %s: expected 400, got %d (%s)", name, rec.Code, rec.Body.String())
		}
	}
	if rec := postForm("/interests/999999", url.Values{"name": {"Missing"}, "weight": {"1.0"}}, false); rec.Code != http.StatusNotFound {
		t.Errorf("expected 404 for editing unknown interest, got %d", rec.Code)
	}
	if rec := postForm(togglePath, url.Values{"enabled": {"maybe"}}, false); rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid toggle value, got %d", rec.Code)
	}
	if rec := postForm("/interests/999999/toggle", url.Values{"enabled": {"0"}}, false); rec.Code != http.StatusNotFound {
		t.Errorf("expected 404 for toggling unknown interest, got %d", rec.Code)
	}

	// 4. Valid POST /interests/{id} edits name, keywords, exclude, weight and cascades child paths atomically.
	rec = postForm(editPath, url.Values{
		"name":     {"Athletics"},
		"keywords": {"world cup, test match"},
		"exclude":  {"esports"},
		"weight":   {"1.75"},
	}, false)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/interests" {
		t.Fatalf("expected 303 -> /interests on valid edit, got %d -> %q (%s)", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}

	flat, err := st.ListInterestsFlat(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	byID := make(map[int64]store.Interest, len(flat))
	for _, it := range flat {
		byID[it.ID] = it
	}
	if byID[sportsID].Path != "Athletics" || byID[sportsID].Weight != 1.75 || len(byID[sportsID].Keywords) != 2 || len(byID[sportsID].Exclude) != 1 {
		t.Errorf("unexpected edited parent: %+v", byID[sportsID])
	}
	if byID[rugbyID].Path != "Athletics > Rugby" || byID[abID].Path != "Athletics > Rugby > NZ All Blacks" {
		t.Errorf("expected descendant paths updated after parent rename: rugby=%q ab=%q", byID[rugbyID].Path, byID[abID].Path)
	}

	// 5. Valid POST /interests/{id}/toggle pauses parent; UI reflects Paused & Paused via parent.
	rec = postForm(togglePath, url.Values{"enabled": {"0"}}, false)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/interests" {
		t.Fatalf("expected 303 -> /interests on toggle pause, got %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/interests", nil))
	body = rec.Body.String()
	for _, want := range []string{
		"Athletics &gt; Rugby &gt; NZ All Blacks",
		"Paused",
		"Paused via parent",
		">Enable<",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected paused /interests HTML to contain %q", want)
		}
	}

	// 6. Re-enable parent restores active state across the hierarchy.
	rec = postForm(togglePath, url.Values{"enabled": {"1"}}, false)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/interests" {
		t.Fatalf("expected 303 -> /interests on toggle enable, got %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/interests", nil))
	body = rec.Body.String()
	if strings.Contains(body, "Paused via parent") {
		t.Error("expected Paused via parent badge cleared after re-enabling parent")
	}
}
