package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/ingest"
	"github.com/jcucci/openlede/internal/store"
)

func TestWebSecurityCSRFAndForms(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Local Feed</title></channel></rss>`)
	}))
	defer feedSrv.Close()

	srv, err := NewServer("OpenLede Test", st, nil, context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.Fetcher.AllowPrivateNetworks = true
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
	if got := rec.Header().Get("Referrer-Policy"); got != "same-origin" {
		t.Errorf("Referrer-Policy = %q, want %q (no-referrer causes Origin: null on form POSTs over plain HTTP LAN)", got, "same-origin")
	}

	// Cross-origin POST must be blocked by CSRF protection.
	form := url.Values{"name": {"Evil"}, "url": {feedSrv.URL + "/rss.xml"}}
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

func TestWebPlainHTTPLANFormCSRF(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	interestID, err := st.AddInterest(ctx, nil, "Homelab", []string{"homelab", "self-hosted"}, nil, 1.5, 0)
	if err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer("OpenLede Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// GET /interests over plain HTTP LAN must emit Referrer-Policy: same-origin
	// so browsers send the real Origin header (not "null") on same-origin form POSTs.
	getReq := httptest.NewRequest(http.MethodGet, "http://192.168.1.50:8080/interests", nil)
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /interests returned %d", getRec.Code)
	}
	if got := getRec.Header().Get("Referrer-Policy"); got != "same-origin" {
		t.Fatalf("GET /interests Referrer-Policy = %q, want %q", got, "same-origin")
	}

	deleteURL := fmt.Sprintf("http://192.168.1.50:8080/interests/%d/delete", interestID)

	// Without Sec-Fetch-Site (plain HTTP non-localhost), Origin: null must still be rejected.
	nullReq := httptest.NewRequest(http.MethodPost, deleteURL, nil)
	nullReq.Header.Set("Origin", "null")
	nullRec := httptest.NewRecorder()
	h.ServeHTTP(nullRec, nullReq)
	if nullRec.Code != http.StatusForbidden {
		t.Errorf("expected 403 for Origin: null without Sec-Fetch-Site, got %d", nullRec.Code)
	}

	// Without Sec-Fetch-Site, a mismatched cross-origin Origin must be rejected.
	evilReq := httptest.NewRequest(http.MethodPost, deleteURL, nil)
	evilReq.Header.Set("Origin", "http://evil.example")
	evilRec := httptest.NewRecorder()
	h.ServeHTTP(evilRec, evilReq)
	if evilRec.Code != http.StatusForbidden {
		t.Errorf("expected 403 for mismatched Origin without Sec-Fetch-Site, got %d", evilRec.Code)
	}

	// Without Sec-Fetch-Site, a matching LAN Origin succeeds and deletes the interest.
	lanReq := httptest.NewRequest(http.MethodPost, deleteURL, nil)
	lanReq.Header.Set("Origin", "http://192.168.1.50:8080")
	lanRec := httptest.NewRecorder()
	h.ServeHTTP(lanRec, lanReq)
	if lanRec.Code != http.StatusSeeOther || lanRec.Header().Get("Location") != "/interests" {
		t.Fatalf("expected 303 -> /interests for plain HTTP LAN POST, got %d -> %q (%s)", lanRec.Code, lanRec.Header().Get("Location"), lanRec.Body.String())
	}

	remaining, err := st.ListInterestTree(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 0 {
		t.Errorf("expected interest %d to be deleted, got %+v", interestID, remaining)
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

	// Verify story detail page displays Saved badge, Unsave control, and auto-marks the viewed story read.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d", goStoryID), nil))
	body = rec.Body.String()
	if !strings.Contains(body, "saved-badge") || !strings.Contains(body, "Unsave") {
		t.Error("expected story page to display saved badge and Unsave button")
	}
	if !strings.Contains(body, "read-badge") || !strings.Contains(body, "Mark unread") {
		t.Error("expected opening story detail page to auto-mark story read and offer Mark unread")
	}

	// Verify edition filter=unread hides both manually-read rugby story and auto-read Go story,
	// while keeping unread football story; filter=saved still shows the read saved Go story.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/?filter=unread", nil))
	body = rec.Body.String()
	if strings.Contains(body, "All Blacks Eden Park squad") || strings.Contains(body, "Go SQLite FTS5 guide") {
		t.Error("expected ?filter=unread to hide read stories")
	}
	if !strings.Contains(body, "Football cup draw") {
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

	sportsID, err := st.AddInterest(ctx, nil, "Sports", []string{"championship"}, nil, 1.0, 0)
	if err != nil {
		t.Fatal(err)
	}
	rugbyID, err := st.AddInterest(ctx, &sportsID, "Rugby", []string{"rugby"}, []string{"nrl"}, 1.4, 0)
	if err != nil {
		t.Fatal(err)
	}
	abID, err := st.AddInterest(ctx, &rugbyID, "NZ All Blacks", []string{"all blacks", "eden park"}, nil, 2.0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddInterest(ctx, nil, "Technology", []string{"golang"}, nil, 1.2, 0); err != nil {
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

type webRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn webRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestWebFeedAutoDiscoveryAndSSRF(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	siteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<!doctype html><html><head>
				<title>Example Portal</title>
				<link rel="alternate" type="application/rss+xml" title="Example RSS" href="/feeds/rss.xml">
			</head><body>Home</body></html>`)
		case "/feeds/rss.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Example Daily</title>
				<item><title>Story</title><link>https://example.org/story</link></item>
			</channel></rss>`)
		case "/json-site":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><head><link rel="alternate" type="application/feed+json" href="/feeds/feed.json"></head></html>`)
		case "/feeds/feed.json":
			w.Header().Set("Content-Type", "application/feed+json")
			fmt.Fprint(w, `{"version":"https://jsonfeed.org/version/1.1","title":"JSON Wire","items":[]}`)
		case "/no-feed":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><head><title>Plain Site</title></head><body>Nothing here</body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer siteSrv.Close()

	srv, err := NewServer("OpenLede Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.Fetcher.AllowPrivateNetworks = true
	h := srv.Handler()

	postSource := func(form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/sources", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Pasting homepage URL with empty name auto-discovers RSS feed and fills title.
	rec := postSource(url.Values{"url": {siteSrv.URL + "/"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/sources?status=source_discovered" {
		t.Fatalf("expected 303 -> /sources?status=source_discovered, got %d -> %q (%s)", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}

	// 2. Pasting HTML URL with JSON Feed link and explicit name stores discovered JSON Feed URL.
	rec = postSource(url.Values{"name": {"Custom JSON"}, "url": {siteSrv.URL + "/json-site"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/sources?status=source_discovered" {
		t.Fatalf("expected 303 -> /sources?status=source_discovered for JSON feed, got %d -> %q (%s)", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}

	// 3. Plain HTML with no advertised feed returns 400.
	rec = postSource(url.Values{"url": {siteSrv.URL + "/no-feed"}})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for HTML page without feeds, got %d", rec.Code)
	}

	sources, err := st.ListSources(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 2 {
		t.Fatalf("expected 2 discovered sources, got %d: %+v", len(sources), sources)
	}
	byURL := make(map[string]store.Source, len(sources))
	for _, s := range sources {
		byURL[s.URL] = s
	}
	if got, ok := byURL[siteSrv.URL+"/feeds/rss.xml"]; !ok || got.Name != "Example Daily" || got.Kind != "rss" {
		t.Errorf("unexpected discovered RSS source: %+v", got)
	}
	if got, ok := byURL[siteSrv.URL+"/feeds/feed.json"]; !ok || got.Name != "Custom JSON" || got.Kind != "jsonfeed" {
		t.Errorf("unexpected discovered JSON source: %+v", got)
	}

	// 4. SSRF protection applies to auto-discovered URLs when AllowPrivateNetworks is false (production default).
	var secretHits atomic.Int32
	secretSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secretHits.Add(1)
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Secret</title></channel></rss>`)
	}))
	defer secretSrv.Close()

	strictSrv, err := NewServer("OpenLede Strict", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	origTransport := strictSrv.Fetcher.Client.Transport
	strictSrv.Fetcher.Client.Transport = webRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "untrusted.example" {
			htmlBody := fmt.Sprintf(`<html><head><link rel="alternate" type="application/rss+xml" href="%s/secret.xml"></head></html>`, secretSrv.URL)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/html"}},
				Body:       io.NopCloser(strings.NewReader(htmlBody)),
				Request:    req,
			}, nil
		}
		return origTransport.RoundTrip(req)
	})
	strictH := strictSrv.Handler()

	req := httptest.NewRequest(http.MethodPost, "/sources", strings.NewReader(url.Values{"url": {"https://untrusted.example/"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	strictH.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 when discovered feed points to loopback, got %d (%s)", rec.Code, rec.Body.String())
	}
	if secretHits.Load() != 0 {
		t.Errorf("internal server should never be contacted, got %d hits", secretHits.Load())
	}
}

func TestWebOPMLImportExportAndCSRF(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.AddSource(ctx, store.Source{
		Name:    "Existing Feed",
		URL:     "https://existing.example/rss.xml",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer("OpenLede Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// 1. Cross-origin POST /sources/import must be blocked by CSRF protection.
	crossReq := httptest.NewRequest(http.MethodPost, "/sources/import", strings.NewReader("<opml version=\"2.0\"><body></body></opml>"))
	crossReq.Header.Set("Content-Type", "text/x-opml")
	crossReq.Header.Set("Sec-Fetch-Site", "cross-site")
	crossReq.Header.Set("Origin", "https://evil.example")
	crossRec := httptest.NewRecorder()
	h.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusForbidden {
		t.Errorf("expected 403 for cross-origin POST /sources/import, got %d", crossRec.Code)
	}

	// 2. Multipart OPML upload imports non-duplicate HTTP/HTTPS feeds and skips duplicates + invalid schemes.
	opmlPayload := `<?xml version="1.0" encoding="UTF-8"?>
<opml version="2.0">
  <head><title>Imported Feeds</title></head>
  <body>
    <outline text="News">
      <outline type="rss" text="Existing Dup" xmlUrl="https://existing.example/rss.xml"/>
      <outline type="rss" text="RNZ Sport" xmlUrl="https://www.rnz.co.nz/rss/sport.xml"/>
      <outline type="atom" text="Go Blog" xmlUrl="https://go.dev/blog/feed.atom"/>
      <outline type="rss" text="Bad JS" xmlUrl="javascript:alert(1)"/>
    </outline>
  </body>
</opml>`

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("opml", "feeds.opml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte(opmlPayload))
	_ = mw.Close()

	importReq := httptest.NewRequest(http.MethodPost, "/sources/import", &body)
	importReq.Header.Set("Content-Type", mw.FormDataContentType())
	importReq.Header.Set("Sec-Fetch-Site", "same-origin")
	importRec := httptest.NewRecorder()
	h.ServeHTTP(importRec, importReq)
	wantLoc := "/sources?status=opml_imported&added=2&skipped=1&invalid=1"
	if importRec.Code != http.StatusSeeOther || importRec.Header().Get("Location") != wantLoc {
		t.Fatalf("POST /sources/import expected 303 -> %q, got %d -> %q (%s)", wantLoc, importRec.Code, importRec.Header().Get("Location"), importRec.Body.String())
	}

	// 3. Following redirect renders safe flash message; arbitrary query params do not spoof flash.
	pageRec := httptest.NewRecorder()
	h.ServeHTTP(pageRec, httptest.NewRequest(http.MethodGet, wantLoc, nil))
	if pageRec.Code != http.StatusOK {
		t.Fatalf("GET %s returned %d", wantLoc, pageRec.Code)
	}
	if !strings.Contains(pageRec.Body.String(), "OPML import complete: 2 sources added, 1 duplicate skipped, 1 invalid URL ignored.") {
		t.Errorf("expected OPML import flash summary in /sources HTML")
	}

	spoofRec := httptest.NewRecorder()
	h.ServeHTTP(spoofRec, httptest.NewRequest(http.MethodGet, "/sources?status=SPOOFED&added=EVIL", nil))
	if strings.Contains(spoofRec.Body.String(), "SPOOFED") || strings.Contains(spoofRec.Body.String(), "EVIL") {
		t.Errorf("unexpected spoofed flash content rendered on /sources")
	}

	// 4. Malformed OPML upload returns 400.
	badReq := httptest.NewRequest(http.MethodPost, "/sources/import", strings.NewReader("<html>not opml</html>"))
	badReq.Header.Set("Content-Type", "text/xml")
	badReq.Header.Set("Sec-Fetch-Site", "same-origin")
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for malformed OPML upload, got %d", badRec.Code)
	}

	// 4b. Oversized OPML uploads (raw and multipart) return 413 Request Entity Too Large.
	oversized := bytes.Repeat([]byte("a"), maxOPMLUploadBytes+1024)
	bigRawReq := httptest.NewRequest(http.MethodPost, "/sources/import", bytes.NewReader(oversized))
	bigRawReq.Header.Set("Content-Type", "text/x-opml")
	bigRawReq.Header.Set("Sec-Fetch-Site", "same-origin")
	bigRawRec := httptest.NewRecorder()
	h.ServeHTTP(bigRawRec, bigRawReq)
	if bigRawRec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("expected 413 for oversized raw OPML upload, got %d (%s)", bigRawRec.Code, bigRawRec.Body.String())
	}

	var bigMultipart bytes.Buffer
	bigMW := multipart.NewWriter(&bigMultipart)
	bigPart, err := bigMW.CreateFormFile("opml", "huge.opml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = bigPart.Write(oversized)
	_ = bigMW.Close()
	bigMPReq := httptest.NewRequest(http.MethodPost, "/sources/import", &bigMultipart)
	bigMPReq.Header.Set("Content-Type", bigMW.FormDataContentType())
	bigMPReq.Header.Set("Sec-Fetch-Site", "same-origin")
	bigMPRec := httptest.NewRecorder()
	h.ServeHTTP(bigMPRec, bigMPReq)
	if bigMPRec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("expected 413 for oversized multipart OPML upload, got %d (%s)", bigMPRec.Code, bigMPRec.Body.String())
	}

	// 5. GET /sources/export.opml downloads all 3 configured sources as valid OPML 2.0.
	exportRec := httptest.NewRecorder()
	h.ServeHTTP(exportRec, httptest.NewRequest(http.MethodGet, "/sources/export.opml", nil))
	if exportRec.Code != http.StatusOK {
		t.Fatalf("GET /sources/export.opml returned %d", exportRec.Code)
	}
	if ct := exportRec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/x-opml") {
		t.Errorf("unexpected Content-Type: %q", ct)
	}
	if cd := exportRec.Header().Get("Content-Disposition"); !strings.Contains(cd, "openlede-sources.opml") {
		t.Errorf("unexpected Content-Disposition: %q", cd)
	}

	exported, err := ingest.ParseOPML(exportRec.Body.Bytes())
	if err != nil {
		t.Fatalf("exported OPML failed to parse: %v\n%s", err, exportRec.Body.String())
	}
	if len(exported.Entries) != 3 {
		t.Fatalf("expected 3 exported OPML entries, got %d: %+v", len(exported.Entries), exported.Entries)
	}
}

func TestWebSourcesHealthBadgesAndManualRetry(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var flakyHealthy atomic.Bool
	var flakyHits atomic.Int32
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/flaky.xml":
			flakyHits.Add(1)
			if !flakyHealthy.Load() {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/rss+xml")
			w.Header().Set("ETag", `"ignored-on-retry"`)
			fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Recovered Wire</title>
<item><title>Back Online</title><link>https://recovered.example/1</link></item>
</channel></rss>`)
		default:
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Healthy</title></channel></rss>`)
		}
	}))
	defer feedSrv.Close()

	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	healthyID, err := st.AddSource(ctx, store.Source{Name: "Alpha Healthy", URL: feedSrv.URL + "/healthy.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordSourceFetchSuccess(ctx, healthyID, now.Add(-15*time.Minute), `"ok-etag"`, ""); err != nil {
		t.Fatal(err)
	}

	warnID, err := st.AddSource(ctx, store.Source{Name: "Beta Warning", URL: feedSrv.URL + "/warn.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.RecordSourceFetchError(ctx, warnID, now.Add(-5*time.Minute), "http 503 fetching feed"); err != nil {
		t.Fatal(err)
	}

	failID, err := st.AddSource(ctx, store.Source{Name: "Gamma Failing", URL: feedSrv.URL + "/flaky.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	// Seed an old ETag before failures to confirm manual retry clears validators on recovery.
	if err := st.RecordSourceFetchSuccess(ctx, failID, now.Add(-4*time.Hour), `"stale-etag"`, "Thu, 03 Dec 2026 00:00:00 GMT"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, _, err := st.RecordSourceFetchError(ctx, failID, now.Add(-10*time.Minute), `parse feed: <script>alert("xss")</script>`); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := st.AddSource(ctx, store.Source{Name: "Delta Pending", URL: feedSrv.URL + "/pending.xml", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer("OpenLede Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.nowFunc = func() time.Time { return now }
	srv.Fetcher.AllowPrivateNetworks = true
	h := srv.Handler()

	// 1. GET /sources displays health summary, badges, escaped error detail, backoff notice, and Retry button.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sources", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /sources returned %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"1 Healthy",
		"1 Warning",
		"1 Failing",
		"1 Pending",
		"health-healthy",
		"health-warning",
		"health-failing",
		"health-pending",
		"1 failure",
		"3 consecutive failures",
		"http 503 fetching feed",
		html.EscapeString(`parse feed: <script>alert("xss")</script>`),
		"Backing off until",
		fmt.Sprintf(`/sources/%d/retry`, failID),
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /sources body missing %q", want)
		}
	}
	if strings.Contains(body, `<script>alert("xss")</script>`) {
		t.Fatal("raw unescaped script tag rendered in source error detail")
	}

	// 2. Cross-origin POST /sources/{id}/retry must be blocked by CSRF protection.
	crossReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/sources/%d/retry", failID), nil)
	crossReq.Header.Set("Sec-Fetch-Site", "cross-site")
	crossReq.Header.Set("Origin", "https://evil.example")
	crossRec := httptest.NewRecorder()
	h.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusForbidden {
		t.Errorf("expected 403 for cross-origin POST /sources/{id}/retry, got %d", crossRec.Code)
	}

	// 3. Unknown source ID returns 404.
	missingReq := httptest.NewRequest(http.MethodPost, "/sources/999999/retry", nil)
	missingReq.Header.Set("Sec-Fetch-Site", "same-origin")
	missingRec := httptest.NewRecorder()
	h.ServeHTTP(missingRec, missingReq)
	if missingRec.Code != http.StatusNotFound {
		t.Errorf("expected 404 for unknown source retry, got %d", missingRec.Code)
	}

	// 4. Manual retry while feed is still broken records updated 404 error and flashes retry failed.
	retryFailReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/sources/%d/retry", failID), nil)
	retryFailReq.Header.Set("Sec-Fetch-Site", "same-origin")
	retryFailRec := httptest.NewRecorder()
	h.ServeHTTP(retryFailRec, retryFailReq)
	if retryFailRec.Code != http.StatusSeeOther || retryFailRec.Header().Get("Location") != "/sources?status=source_retry_failed" {
		t.Fatalf("failed retry: got %d -> %q", retryFailRec.Code, retryFailRec.Header().Get("Location"))
	}
	srcAfterFail, err := st.GetSource(ctx, failID)
	if err != nil || srcAfterFail == nil {
		t.Fatal(err)
	}
	if srcAfterFail.ConsecutiveFailures != 4 || !strings.Contains(srcAfterFail.LastError, "http 404") {
		t.Errorf("expected 4 consecutive failures with http 404 error, got %+v", srcAfterFail)
	}

	// Verify retry-failed flash renders cleanly.
	flashRec := httptest.NewRecorder()
	h.ServeHTTP(flashRec, httptest.NewRequest(http.MethodGet, "/sources?status=source_retry_failed", nil))
	if !strings.Contains(flashRec.Body.String(), "Source retry failed") {
		t.Errorf("expected source_retry_failed flash on /sources")
	}

	// 5. Fix feed and manually retry -> transitions immediately to Healthy and clears backoff + stale validators.
	flakyHealthy.Store(true)
	retryOKReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/sources/%d/retry", failID), nil)
	retryOKReq.Header.Set("Sec-Fetch-Site", "same-origin")
	retryOKRec := httptest.NewRecorder()
	h.ServeHTTP(retryOKRec, retryOKReq)
	if retryOKRec.Code != http.StatusSeeOther || retryOKRec.Header().Get("Location") != "/sources?status=source_retry_ok" {
		t.Fatalf("successful retry: got %d -> %q", retryOKRec.Code, retryOKRec.Header().Get("Location"))
	}
	srcAfterOK, err := st.GetSource(ctx, failID)
	if err != nil || srcAfterOK == nil {
		t.Fatal(err)
	}
	if srcAfterOK.HealthStatus() != store.SourceHealthHealthy || srcAfterOK.ConsecutiveFailures != 0 || srcAfterOK.LastError != "" || srcAfterOK.NextRetryAt != nil {
		t.Errorf("expected healthy source after successful retry, got %+v", srcAfterOK)
	}
	if srcAfterOK.ETag != "" || srcAfterOK.LastModified != "" {
		t.Errorf("expected validators cleared on manual retry so next ingest fetches articles, got etag=%q lm=%q", srcAfterOK.ETag, srcAfterOK.LastModified)
	}

	flashOKRec := httptest.NewRecorder()
	h.ServeHTTP(flashOKRec, httptest.NewRequest(http.MethodGet, "/sources?status=source_retry_ok", nil))
	if !strings.Contains(flashOKRec.Body.String(), "Source retry succeeded") {
		t.Errorf("expected source_retry_ok flash on /sources")
	}

	// 6. SSRF protection: a default fetcher (AllowPrivateNetworks=false) must block loopback and never hit server.
	hitsBeforeSSRF := flakyHits.Load()
	srv.Fetcher = ingest.NewFetcher("TestAgent", 5*time.Second)
	ssrfReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/sources/%d/retry", failID), nil)
	ssrfReq.Header.Set("Sec-Fetch-Site", "same-origin")
	ssrfRec := httptest.NewRecorder()
	h.ServeHTTP(ssrfRec, ssrfReq)
	if ssrfRec.Code != http.StatusSeeOther || ssrfRec.Header().Get("Location") != "/sources?status=source_retry_failed" {
		t.Fatalf("SSRF retry expected 303 -> source_retry_failed, got %d -> %q", ssrfRec.Code, ssrfRec.Header().Get("Location"))
	}
	if flakyHits.Load() != hitsBeforeSSRF {
		t.Errorf("loopback server must not be contacted when SSRF protection is enabled")
	}
	srcAfterSSRF, _ := st.GetSource(ctx, failID)
	if !strings.Contains(srcAfterSSRF.LastError, ingest.ErrBlockedAddress.Error()) {
		t.Errorf("expected blocked address error recorded, got %q", srcAfterSSRF.LastError)
	}
}

func TestWebBlockedDomainsManagementAndStoryMarkPaywalled(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srcID, err := st.AddSource(ctx, store.Source{
		Name:    "Daily Wire",
		URL:     "https://wire.example.org/rss.xml",
		Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	artFreeID, err := st.UpsertArticle(ctx, store.Article{
		SourceID:       srcID,
		CanonicalURL:   "https://open.example.org/linux-news",
		OriginalURL:    "https://open.example.org/linux-news",
		Title:          "Open Linux Report",
		PublishedAt:    now,
		Excerpt:        "Open reporting on Linux.",
		PaywallStatus:  "free",
		ContentHash:    "hash-open",
		RelevanceScore: 2.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	artPaywalledID, err := st.UpsertArticle(ctx, store.Article{
		SourceID:       srcID,
		CanonicalURL:   "https://www.sneaky-paywall.example.com/article-1",
		OriginalURL:    "https://www.sneaky-paywall.example.com/article-1",
		Title:          "Sneaky Paywall Report",
		PublishedAt:    now,
		Excerpt:        "Locked reporting.",
		FullText:       "Cached copy that should be wiped",
		AllowCopy:      true,
		PaywallStatus:  "free",
		ContentHash:    "hash-locked-1",
		RelevanceScore: 2.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	// A second article on a subdomain of the same domain (not in this story) should also be marked paywalled.
	if _, err := st.UpsertArticle(ctx, store.Article{
		SourceID:       srcID,
		CanonicalURL:   "https://tech.sneaky-paywall.example.com/article-2",
		OriginalURL:    "https://tech.sneaky-paywall.example.com/article-2",
		Title:          "Subdomain Paywall Report",
		PublishedAt:    now,
		PaywallStatus:  "free",
		ContentHash:    "hash-locked-2",
		RelevanceScore: 2.0,
	}); err != nil {
		t.Fatal(err)
	}

	if err := st.SaveEdition(ctx, store.Edition{
		Date:         "2026-12-04",
		GeneratedAt:  now,
		StoryCount:   1,
		ArticleCount: 2,
		IntroNote:    "Test edition",
		Stories: []store.Story{
			{
				EditionDate:     "2026-12-04",
				PrimaryTopic:    "Technology",
				Title:           "Linux Kernel Release Roundup",
				BriefSummary:    "Summary brief.",
				DetailedSummary: "Summary details.",
				Score:           2.0,
				Provider:        "extractive",
				Articles: []store.Article{
					{ID: artFreeID, CanonicalURL: "https://open.example.org/linux-news"},
					{ID: artPaywalledID, CanonicalURL: "https://www.sneaky-paywall.example.com/article-1"},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	ed, err := st.GetEdition(ctx, "2026-12-04")
	if err != nil || ed == nil || len(ed.Stories) != 1 {
		t.Fatalf("GetEdition: %+v, %v", ed, err)
	}
	storyID := ed.Stories[0].ID

	srv, err := NewServer("OpenLede Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.ConfigBlockedDomains = []string{"wsj.com", "ft.com"}
	srv.nowFunc = func() time.Time { return now }
	h := srv.Handler()

	// 1. CSRF protection: cross-origin POSTs to all new endpoints must be rejected with 403 Forbidden.
	csrfCases := []struct {
		path string
		form url.Values
	}{
		{"/sources/blocked-domains", url.Values{"domain": {"evil.example.com"}}},
		{"/sources/blocked-domains/delete", url.Values{"domain": {"evil.example.com"}}},
		{fmt.Sprintf("/stories/%d/block-domain", storyID), url.Values{"domain": {"sneaky-paywall.example.com"}}},
	}
	for _, tc := range csrfCases {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("cross-origin POST %s: got %d, want 403", tc.path, rec.Code)
		}
	}

	// 2. Story page shows one-click "Mark domain paywalled" buttons for both free source domains.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d", storyID), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /stories/%d returned %d", storyID, rec.Code)
	}
	storyBody := rec.Body.String()
	if !strings.Contains(storyBody, fmt.Sprintf(`action="/stories/%d/block-domain"`, storyID)) {
		t.Errorf("expected block-domain form on story page")
	}
	if !strings.Contains(storyBody, `value="sneaky-paywall.example.com"`) {
		t.Errorf("expected normalized domain sneaky-paywall.example.com in story form")
	}
	if !strings.Contains(storyBody, "Mark domain paywalled") {
		t.Errorf("expected Mark domain paywalled button label on story page")
	}

	// 3. Invalid domain or unknown story returns 400 / 404.
	badStoryReq := httptest.NewRequest(http.MethodPost, "/stories/99999/block-domain", strings.NewReader(url.Values{"domain": {"example.com"}}.Encode()))
	badStoryReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badStoryReq.Header.Set("Sec-Fetch-Site", "same-origin")
	badStoryRec := httptest.NewRecorder()
	h.ServeHTTP(badStoryRec, badStoryReq)
	if badStoryRec.Code != http.StatusNotFound {
		t.Errorf("unknown story POST block-domain: got %d, want 404", badStoryRec.Code)
	}

	badDomainReq := httptest.NewRequest(http.MethodPost, "/sources/blocked-domains", strings.NewReader(url.Values{"domain": {"javascript:alert(1)"}}.Encode()))
	badDomainReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badDomainReq.Header.Set("Sec-Fetch-Site", "same-origin")
	badDomainRec := httptest.NewRecorder()
	h.ServeHTTP(badDomainRec, badDomainReq)
	if badDomainRec.Code != http.StatusBadRequest {
		t.Errorf("invalid domain POST /sources/blocked-domains: got %d, want 400", badDomainRec.Code)
	}

	// 4. One-click mark-paywalled on story blocks the domain, marks both matching articles paywalled, and redirects safely.
	blockForm := url.Values{
		"domain":    {"sneaky-paywall.example.com"},
		"return_to": {fmt.Sprintf("/stories/%d", storyID)},
	}
	blockReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/stories/%d/block-domain", storyID), strings.NewReader(blockForm.Encode()))
	blockReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	blockReq.Header.Set("Sec-Fetch-Site", "same-origin")
	blockRec := httptest.NewRecorder()
	h.ServeHTTP(blockRec, blockReq)
	if blockRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /stories/%d/block-domain got %d (%s)", storyID, blockRec.Code, blockRec.Body.String())
	}
	loc := blockRec.Header().Get("Location")
	if !strings.HasPrefix(loc, fmt.Sprintf("/stories/%d?", storyID)) || !strings.Contains(loc, "status=domain_blocked") || !strings.Contains(loc, "marked=2") {
		t.Errorf("unexpected redirect location: %q", loc)
	}

	// Verify DB state: domain persisted, both sneaky-paywall articles paywalled, open.example.org still free.
	has, err := st.HasBlockedDomain(ctx, "sneaky-paywall.example.com")
	if err != nil || !has {
		t.Fatalf("expected sneaky-paywall.example.com in SQLite blocked_domains, got has=%v err=%v", has, err)
	}
	freeAfter, err := st.ListRecentFreeArticles(ctx, now.Add(-time.Hour), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(freeAfter) != 1 || freeAfter[0].CanonicalURL != "https://open.example.org/linux-news" {
		t.Fatalf("expected only open.example.org to remain free, got %+v", freeAfter)
	}

	// Reload story via redirect URL: flash shows verified domain & count, blocked article shows Paywalled pill.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, loc, nil))
	reloadedStory := rec.Body.String()
	if !strings.Contains(reloadedStory, "Blocked sneaky-paywall.example.com and marked 2 articles paywalled.") {
		t.Errorf("expected confirmation flash on story page, got:\n%s", reloadedStory)
	}
	if !strings.Contains(reloadedStory, `class="pill paywalled-badge">Paywalled</span>`) {
		t.Errorf("expected Paywalled badge next to blocked article on story page")
	}
	if strings.Contains(reloadedStory, `value="sneaky-paywall.example.com"`) {
		t.Errorf("expected Mark domain paywalled button hidden once domain is blocked and article is paywalled")
	}

	// Flash anti-spoofing: unblocked or invalid ?domain= must NEVER be rendered verbatim.
	spoofRec := httptest.NewRecorder()
	h.ServeHTTP(spoofRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d?status=domain_blocked&domain=phishing.evil.test", storyID), nil))
	if strings.Contains(spoofRec.Body.String(), "phishing.evil.test") {
		t.Errorf("unblocked query-param domain must not render in flash banner")
	}

	// 5. /sources displays custom blocked domains + config defaults, allows adding another domain and removing it.
	srcRec := httptest.NewRecorder()
	h.ServeHTTP(srcRec, httptest.NewRequest(http.MethodGet, "/sources", nil))
	if srcRec.Code != http.StatusOK {
		t.Fatalf("GET /sources returned %d", srcRec.Code)
	}
	srcBody := srcRec.Body.String()
	if !strings.Contains(srcBody, "Blocked Paywall Domains (1 Custom)") ||
		!strings.Contains(srcBody, "<code>sneaky-paywall.example.com</code>") ||
		!strings.Contains(srcBody, "<code>wsj.com</code>") ||
		!strings.Contains(srcBody, "<code>ft.com</code>") {
		t.Errorf("expected /sources to render custom and config blocked domains")
	}

	// Add a second custom domain via /sources form (pasting full URL with www.).
	addForm := url.Values{"domain": {"https://www.another-locked.example.net/paywall"}}
	addReq := httptest.NewRequest(http.MethodPost, "/sources/blocked-domains", strings.NewReader(addForm.Encode()))
	addReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	addReq.Header.Set("Sec-Fetch-Site", "same-origin")
	addRec := httptest.NewRecorder()
	h.ServeHTTP(addRec, addReq)
	if addRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /sources/blocked-domains got %d", addRec.Code)
	}
	addLoc := addRec.Header().Get("Location")
	if !strings.Contains(addLoc, "status=domain_blocked") || !strings.Contains(addLoc, "domain=another-locked.example.net") {
		t.Errorf("unexpected add blocked domain redirect: %q", addLoc)
	}

	// Follow redirect to verify flash and table entry.
	srcAfterAdd := httptest.NewRecorder()
	h.ServeHTTP(srcAfterAdd, httptest.NewRequest(http.MethodGet, addLoc, nil))
	if !strings.Contains(srcAfterAdd.Body.String(), "Blocked another-locked.example.net for future ingestion.") {
		t.Errorf("expected add confirmation flash on /sources")
	}

	// Remove custom blocked domain via POST /sources/blocked-domains/delete.
	delForm := url.Values{"domain": {"another-locked.example.net"}}
	delReq := httptest.NewRequest(http.MethodPost, "/sources/blocked-domains/delete", strings.NewReader(delForm.Encode()))
	delReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	delReq.Header.Set("Sec-Fetch-Site", "same-origin")
	delRec := httptest.NewRecorder()
	h.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusSeeOther || delRec.Header().Get("Location") != "/sources?status=domain_removed" {
		t.Fatalf("POST /sources/blocked-domains/delete got %d -> %q", delRec.Code, delRec.Header().Get("Location"))
	}
	stillBlocked, err := st.HasBlockedDomain(ctx, "another-locked.example.net")
	if err != nil || stillBlocked {
		t.Fatalf("expected another-locked.example.net removed from SQLite, got %v (err=%v)", stillBlocked, err)
	}

	srcAfterDel := httptest.NewRecorder()
	h.ServeHTTP(srcAfterDel, httptest.NewRequest(http.MethodGet, "/sources?status=domain_removed", nil))
	if !strings.Contains(srcAfterDel.Body.String(), "Custom blocked domain removed.") {
		t.Errorf("expected removal flash on /sources")
	}
}

func TestWebAddAndRetryNonRSSSourceAdapter(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var failGH atomic.Bool
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failGH.Load() {
			http.Error(w, "upstream rate limit", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"html_url":"https://github.com/openlede/openlede/releases/tag/v1.0.0","tag_name":"v1.0.0","name":"v1.0.0"}]`)
	}))
	defer apiSrv.Close()

	srv, err := NewServer("OpenLede Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.Fetcher.AllowPrivateNetworks = true
	h := srv.Handler()

	// 1. GET /sources exposes adapter selector options.
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/sources", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /sources returned %d", getRec.Code)
	}
	for _, want := range []string{`name="kind"`, `value="github-releases"`, `value="reddit"`, `value="lemmy"`, `value="mastodon"`, `value="bluesky"`} {
		if !strings.Contains(getRec.Body.String(), want) {
			t.Errorf("expected /sources form to contain %s", want)
		}
	}

	// 2. Unsupported adapter kind returns 400 Bad Request.
	badForm := url.Values{
		"url":  {apiSrv.URL + "/repos/openlede/openlede/releases"},
		"kind": {"unknown-adapter"},
	}
	badReq := httptest.NewRequest(http.MethodPost, "/sources", strings.NewReader(badForm.Encode()))
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badReq.Header.Set("Sec-Fetch-Site", "same-origin")
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for unknown adapter kind, got %d", badRec.Code)
	}

	// 3. Valid POST /sources with kind=github-releases validates via adapter and stores Kind.
	addForm := url.Values{
		"url":  {apiSrv.URL + "/repos/openlede/openlede/releases"},
		"kind": {"github-releases"},
	}
	addReq := httptest.NewRequest(http.MethodPost, "/sources", strings.NewReader(addForm.Encode()))
	addReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	addReq.Header.Set("Sec-Fetch-Site", "same-origin")
	addRec := httptest.NewRecorder()
	h.ServeHTTP(addRec, addReq)
	if addRec.Code != http.StatusSeeOther || addRec.Header().Get("Location") != "/sources?status=source_added" {
		t.Fatalf("POST /sources (github-releases) got %d -> %q (%s)", addRec.Code, addRec.Header().Get("Location"), addRec.Body.String())
	}

	sources, err := st.ListSources(ctx, false)
	if err != nil || len(sources) != 1 {
		t.Fatalf("expected 1 stored source, got %+v err=%v", sources, err)
	}
	src := sources[0]
	if src.Kind != ingest.SourceKindGitHubReleases || src.Name != "openlede/openlede Releases" {
		t.Errorf("unexpected stored non-RSS source: %+v", src)
	}

	// Rendered table shows GitHub Releases badge.
	listRec := httptest.NewRecorder()
	h.ServeHTTP(listRec, httptest.NewRequest(http.MethodGet, "/sources", nil))
	if !strings.Contains(listRec.Body.String(), "GitHub Releases") {
		t.Errorf("expected GitHub Releases badge in /sources table")
	}

	// 4. Failing retry increments failure count; subsequent healthy retry recovers through github-releases adapter.
	if _, _, err := st.RecordSourceFetchError(ctx, src.ID, time.Now().UTC(), "temporary 429"); err != nil {
		t.Fatal(err)
	}
	failGH.Store(true)
	failRetryReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/sources/%d/retry", src.ID), nil)
	failRetryReq.Header.Set("Sec-Fetch-Site", "same-origin")
	failRetryRec := httptest.NewRecorder()
	h.ServeHTTP(failRetryRec, failRetryReq)
	if failRetryRec.Code != http.StatusSeeOther || failRetryRec.Header().Get("Location") != "/sources?status=source_retry_failed" {
		t.Fatalf("failing POST /sources/%d/retry got %d -> %q", src.ID, failRetryRec.Code, failRetryRec.Header().Get("Location"))
	}
	afterFail, err := st.GetSource(ctx, src.ID)
	if err != nil || afterFail == nil || afterFail.ConsecutiveFailures != 2 {
		t.Fatalf("expected 2 consecutive failures after failed retry, got %+v err=%v", afterFail, err)
	}

	failGH.Store(false)
	retryReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/sources/%d/retry", src.ID), nil)
	retryReq.Header.Set("Sec-Fetch-Site", "same-origin")
	retryRec := httptest.NewRecorder()
	h.ServeHTTP(retryRec, retryReq)
	if retryRec.Code != http.StatusSeeOther || retryRec.Header().Get("Location") != "/sources?status=source_retry_ok" {
		t.Fatalf("POST /sources/%d/retry got %d -> %q", src.ID, retryRec.Code, retryRec.Header().Get("Location"))
	}
	updated, err := st.GetSource(ctx, src.ID)
	if err != nil || updated == nil || updated.ConsecutiveFailures != 0 || updated.HealthStatus() != store.SourceHealthHealthy {
		t.Errorf("expected recovered healthy source after retry, got %+v err=%v", updated, err)
	}

	// 5. SSRF protection blocks loopback non-RSS source with default strict Fetcher.
	srv.Fetcher = ingest.NewFetcher("TestAgent", 5*time.Second)
	ssrfForm := url.Values{
		"url":  {apiSrv.URL + "/repos/other/repo/releases"},
		"kind": {"github-releases"},
	}
	ssrfReq := httptest.NewRequest(http.MethodPost, "/sources", strings.NewReader(ssrfForm.Encode()))
	ssrfReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	ssrfReq.Header.Set("Sec-Fetch-Site", "same-origin")
	ssrfRec := httptest.NewRecorder()
	h.ServeHTTP(ssrfRec, ssrfReq)
	if ssrfRec.Code != http.StatusBadRequest || !strings.Contains(ssrfRec.Body.String(), "blocked non-public address") {
		t.Errorf("expected 400 SSRF error for loopback non-RSS source, got %d (%q)", ssrfRec.Code, ssrfRec.Body.String())
	}
}

// memoryWebRepo is a minimal non-SQLite store.Repository proving web.Server
// depends solely on store.Repository rather than concrete *store.Store.
type memoryWebRepo struct {
	store.Repository // nil embed; panics if an unexpected method is called

	edition        *store.Edition
	sources        []store.Source
	interests      []store.Interest
	runtimeStatus  store.RuntimeStatus
	aiUsageSummary store.AIUsageSummary
	aiUsageCalls   int
	refreshQueued  bool
	readMarked     bool
	savedMarked    bool
	hideRead       bool
}

func (m *memoryWebRepo) Close() error { return nil }
func (m *memoryWebRepo) GetRuntimeStatus(context.Context) (store.RuntimeStatus, error) {
	return m.runtimeStatus, nil
}
func (m *memoryWebRepo) GetSchedulerState(context.Context) (*store.SchedulerState, error) {
	return m.runtimeStatus.Scheduler, nil
}
func (m *memoryWebRepo) GetLatestEdition(context.Context) (*store.Edition, error) {
	return m.edition, nil
}
func (m *memoryWebRepo) GetEdition(_ context.Context, date string) (*store.Edition, error) {
	if m.edition != nil && m.edition.Date == date {
		return m.edition, nil
	}
	return nil, nil
}
func (m *memoryWebRepo) ListEditionStoryStates(_ context.Context, date string) ([]store.StoryState, error) {
	if m.edition == nil || m.edition.Date != date {
		return nil, nil
	}
	states := make([]store.StoryState, 0, len(m.edition.Stories))
	for _, st := range m.edition.Stories {
		states = append(states, store.StoryState{
			ID:           st.ID,
			EditionDate:  st.EditionDate,
			PrimaryTopic: st.PrimaryTopic,
			ReadAt:       st.ReadAt,
			Saved:        st.Saved,
		})
	}
	return states, nil
}
func (m *memoryWebRepo) ListEditions(context.Context, int) ([]store.Edition, error) {
	if m.edition == nil {
		return nil, nil
	}
	return []store.Edition{*m.edition}, nil
}
func (m *memoryWebRepo) GetStory(_ context.Context, id int64) (*store.Story, error) {
	if m.edition == nil {
		return nil, nil
	}
	for i := range m.edition.Stories {
		if m.edition.Stories[i].ID == id {
			cp := m.edition.Stories[i]
			return &cp, nil
		}
	}
	return nil, nil
}
func (m *memoryWebRepo) SetStoryRead(_ context.Context, id int64, read bool) (bool, error) {
	if m.edition == nil {
		return false, nil
	}
	for i := range m.edition.Stories {
		if m.edition.Stories[i].ID == id {
			if read {
				now := time.Now().UTC()
				m.edition.Stories[i].ReadAt = &now
			} else {
				m.edition.Stories[i].ReadAt = nil
			}
			m.readMarked = read
			return true, nil
		}
	}
	return false, nil
}
func (m *memoryWebRepo) SetStorySaved(_ context.Context, id int64, saved bool) (bool, error) {
	if m.edition == nil {
		return false, nil
	}
	for i := range m.edition.Stories {
		if m.edition.Stories[i].ID == id {
			m.edition.Stories[i].Saved = saved
			m.savedMarked = saved
			return true, nil
		}
	}
	return false, nil
}
func (m *memoryWebRepo) ListBlockedDomains(context.Context) ([]store.BlockedDomain, error) {
	return nil, nil
}
func (m *memoryWebRepo) ListSources(context.Context, bool) ([]store.Source, error) {
	return m.sources, nil
}
func (m *memoryWebRepo) HasInterests(context.Context) (bool, error) {
	return len(m.interests) > 0, nil
}
func (m *memoryWebRepo) ListInterestsFlat(context.Context, bool) ([]store.Interest, error) {
	return m.interests, nil
}
func (m *memoryWebRepo) RequestRefresh(context.Context) (store.RefreshRequest, bool, error) {
	m.refreshQueued = true
	return store.RefreshRequest{State: store.RefreshStatePending, RequestedAt: time.Now().UTC()}, true, nil
}
func (m *memoryWebRepo) GetAIUsageSummary(context.Context, time.Time, time.Time) (store.AIUsageSummary, error) {
	m.aiUsageCalls++
	return m.aiUsageSummary, nil
}
func (m *memoryWebRepo) GetHideRead(context.Context) (bool, error) {
	return m.hideRead, nil
}
func (m *memoryWebRepo) SetHideRead(_ context.Context, hide bool) error {
	m.hideRead = hide
	return nil
}
func (m *memoryWebRepo) ListPriorStories(_ context.Context, _, _ string) ([]store.PriorStoryRef, error) {
	if m.edition == nil {
		return nil, nil
	}
	out := make([]store.PriorStoryRef, 0, len(m.edition.Stories))
	for _, st := range m.edition.Stories {
		out = append(out, store.PriorStoryRef{
			ID:           st.ID,
			EditionDate:  st.EditionDate,
			PrimaryTopic: st.PrimaryTopic,
			Title:        st.Title,
		})
	}
	return out, nil
}

func TestServerServesWithNonSQLiteRepository(t *testing.T) {
	now := time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC)
	repo := &memoryWebRepo{
		edition: &store.Edition{
			Date:         "2026-06-15",
			GeneratedAt:  now,
			StoryCount:   1,
			ArticleCount: 1,
			IntroNote:    "Curated 1 story from memory.",
			Stories: []store.Story{
				{
					ID:              42,
					EditionDate:     "2026-06-15",
					PrimaryTopic:    "Technology",
					Title:           "Storage Abstraction Enables Future Postgres Backend",
					BriefSummary:    "Web UI works seamlessly against any store.Repository implementation.",
					DetailedSummary: "Web UI works seamlessly against any store.Repository implementation while keeping SQLite zero-ops.",
					Provider:        "extractive",
				},
			},
		},
		sources:   []store.Source{{ID: 1, Name: "Memory Feed", URL: "https://example.org/rss.xml", Kind: "rss", Enabled: true}},
		interests: []store.Interest{{ID: 1, Name: "Technology", Path: "Technology", Keywords: []string{"postgres"}, Weight: 1.0, Enabled: true}},
		runtimeStatus: store.RuntimeStatus{
			Scheduler: &store.SchedulerState{Mode: "interval", Spec: "6h", Timezone: "UTC", NextRunAt: now.Add(6 * time.Hour)},
		},
	}

	srv, err := NewServer("OpenLede Memory", repo, nil, context.Background(), nil)
	if err != nil {
		t.Fatalf("NewServer(memoryWebRepo): %v", err)
	}
	srv.nowFunc = func() time.Time { return now }
	h := srv.Handler()

	for _, tc := range []struct {
		path string
		want string
	}{
		{"/", "Storage Abstraction Enables Future Postgres Backend"},
		{"/editions/2026-06-15", "Curated 1 story from memory."},
		{"/stories/42", "Web UI works seamlessly against any store.Repository implementation"},
		{"/sources", "Memory Feed"},
		{"/interests", "Technology"},
		{"/usage", "June 2026 AI Usage"},
		{"/healthz", `"status":"ok"`},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d", tc.path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), tc.want) {
			t.Errorf("GET %s body missing %q", tc.path, tc.want)
		}
	}

	// Verify GET /usage for the current month only queries GetAIUsageSummary once (no duplicate header+body query).
	beforeCalls := repo.aiUsageCalls
	usageRec := httptest.NewRecorder()
	h.ServeHTTP(usageRec, httptest.NewRequest(http.MethodGet, "/usage", nil))
	if usageRec.Code != http.StatusOK {
		t.Fatalf("GET /usage returned %d", usageRec.Code)
	}
	if got := repo.aiUsageCalls - beforeCalls; got != 1 {
		t.Errorf("expected GET /usage (current month) to call GetAIUsageSummary once, called %d times", got)
	}

	// State-changing endpoints work with zero auth friction in single-user mode.
	readReq := httptest.NewRequest(http.MethodPost, "/stories/42/read", strings.NewReader("read=1"))
	readReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	readReq.Header.Set("Sec-Fetch-Site", "same-origin")
	readRec := httptest.NewRecorder()
	h.ServeHTTP(readRec, readReq)
	if readRec.Code != http.StatusSeeOther || !repo.readMarked {
		t.Fatalf("POST /stories/42/read got %d, readMarked=%v", readRec.Code, repo.readMarked)
	}

	saveReq := httptest.NewRequest(http.MethodPost, "/stories/42/save", strings.NewReader("saved=1"))
	saveReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	saveReq.Header.Set("Sec-Fetch-Site", "same-origin")
	saveRec := httptest.NewRecorder()
	h.ServeHTTP(saveRec, saveReq)
	if saveRec.Code != http.StatusSeeOther || !repo.savedMarked {
		t.Fatalf("POST /stories/42/save got %d, savedMarked=%v", saveRec.Code, repo.savedMarked)
	}

	ingestReq := httptest.NewRequest(http.MethodPost, "/ingest", nil)
	ingestReq.Header.Set("Sec-Fetch-Site", "same-origin")
	ingestRec := httptest.NewRecorder()
	h.ServeHTTP(ingestRec, ingestReq)
	if ingestRec.Code != http.StatusSeeOther || !repo.refreshQueued {
		t.Fatalf("POST /ingest got %d, refreshQueued=%v", ingestRec.Code, repo.refreshQueued)
	}

	// Typed nil *store.Store normalizes to untyped nil so nil checks remain safe.
	var nilStore *store.Store
	nilSrv, err := NewServer("OpenLede Nil", nilStore, nil, context.Background(), nil)
	if err != nil {
		t.Fatalf("NewServer(nilStore): %v", err)
	}
	if nilSrv.Store != nil {
		t.Errorf("expected NewServer with typed nil *store.Store to normalize Store to nil")
	}
}

func TestWebStylesheetContrastAndThemeTokens(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv, err := NewServer("OpenLede Theme", st, nil, context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/style.css", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /static/style.css returned %d", rec.Code)
	}
	css := rec.Body.String()

	for _, want := range []string{
		"--link:",
		"--link-visited:",
		"--link-hover:",
		"--accent-fg:",
		"--danger-border:",
		"--code-bg:",
		"color-scheme: light dark;",
		"color-scheme: light;",
		"color-scheme: dark;",
		`:root[data-theme="light"]`,
		`:root[data-theme="dark"]`,
		`:root:not([data-theme])`,
		`:root[data-theme="system"]`,
		"@media (prefers-color-scheme: dark)",
		"\na {",
		"\na:visited {",
		"\na:hover {",
		"\n:focus-visible {",
		"\ncode {",
		"color: var(--accent-fg);",
		"@media (max-width: 640px)",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("style.css missing expected rule/token %q", want)
		}
	}

	extractRule := func(selector string) string {
		t.Helper()
		idx := strings.Index(css, "\n"+selector+" {")
		if idx < 0 {
			t.Fatalf("style.css missing rule %q", selector)
		}
		rest := css[idx+1:]
		end := strings.Index(rest, "}")
		if end < 0 {
			t.Fatalf("unterminated rule %q", selector)
		}
		return rest[:end+1]
	}

	for _, sel := range []string{".btn-primary", ".pill.active", ".theme-btn.active"} {
		rule := extractRule(sel)
		if !strings.Contains(rule, "color: var(--accent-fg);") {
			t.Errorf("rule %q must use color: var(--accent-fg);, got:\n%s", sel, rule)
		}
		lower := strings.ToLower(rule)
		for _, forbidden := range []string{"color: #fff", "color: #ffffff", "color: white"} {
			if strings.Contains(lower, forbidden) {
				t.Errorf("rule %q must not hardcode %q", sel, forbidden)
			}
		}
	}

	// Ensure explicit [data-theme="dark"] tokens and prefers-color-scheme: dark tokens stay in sync.
	normalizeBlock := func(block string) string {
		var lines []string
		for _, line := range strings.Split(block, "\n") {
			line = strings.TrimSpace(line)
			if line != "" {
				lines = append(lines, line)
			}
		}
		return strings.Join(lines, "\n")
	}
	extractBody := func(marker string) string {
		t.Helper()
		idx := strings.Index(css, marker)
		if idx < 0 {
			t.Fatalf("style.css missing marker %q", marker)
		}
		bodyStart := idx + len(marker)
		bodyEnd := strings.Index(css[bodyStart:], "}")
		if bodyEnd < 0 {
			t.Fatalf("unterminated block after %q", marker)
		}
		return normalizeBlock(css[bodyStart : bodyStart+bodyEnd])
	}
	explicitDark := extractBody(":root[data-theme=\"dark\"] {")
	mediaDark := extractBody(":root:not([data-theme]),\n  :root[data-theme=\"system\"] {")
	if explicitDark != mediaDark {
		t.Errorf("dark theme tokens diverged between [data-theme=\"dark\"] and @media (prefers-color-scheme: dark):\n--- explicit ---\n%s\n--- media ---\n%s", explicitDark, mediaDark)
	}
}

func TestWebThemePreferenceSwitcher(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srcID, err := st.AddSource(ctx, store.Source{Name: "Theme News", URL: "https://example.org/rss.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	artID, err := st.UpsertArticle(ctx, store.Article{
		SourceID: srcID, CanonicalURL: "https://example.org/a1", OriginalURL: "https://example.org/a1",
		Title: "Editorial Theme Launch", PublishedAt: now, PaywallStatus: "free", ContentHash: "h:a1", RelevanceScore: 4.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEdition(ctx, store.Edition{
		Date: "2026-12-06", GeneratedAt: now, StoryCount: 1, ArticleCount: 1,
		Stories: []store.Story{{
			PrimaryTopic:    "Design",
			Title:           "Editorial Theme Launch",
			BriefSummary:    "Switch between light, dark, and system themes.",
			DetailedSummary: "Full details about the editorial theme switcher.",
			Score:           5.0,
			Provider:        "extractive",
			Articles:        []store.Article{{ID: artID, CanonicalURL: "https://example.org/a1"}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	ed, err := st.GetEdition(ctx, "2026-12-06")
	if err != nil || ed == nil || len(ed.Stories) != 1 {
		t.Fatalf("GetEdition failed: %+v err=%v", ed, err)
	}
	storyID := ed.Stories[0].ID

	srv, err := NewServer("OpenLede Theme", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// 1. Missing cookie defaults to data-theme="system" and marks System active.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / returned %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `<html lang="en" data-theme="system">`) {
		t.Errorf("expected default data-theme=\"system\" on <html>")
	}
	if !strings.Contains(body, `action="/preferences/theme"`) {
		t.Errorf("expected theme switcher form in masthead")
	}
	if !strings.Contains(body, `class="theme-btn active" type="submit" name="theme" value="system" aria-pressed="true"`) {
		t.Errorf("expected System button active by default")
	}
	if strings.Contains(body, "<script>") || strings.Contains(body, "onclick=") {
		t.Errorf("GET / must not emit inline <script> tags or inline event handlers")
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
		t.Errorf("expected strict CSP default-src 'self', got %q", csp)
	}
	// Verify the theme switcher itself requires zero JS by checking a script-free page (/interests).
	noScriptRec := httptest.NewRecorder()
	h.ServeHTTP(noScriptRec, httptest.NewRequest(http.MethodGet, "/interests", nil))
	if noScriptRec.Code != http.StatusOK {
		t.Fatalf("GET /interests returned %d", noScriptRec.Code)
	}
	if strings.Contains(noScriptRec.Body.String(), "<script") {
		t.Errorf("theme switcher on /interests must not emit inline or external <script> tags")
	}

	// 2. Invalid or tampered cookie values safely fall back to data-theme="system".
	for _, badCookie := range []string{"sepia", `light"><script>alert(1)</script>`, "AUTO", ""} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Cookie", themeCookieName+"="+badCookie)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if !strings.Contains(rec.Body.String(), `<html lang="en" data-theme="system">`) {
			t.Errorf("cookie %q should fall back to data-theme=\"system\"", badCookie)
		}
		if strings.Contains(rec.Body.String(), "<script>") {
			t.Errorf("cookie %q must never inject script markup", badCookie)
		}
	}

	// 3. Cross-origin POST /preferences/theme must be rejected by CSRF protection.
	for _, tc := range []struct {
		name    string
		url     string
		secSite string
		origin  string
	}{
		{"cross-site", "http://example.local/preferences/theme", "cross-site", "https://evil.example"},
		{"lan-origin-null", "http://192.168.1.50:8080/preferences/theme", "", "null"},
		{"lan-origin-mismatch", "http://192.168.1.50:8080/preferences/theme", "", "http://evil.example"},
	} {
		form := url.Values{"theme": {"dark"}, "return_to": {"/"}}
		req := httptest.NewRequest(http.MethodPost, tc.url, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if tc.secSite != "" {
			req.Header.Set("Sec-Fetch-Site", tc.secSite)
		}
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: expected 403 Forbidden, got %d", tc.name, rec.Code)
		}
		if len(rec.Result().Cookies()) != 0 {
			t.Errorf("%s: rejected CSRF request must not set cookie", tc.name)
		}
	}

	// 4. Invalid theme form values return 400 Bad Request and do not set a cookie.
	for _, invalidTheme := range []string{"", "sepia", "auto", "dark-mode"} {
		form := url.Values{"theme": {invalidTheme}, "return_to": {"/sources"}}
		req := httptest.NewRequest(http.MethodPost, "/preferences/theme", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("theme=%q: expected 400 Bad Request, got %d", invalidTheme, rec.Code)
		}
		if len(rec.Result().Cookies()) != 0 {
			t.Errorf("theme=%q: invalid request must not set cookie", invalidTheme)
		}
	}

	// 5. Open-redirect values in return_to fall back to "/".
	for _, badTarget := range []string{
		"",
		"https://evil.example/phish",
		"http://evil.example/phish",
		"//evil.example/phish",
		`/\evil.example`,
		"javascript:alert(1)",
		"/ok\r\nLocation: https://evil.example",
	} {
		form := url.Values{"theme": {"light"}, "return_to": {badTarget}}
		req := httptest.NewRequest(http.MethodPost, "/preferences/theme", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
			t.Errorf("return_to=%q: expected 303 -> /, got %d -> %q", badTarget, rec.Code, rec.Header().Get("Location"))
		}
	}

	// 6. Valid POST sets cookie attributes properly and redirects to safe local return_to (preserving query params).
	postTheme := func(rawURL, themeVal, returnTo, origin, forwardedProto string) (*httptest.ResponseRecorder, *http.Cookie) {
		t.Helper()
		form := url.Values{"theme": {themeVal}, "return_to": {returnTo}}
		req := httptest.NewRequest(http.MethodPost, rawURL, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			req.Header.Set("Origin", origin)
		} else {
			req.Header.Set("Sec-Fetch-Site", "same-origin")
		}
		if forwardedProto != "" {
			req.Header.Set("X-Forwarded-Proto", forwardedProto)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var themeCookie *http.Cookie
		for _, c := range rec.Result().Cookies() {
			if c.Name == themeCookieName {
				themeCookie = c
				break
			}
		}
		return rec, themeCookie
	}

	rec, cookie := postTheme("http://192.168.1.50:8080/preferences/theme", " DARK ", "/?topic=Design&filter=unread", "http://192.168.1.50:8080", "")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?topic=Design&filter=unread" {
		t.Fatalf("expected 303 -> /?topic=Design&filter=unread, got %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	if cookie == nil {
		t.Fatal("expected openlede_theme cookie to be set")
	}
	if cookie.Value != "dark" || cookie.Path != "/" || cookie.SameSite != http.SameSiteLaxMode || !cookie.HttpOnly || cookie.MaxAge <= 0 || cookie.Secure {
		t.Errorf("unexpected plain-HTTP cookie attributes: %+v", cookie)
	}

	// Behind an HTTPS reverse proxy, cookie gets Secure=true.
	rec, httpsCookie := postTheme("http://news.example.com/preferences/theme", "light", "/sources", "", "https")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/sources" {
		t.Fatalf("expected 303 -> /sources, got %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	if httpsCookie == nil || httpsCookie.Value != "light" || !httpsCookie.Secure {
		t.Errorf("expected Secure light cookie behind HTTPS proxy, got %+v", httpsCookie)
	}

	// 7. Cookie preference renders across every page with accurate data-theme, active button, and canonical return_to.
	pages := []struct {
		reqPath      string
		wantReturnTo string
	}{
		{"/", "/"},
		{"/?topic=Design&filter=unread", "/?filter=unread&topic=Design"},
		{"/editions/2026-12-06", "/editions/2026-12-06"},
		{fmt.Sprintf("/stories/%d", storyID), fmt.Sprintf("/stories/%d", storyID)},
		{"/search?q=theme&saved=1", "/search?q=theme&saved=1"},
		{"/sources", "/sources"},
		{"/interests", "/interests"},
		{"/usage", "/usage"},
	}
	for _, mode := range []string{"light", "dark", "system"} {
		for _, page := range pages {
			req := httptest.NewRequest(http.MethodGet, page.reqPath, nil)
			req.AddCookie(&http.Cookie{Name: themeCookieName, Value: mode})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s (theme=%s) returned %d", page.reqPath, mode, rec.Code)
			}
			body := rec.Body.String()
			wantHTML := fmt.Sprintf(`<html lang="en" data-theme="%s">`, mode)
			if !strings.Contains(body, wantHTML) {
				t.Errorf("GET %s (theme=%s) missing %s", page.reqPath, mode, wantHTML)
			}
			wantActive := fmt.Sprintf(`class="theme-btn active" type="submit" name="theme" value="%s" aria-pressed="true"`, mode)
			if !strings.Contains(body, wantActive) {
				t.Errorf("GET %s (theme=%s) missing active button %s", page.reqPath, mode, wantActive)
			}
			wantReturnTo := fmt.Sprintf(`<input type="hidden" name="return_to" value="%s">`, html.EscapeString(page.wantReturnTo))
			if !strings.Contains(body, wantReturnTo) {
				t.Errorf("GET %s (theme=%s) missing %s", page.reqPath, mode, wantReturnTo)
			}
		}
	}
}

func TestStoryDetailSummarizationCostDisplay(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srcID, err := st.AddSource(ctx, store.Source{Name: "Cost Wire", URL: "https://costwire.example/rss.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)

	cases := []struct {
		name             string
		provider         string
		promptTokens     int
		completionTokens int
		costUSD          float64
		costKnown        bool
		wantContains     []string
		wantAbsent       []string
	}{
		{
			name:             "priced_gemini_story",
			provider:         "gemini:gemini-2.5-flash",
			promptTokens:     1200,
			completionTokens: 160,
			costUSD:          0.0004,
			costKnown:        true,
			wantContains: []string{
				`Summarized via <code>gemini:gemini-2.5-flash</code> · <span class="story-cost" title="1,200 input &#43; 160 output tokens (1,360 total)">$0.0004</span>`,
			},
		},
		{
			name:             "micro_cost_story",
			provider:         "gemini:gemini-2.5-flash-lite",
			promptTokens:     300,
			completionTokens: 50,
			costUSD:          0.00005,
			costKnown:        true,
			wantContains: []string{
				`&lt;$0.0001</span>`,
				`title="300 input &#43; 50 output tokens (350 total) · ~$0.000050"`,
			},
		},
		{
			name:             "ollama_local_free",
			provider:         "ollama:llama3.2",
			promptTokens:     950,
			completionTokens: 210,
			costUSD:          0,
			costKnown:        true,
			wantContains: []string{
				`Summarized via <code>ollama:llama3.2</code> · <span class="story-cost" title="950 input &#43; 210 output tokens (1,160 total)">Local (free)</span>`,
			},
		},
		{
			name:       "extractive_omits_cost",
			provider:   "extractive",
			costKnown:  true,
			wantAbsent: []string{`class="story-cost"`, `Cost n/a`, `Local (free)`},
		},
		{
			name:             "unpriced_custom_model",
			provider:         "openai:my-custom-llm",
			promptTokens:     1500,
			completionTokens: 400,
			costUSD:          0,
			costKnown:        false,
			wantContains: []string{
				`Summarized via <code>openai:my-custom-llm</code> · <span class="story-cost" title="1,500 input &#43; 400 output tokens (1,900 total) · configure summarizer.pricing to estimate cost">Cost n/a</span>`,
			},
		},
		{
			name:      "legacy_cloud_story_without_usage",
			provider:  "openai:gpt-4o-mini",
			costKnown: false,
			wantContains: []string{
				`Summarized via <code>openai:gpt-4o-mini</code> · <span class="story-cost" title="Token usage or model pricing unavailable">Cost n/a</span>`,
			},
		},
	}

	var stories []store.Story
	for i, tc := range cases {
		url := fmt.Sprintf("https://costwire.example/article-%d", i+1)
		artID, err := st.UpsertArticle(ctx, store.Article{
			SourceID: srcID, CanonicalURL: url, OriginalURL: url,
			Title: "Article " + tc.name, PublishedAt: now, PaywallStatus: "free",
			ContentHash: fmt.Sprintf("hash-%d", i+1), RelevanceScore: float64(len(cases) - i),
		})
		if err != nil {
			t.Fatal(err)
		}
		stories = append(stories, store.Story{
			ClusterKey:       fmt.Sprintf("ck-%d", i+1),
			PrimaryTopic:     "Tech",
			Title:            "Story " + tc.name,
			BriefSummary:     "Brief " + tc.name,
			DetailedSummary:  "Detailed " + tc.name,
			Score:            float64(len(cases) - i),
			Provider:         tc.provider,
			PromptTokens:     tc.promptTokens,
			CompletionTokens: tc.completionTokens,
			CostUSD:          tc.costUSD,
			CostKnown:        tc.costKnown,
			Articles:         []store.Article{{ID: artID, CanonicalURL: url}},
		})
	}
	if err := st.SaveEdition(ctx, store.Edition{
		Date: "2026-12-06", GeneratedAt: now, StoryCount: len(stories), ArticleCount: len(stories),
		Stories: stories,
	}); err != nil {
		t.Fatal(err)
	}
	ed, err := st.GetEdition(ctx, "2026-12-06")
	if err != nil || ed == nil || len(ed.Stories) != len(cases) {
		t.Fatalf("GetEdition failed: (%+v, %v)", ed, err)
	}

	srv, err := NewServer("OpenLede Cost", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			storyID := ed.Stories[i].ID
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d", storyID), nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /stories/%d returned %d", storyID, rec.Code)
			}
			body := rec.Body.String()
			for _, want := range tc.wantContains {
				if !strings.Contains(body, want) {
					t.Errorf("story HTML missing %q\nbody excerpt around meta:\n%s", want, body)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(body, absent) {
					t.Errorf("story HTML unexpectedly contained %q", absent)
				}
			}
		})
	}
}

func TestFormatStoryCostAndIntCommasEdgeCases(t *testing.T) {
	nanDisp := formatStoryCost(&store.Story{
		Provider:  "openai:gpt-4o-mini",
		CostUSD:   math.NaN(),
		CostKnown: true,
	})
	if nanDisp.Label != "Cost n/a" {
		t.Errorf("expected Cost n/a for NaN cost, got %+v", nanDisp)
	}

	infDisp := formatStoryCost(&store.Story{
		Provider:  "openai:gpt-4o-mini",
		CostUSD:   math.Inf(1),
		CostKnown: true,
	})
	if infDisp.Label != "Cost n/a" {
		t.Errorf("expected Cost n/a for +Inf cost, got %+v", infDisp)
	}

	if got := formatCostUSD(math.NaN()); got != "$0.00" {
		t.Errorf("formatCostUSD(NaN) = %q, want $0.00", got)
	}
	if got := formatIntCommas(math.MinInt); !strings.HasPrefix(got, "-") || !strings.Contains(got, ",") {
		t.Errorf("unexpected formatIntCommas(math.MinInt) = %q", got)
	}
	if got := formatIntCommas(-1234567); got != "-1,234,567" {
		t.Errorf("formatIntCommas(-1234567) = %q, want -1,234,567", got)
	}
}

func TestCalendarMonthBoundsTimezoneHandling(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatal(err)
	}

	// Negative UTC offset + year rollover: Dec 2026 in America/New_York (EST = UTC-5).
	start, end, label := calendarMonthBounds(time.Date(2026, 12, 15, 10, 0, 0, 0, ny), ny)
	if wantStart := time.Date(2026, 12, 1, 5, 0, 0, 0, time.UTC); !start.Equal(wantStart) {
		t.Errorf("NY Dec start = %v, want %v", start, wantStart)
	}
	if wantEnd := time.Date(2027, 1, 1, 5, 0, 0, 0, time.UTC); !end.Equal(wantEnd) {
		t.Errorf("NY Dec end = %v, want %v", end, wantEnd)
	}
	if label != "Dec" {
		t.Errorf("NY Dec label = %q, want Dec", label)
	}

	// Positive UTC offset crossing month boundary ahead of UTC:
	// 2026-11-30T16:00:00Z is already 2026-12-01 01:00 JST in Tokyo.
	start, end, label = calendarMonthBounds(time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC), tokyo)
	if wantStart := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC); !start.Equal(wantStart) {
		t.Errorf("Tokyo Dec start = %v, want %v", start, wantStart)
	}
	if wantEnd := time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC); !end.Equal(wantEnd) {
		t.Errorf("Tokyo Dec end = %v, want %v", end, wantEnd)
	}
	if label != "Dec" {
		t.Errorf("Tokyo Dec label = %q, want Dec", label)
	}

	// DST transition month (March 2026 in America/New_York: EST -> EDT).
	start, end, label = calendarMonthBounds(time.Date(2026, 3, 15, 12, 0, 0, 0, ny), ny)
	if wantStart := time.Date(2026, 3, 1, 5, 0, 0, 0, time.UTC); !start.Equal(wantStart) {
		t.Errorf("NY Mar start = %v, want %v", start, wantStart)
	}
	if wantEnd := time.Date(2026, 4, 1, 4, 0, 0, 0, time.UTC); !end.Equal(wantEnd) {
		t.Errorf("NY Mar end = %v, want %v", end, wantEnd)
	}
	if label != "Mar" {
		t.Errorf("NY Mar label = %q, want Mar", label)
	}

	// Leap-year February 2028 in UTC.
	start, end, label = calendarMonthBounds(time.Date(2028, 2, 29, 23, 0, 0, 0, time.UTC), time.UTC)
	if wantStart := time.Date(2028, 2, 1, 0, 0, 0, 0, time.UTC); !start.Equal(wantStart) {
		t.Errorf("Leap Feb start = %v, want %v", start, wantStart)
	}
	if wantEnd := time.Date(2028, 3, 1, 0, 0, 0, 0, time.UTC); !end.Equal(wantEnd) {
		t.Errorf("Leap Feb end = %v, want %v", end, wantEnd)
	}
	if label != "Feb" {
		t.Errorf("Leap Feb label = %q, want Feb", label)
	}
}

func TestFormatMonthlyAISpendCases(t *testing.T) {
	// Empty -> hidden.
	if got := formatMonthlyAISpend(store.AIUsageSummary{}, "Dec"); got.Label != "" {
		t.Errorf("expected empty spend hidden, got %+v", got)
	}
	// Extractive-only -> hidden.
	if got := formatMonthlyAISpend(store.AIUsageSummary{
		CallCount: 3,
		Breakdown: []store.AIUsageBreakdown{{Operation: store.AIUsageOpSummarize, Provider: "extractive", CallCount: 3}},
	}, "Dec"); got.Label != "" {
		t.Errorf("expected extractive-only spend hidden, got %+v", got)
	}
	// Ollama-only -> Free (local).
	ollamaDisp := formatMonthlyAISpend(store.AIUsageSummary{
		CallCount:        4,
		PromptTokens:     3200,
		CompletionTokens: 800,
		CostUSD:          0,
		Breakdown: []store.AIUsageBreakdown{{
			Operation: store.AIUsageOpSummarize, Provider: "ollama", Model: "llama3.2",
			CallCount: 4, PromptTokens: 3200, CompletionTokens: 800,
		}},
	}, "Dec")
	if ollamaDisp.Label != "Dec AI spend: Free (local)" {
		t.Errorf("ollama label = %q, want %q", ollamaDisp.Label, "Dec AI spend: Free (local)")
	}
	if !strings.Contains(ollamaDisp.Tooltip, "4 calls") || !strings.Contains(ollamaDisp.Tooltip, "ollama:llama3.2") {
		t.Errorf("ollama tooltip missing details: %q", ollamaDisp.Tooltip)
	}

	// Priced cloud multi-operation -> $0.14.
	pricedDisp := formatMonthlyAISpend(store.AIUsageSummary{
		CallCount:        18,
		PromptTokens:     40000,
		CompletionTokens: 8000,
		CostUSD:          0.14,
		Breakdown: []store.AIUsageBreakdown{
			{Operation: store.AIUsageOpSummarize, Provider: "gemini", Model: "gemini-2.5-flash", CallCount: 15, CostUSD: 0.12},
			{Operation: "embed", Provider: "openai", Model: "text-embedding-3-small", CallCount: 3, CostUSD: 0.02},
		},
	}, "Dec")
	if pricedDisp.Label != "Dec AI spend: $0.14" {
		t.Errorf("priced label = %q, want %q", pricedDisp.Label, "Dec AI spend: $0.14")
	}
	if !strings.Contains(pricedDisp.Tooltip, "18 calls") || !strings.Contains(pricedDisp.Tooltip, "40,000 input + 8,000 output tokens") ||
		!strings.Contains(pricedDisp.Tooltip, "summarize (gemini:gemini-2.5-flash)") || !strings.Contains(pricedDisp.Tooltip, "embed (openai:text-embedding-3-small)") {
		t.Errorf("priced tooltip missing expected breakdown: %q", pricedDisp.Tooltip)
	}

	// Sub-cent cloud cost keeps 4 decimals; micro cost uses <$0.0001.
	subCent := formatMonthlyAISpend(store.AIUsageSummary{
		CallCount: 2, CostUSD: 0.0042,
		Breakdown: []store.AIUsageBreakdown{{Operation: store.AIUsageOpSummarize, Provider: "openai", Model: "gpt-4o-mini", CallCount: 2, CostUSD: 0.0042}},
	}, "Dec")
	if subCent.Label != "Dec AI spend: $0.0042" {
		t.Errorf("sub-cent label = %q, want %q", subCent.Label, "Dec AI spend: $0.0042")
	}
	micro := formatMonthlyAISpend(store.AIUsageSummary{
		CallCount: 1, CostUSD: 0.00005,
		Breakdown: []store.AIUsageBreakdown{{Operation: store.AIUsageOpSummarize, Provider: "gemini", Model: "gemini-2.5-flash-lite", CallCount: 1, CostUSD: 0.00005}},
	}, "Dec")
	if micro.Label != "Dec AI spend: <$0.0001" {
		t.Errorf("micro label = %q, want %q", micro.Label, "Dec AI spend: <$0.0001")
	}

	// Mixed priced + unpriced -> $0.14+ with pricing hint in tooltip.
	mixed := formatMonthlyAISpend(store.AIUsageSummary{
		CallCount: 5, CostUSD: 0.14, UnknownCostCalls: 2,
		Breakdown: []store.AIUsageBreakdown{
			{Operation: store.AIUsageOpSummarize, Provider: "gemini", Model: "gemini-2.5-flash", CallCount: 3, CostUSD: 0.14},
			{Operation: "grade", Provider: "openai", Model: "custom-grader", CallCount: 2, UnknownCostCalls: 2},
		},
	}, "Dec")
	if mixed.Label != "Dec AI spend: $0.14+" {
		t.Errorf("mixed label = %q, want %q", mixed.Label, "Dec AI spend: $0.14+")
	}
	if !strings.Contains(mixed.Tooltip, "2 calls unpriced") || !strings.Contains(mixed.Tooltip, "summarizer.pricing") {
		t.Errorf("mixed tooltip missing unpriced hint: %q", mixed.Tooltip)
	}

	// Mixed micro cost (<$0.0001) + unpriced -> "$0.00+" (never contradictory "<$0.0001+").
	microMixed := formatMonthlyAISpend(store.AIUsageSummary{
		CallCount: 2, CostUSD: 0.00004, UnknownCostCalls: 1,
		Breakdown: []store.AIUsageBreakdown{
			{Operation: store.AIUsageOpSummarize, Provider: "gemini", Model: "gemini-2.5-flash-lite", CallCount: 1, CostUSD: 0.00004},
			{Operation: "grade", Provider: "openai", Model: "custom-grader", CallCount: 1, UnknownCostCalls: 1},
		},
	}, "Dec")
	if microMixed.Label != "Dec AI spend: $0.00+" {
		t.Errorf("micro mixed label = %q, want %q", microMixed.Label, "Dec AI spend: $0.00+")
	}

	// Extractive rows mixed with LLM rows are excluded consistently from totals and tooltip.
	mixedExtractive := formatMonthlyAISpend(store.AIUsageSummary{
		CallCount: 5, PromptTokens: 1000, CompletionTokens: 200, CostUSD: 0.14,
		Breakdown: []store.AIUsageBreakdown{
			{Operation: store.AIUsageOpSummarize, Provider: "gemini", Model: "gemini-2.5-flash", CallCount: 2, PromptTokens: 1000, CompletionTokens: 200, CostUSD: 0.14},
			{Operation: store.AIUsageOpSummarize, Provider: "extractive", CallCount: 3},
		},
	}, "Dec")
	if mixedExtractive.Label != "Dec AI spend: $0.14" || !strings.HasPrefix(mixedExtractive.Tooltip, "2 calls ·") || strings.Contains(mixedExtractive.Tooltip, "extractive") {
		t.Errorf("expected extractive rows excluded from totals and tooltip, got %+v", mixedExtractive)
	}

	// All unpriced -> Cost n/a.
	unpriced := formatMonthlyAISpend(store.AIUsageSummary{
		CallCount: 3, UnknownCostCalls: 3,
		Breakdown: []store.AIUsageBreakdown{{Operation: store.AIUsageOpSummarize, Provider: "openai", Model: "my-custom", CallCount: 3, UnknownCostCalls: 3}},
	}, "Dec")
	if unpriced.Label != "Dec AI spend: Cost n/a" {
		t.Errorf("unpriced label = %q, want %q", unpriced.Label, "Dec AI spend: Cost n/a")
	}

	// Non-finite cost guard -> Cost n/a.
	nanDisp := formatMonthlyAISpend(store.AIUsageSummary{CallCount: 1, CostUSD: math.NaN()}, "Dec")
	if nanDisp.Label != "Dec AI spend: Cost n/a" {
		t.Errorf("NaN label = %q, want %q", nanDisp.Label, "Dec AI spend: Cost n/a")
	}
}

func TestWebMonthlyAISpendDisplayAndUsagePage(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer("OpenLede Spend", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Run server clock in America/New_York on Dec 10, 2026.
	srv.nowFunc = func() time.Time { return time.Date(2026, 12, 10, 9, 0, 0, 0, ny) }
	h := srv.Handler()

	// 1. With no AI usage, status bar and footer are omitted and /usage renders clean empty state.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / returned %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "status-spend") || strings.Contains(rec.Body.String(), "AI spend") {
		t.Errorf("expected no AI spend display when ledger is empty")
	}

	usageRec := httptest.NewRecorder()
	h.ServeHTTP(usageRec, httptest.NewRequest(http.MethodGet, "/usage", nil))
	if usageRec.Code != http.StatusOK {
		t.Fatalf("GET /usage (empty) returned %d", usageRec.Code)
	}
	if !strings.Contains(usageRec.Body.String(), "No AI Usage Recorded for December 2026") {
		t.Errorf("expected empty state on /usage, got:\n%s", usageRec.Body.String())
	}
	if strings.Contains(usageRec.Body.String(), "<script") {
		t.Errorf("/usage must not emit <script> tags")
	}

	// 2. Record usage across timezone boundaries and operations:
	//    - Nov 30 21:00 EST (2026-12-01T02:00:00Z) -> belongs to November, NOT December in America/New_York.
	//    - Dec 1 00:15 EST  (2026-12-01T05:15:00Z) -> December summarize (gemini:gemini-2.5-flash, $0.10).
	//    - Dec 31 22:00 EST (2027-01-01T03:00:00Z) -> December embed (openai:text-embedding-3-small, $0.04).
	for _, u := range []store.AIUsage{
		{
			CreatedAt:        time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC),
			Operation:        store.AIUsageOpSummarize,
			Provider:         "openai",
			Model:            "gpt-4o",
			PromptTokens:     5000,
			CompletionTokens: 1000,
			CostUSD:          0.95,
			CostKnown:        true,
		},
		{
			CreatedAt:        time.Date(2026, 12, 1, 5, 15, 0, 0, time.UTC),
			Operation:        store.AIUsageOpSummarize,
			Provider:         "gemini",
			Model:            "gemini-2.5-flash",
			PromptTokens:     12000,
			CompletionTokens: 2500,
			CostUSD:          0.10,
			CostKnown:        true,
		},
		{
			CreatedAt:        time.Date(2027, 1, 1, 3, 0, 0, 0, time.UTC),
			Operation:        "embed",
			Provider:         "openai",
			Model:            "text-embedding-3-small",
			PromptTokens:     8000,
			CompletionTokens: 0,
			CostUSD:          0.04,
			CostKnown:        true,
		},
	} {
		if _, err := st.RecordAIUsage(ctx, u); err != nil {
			t.Fatalf("RecordAIUsage: %v", err)
		}
	}

	// 3. Layout renders "Dec AI spend: $0.14" in status-bar and site-footer (excluding the Nov 30 EST $0.95 call).
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / returned %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `class="status-bar"`) || !strings.Contains(body, `class="site-footer"`) {
		t.Errorf("expected both status-bar and site-footer visible when monthly AI spend exists")
	}
	if !strings.Contains(body, `>Dec AI spend: $0.14</a>`) {
		t.Errorf("expected 'Dec AI spend: $0.14' link in layout, got body:\n%s", body)
	}
	if strings.Contains(body, "$1.09") || strings.Contains(body, "$0.95") {
		t.Errorf("November EST usage leaked into December spend display")
	}
	if !strings.Contains(body, `href="/usage"`) || !strings.Contains(body, "20,000 input &#43; 2,500 output tokens (22,500 total)") {
		t.Errorf("expected /usage link and token breakdown tooltip in layout")
	}

	// 4. Dedicated /usage page shows December summary and breakdown by operation & provider:model.
	usageRec = httptest.NewRecorder()
	h.ServeHTTP(usageRec, httptest.NewRequest(http.MethodGet, "/usage", nil))
	if usageRec.Code != http.StatusOK {
		t.Fatalf("GET /usage returned %d", usageRec.Code)
	}
	uBody := usageRec.Body.String()
	for _, want := range []string{
		"December 2026 AI Usage",
		"Calendar month in America/New_York",
		"$0.14",
		"20,000",
		"2,500",
		"22,500",
		"<code>gemini:gemini-2.5-flash</code>",
		"<code>openai:text-embedding-3-small</code>",
		"summarize",
		"embed",
		`href="/usage?month=2026-11"`,
	} {
		if !strings.Contains(uBody, want) {
			t.Errorf("GET /usage missing %q", want)
		}
	}

	// 5. Navigating to previous month (?month=2026-11) shows the Nov 30 EST ($0.95) record and canonical return_to.
	novRec := httptest.NewRecorder()
	h.ServeHTTP(novRec, httptest.NewRequest(http.MethodGet, "/usage?month=2026-11", nil))
	if novRec.Code != http.StatusOK {
		t.Fatalf("GET /usage?month=2026-11 returned %d", novRec.Code)
	}
	novBody := novRec.Body.String()
	for _, want := range []string{
		"November 2026 AI Usage",
		"$0.95",
		"<code>openai:gpt-4o</code>",
		`<a class="pill active" href="/usage">Current Month</a>`,
		`<input type="hidden" name="return_to" value="/usage?month=2026-11">`,
	} {
		if !strings.Contains(novBody, want) {
			t.Errorf("GET /usage?month=2026-11 missing %q", want)
		}
	}

	// 5b. Out-of-range months (below minUsageYear or in the future) fall back safely to the current month,
	// and the minimum supported month (2000-01) omits the Prev link.
	for _, badMonth := range []string{"0001-01", "1999-12", "2099-05", "not-a-month"} {
		badRec := httptest.NewRecorder()
		h.ServeHTTP(badRec, httptest.NewRequest(http.MethodGet, "/usage?month="+badMonth, nil))
		if badRec.Code != http.StatusOK || !strings.Contains(badRec.Body.String(), "December 2026 AI Usage") {
			t.Errorf("GET /usage?month=%s should fall back to December 2026, got status=%d", badMonth, badRec.Code)
		}
	}
	minRec := httptest.NewRecorder()
	h.ServeHTTP(minRec, httptest.NewRequest(http.MethodGet, "/usage?month=2000-01", nil))
	if minRec.Code != http.StatusOK || !strings.Contains(minRec.Body.String(), "January 2000 AI Usage") {
		t.Fatalf("GET /usage?month=2000-01 returned %d", minRec.Code)
	}
	if strings.Contains(minRec.Body.String(), "1999-12") {
		t.Errorf("GET /usage?month=2000-01 must omit Prev link below minUsageYear")
	}

	// 6. Adding an unpriced custom model call in December updates label to "$0.14+" and displays config guidance on /usage.
	if _, err := st.RecordAIUsage(ctx, store.AIUsage{
		CreatedAt:        time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC),
		Operation:        "grade",
		Provider:         "openai",
		Model:            "custom-grader",
		PromptTokens:     500,
		CompletionTokens: 100,
		CostUSD:          0,
		CostKnown:        false,
	}); err != nil {
		t.Fatalf("RecordAIUsage unpriced: %v", err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage", nil))
	if !strings.Contains(rec.Body.String(), `>Dec AI spend: $0.14&#43;</a>`) {
		t.Errorf("expected partial spend indicator '$0.14+' when unpriced calls exist")
	}
	if !strings.Contains(rec.Body.String(), "1 call lacked pricing") || !strings.Contains(rec.Body.String(), "summarizer.pricing") {
		t.Errorf("expected unpriced call guidance on /usage page")
	}

	// 6b. Split-container mode: server clock in UTC inherits SchedulerState.Timezone (America/New_York)
	// so the calendar-month window stays aligned to the daemon's configured timezone.
	if err := st.SetSchedulerState(ctx, store.SchedulerState{
		Mode:      "daily",
		Spec:      "06:30",
		Timezone:  "America/New_York",
		NextRunAt: time.Date(2026, 12, 11, 6, 30, 0, 0, ny),
	}); err != nil {
		t.Fatalf("SetSchedulerState: %v", err)
	}
	srv.nowFunc = func() time.Time { return time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC) }
	splitRec := httptest.NewRecorder()
	h.ServeHTTP(splitRec, httptest.NewRequest(http.MethodGet, "/", nil))
	splitBody := splitRec.Body.String()
	if !strings.Contains(splitBody, `>Dec AI spend: $0.14&#43;</a>`) {
		t.Errorf("expected split-container UTC server to inherit NY month bounds ($0.14+), got:\n%s", splitBody)
	}
	if strings.Contains(splitBody, "$1.09") {
		t.Errorf("split-container UTC server leaked Nov EST usage into December")
	}

	// 7. Separate Ollama-only store displays "Free (local)" cleanly.
	ollamaStore, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer ollamaStore.Close()
	if _, err := ollamaStore.RecordAIUsage(ctx, store.AIUsage{
		CreatedAt:        time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC),
		Operation:        store.AIUsageOpSummarize,
		Provider:         "ollama",
		Model:            "llama3.2",
		PromptTokens:     1100,
		CompletionTokens: 250,
		CostUSD:          0,
		CostKnown:        true,
	}); err != nil {
		t.Fatal(err)
	}
	ollamaSrv, err := NewServer("OpenLede Local", ollamaStore, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	ollamaSrv.nowFunc = func() time.Time { return time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC) }
	localRec := httptest.NewRecorder()
	ollamaSrv.Handler().ServeHTTP(localRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(localRec.Body.String(), `>Dec AI spend: Free (local)</a>`) {
		t.Errorf("expected 'Dec AI spend: Free (local)' for Ollama-only instance")
	}
}

func TestWebInterestsMaxStoriesAddEditAndPill(t *testing.T) {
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

	postForm := func(path string, form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Add interest with explicit max_stories=3.
	rec := postForm("/interests", url.Values{
		"name":        {"Finance"},
		"keywords":    {"markets, inflation"},
		"weight":      {"1.2"},
		"max_stories": {"3"},
	})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/interests" {
		t.Fatalf("POST /interests (Finance): got %d (%s)", rec.Code, rec.Body.String())
	}

	// 2. Add interest with blank max_stories -> inherits default (0).
	rec = postForm("/interests", url.Values{
		"name":        {"Technology"},
		"keywords":    {"golang, linux"},
		"weight":      {"1.5"},
		"max_stories": {""},
	})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /interests (Technology): got %d (%s)", rec.Code, rec.Body.String())
	}

	// 3. Invalid max_stories on Add returns 400.
	for _, bad := range []string{"-1", "abc", "2.5", "999999999999999999999"} {
		if r := postForm("/interests", url.Values{
			"name":        {"Bad" + bad},
			"keywords":    {"test"},
			"weight":      {"1.0"},
			"max_stories": {bad},
		}); r.Code != http.StatusBadRequest {
			t.Errorf("POST /interests max_stories=%q: expected 400, got %d", bad, r.Code)
		}
	}

	flat, err := st.ListInterestsFlat(ctx, false)
	if err != nil || len(flat) != 2 {
		t.Fatalf("ListInterestsFlat: (%+v, %v)", flat, err)
	}
	byName := make(map[string]store.Interest, len(flat))
	for _, it := range flat {
		byName[it.Name] = it
	}
	if byName["Finance"].MaxStories != 3 || byName["Technology"].MaxStories != 0 {
		t.Fatalf("unexpected persisted MaxStories: Finance=%d Technology=%d", byName["Finance"].MaxStories, byName["Technology"].MaxStories)
	}

	// 4. GET /interests shows subtle pill for Finance and pre-populates its edit input, but omits pill for Technology.
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/interests", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /interests returned %d", getRec.Code)
	}
	body := getRec.Body.String()
	if !strings.Contains(body, `name="max_stories"`) {
		t.Errorf("expected max_stories input in /interests form")
	}
	if !strings.Contains(body, ">Max 3/day<") {
		t.Errorf("expected subtle 'Max 3/day' pill for Finance, got:\n%s", body)
	}
	if !strings.Contains(body, fmt.Sprintf(`id="edit-max-stories-%d" name="max_stories" type="number" step="1" min="0" placeholder="Default / inherit" value="3"`, byName["Finance"].ID)) {
		t.Errorf("expected Finance edit form max_stories pre-populated with value=\"3\"")
	}
	if strings.Contains(body, ">Max 0/day<") {
		t.Errorf("did not expect a pill for MaxStories=0")
	}

	// 5. Invalid max_stories on Edit returns 400.
	editFinance := fmt.Sprintf("/interests/%d", byName["Finance"].ID)
	for _, bad := range []string{"-2", "nope", "3.1", "999999999999999999999"} {
		if r := postForm(editFinance, url.Values{
			"name":        {"Finance"},
			"keywords":    {"markets"},
			"weight":      {"1.2"},
			"max_stories": {bad},
		}); r.Code != http.StatusBadRequest {
			t.Errorf("POST %s max_stories=%q: expected 400, got %d", editFinance, bad, r.Code)
		}
	}

	// 6. Edit Finance to max_stories=8, then clear to blank (0).
	rec = postForm(editFinance, url.Values{
		"name":        {"Finance"},
		"keywords":    {"markets, inflation"},
		"weight":      {"1.2"},
		"max_stories": {"8"},
	})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST %s max_stories=8: got %d (%s)", editFinance, rec.Code, rec.Body.String())
	}
	getRec = httptest.NewRecorder()
	h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/interests", nil))
	if !strings.Contains(getRec.Body.String(), ">Max 8/day<") {
		t.Errorf("expected updated 'Max 8/day' pill after edit")
	}

	rec = postForm(editFinance, url.Values{
		"name":        {"Finance"},
		"keywords":    {"markets, inflation"},
		"weight":      {"1.2"},
		"max_stories": {""},
	})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST %s max_stories=blank: got %d", editFinance, rec.Code)
	}
	flat, err = st.ListInterestsFlat(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range flat {
		if it.ID == byName["Finance"].ID && it.MaxStories != 0 {
			t.Errorf("expected Finance MaxStories cleared to 0, got %d", it.MaxStories)
		}
	}
	getRec = httptest.NewRecorder()
	h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/interests", nil))
	if strings.Contains(getRec.Body.String(), "/day<") {
		t.Errorf("expected no Max N/day pill after clearing Finance cap")
	}
}

func TestWebResponsiveLayoutClassesAndCSSRules(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srcID, err := st.AddSource(ctx, store.Source{Name: "Open Wire", URL: "https://openwire.example/rss.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	artID, err := st.UpsertArticle(ctx, store.Article{
		SourceID: srcID, CanonicalURL: "https://openwire.example/a1", OriginalURL: "https://openwire.example/a1",
		Title: "Responsive Desktop Launch", PublishedAt: now, PaywallStatus: "free", ContentHash: "h:resp1", RelevanceScore: 4.5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEdition(ctx, store.Edition{
		Date: "2026-12-08", GeneratedAt: now, StoryCount: 1, ArticleCount: 1, IntroNote: "1 story · 1 source",
		Stories: []store.Story{{
			PrimaryTopic:    "Technology",
			Title:           "Responsive Desktop Launch",
			BriefSummary:    "Progressive desktop layout lands.",
			DetailedSummary: "Paragraph one of the detailed summary.\n\nParagraph two of the detailed summary.",
			Score:           5.0,
			Provider:        "extractive",
			Articles:        []store.Article{{ID: artID, CanonicalURL: "https://openwire.example/a1"}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	ed, err := st.GetEdition(ctx, "2026-12-08")
	if err != nil || ed == nil || len(ed.Stories) != 1 {
		t.Fatalf("GetEdition failed: %+v err=%v", ed, err)
	}
	storyID := ed.Stories[0].ID

	srv, err := NewServer("OpenLede", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// 1. Verify container layout classes across edition, management, and reading views.
	cases := []struct {
		path      string
		wantClass string
	}{
		{"/", `<div class="wrap wrap-edition">`},
		{"/editions/2026-12-08", `<div class="wrap wrap-edition">`},
		{"/sources", `<div class="wrap wrap-wide">`},
		{"/interests", `<div class="wrap wrap-wide">`},
		{"/search", `<div class="wrap wrap-wide">`},
		{"/usage", `<div class="wrap wrap-wide">`},
		{"/onboarding", `<div class="wrap wrap-wide">`},
		{"/onboarding/sources", `<div class="wrap wrap-wide">`},
		{fmt.Sprintf("/stories/%d", storyID), `<div class="wrap wrap-reading">`},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d", tc.path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), tc.wantClass) {
			t.Errorf("GET %s missing layout container %s", tc.path, tc.wantClass)
		}
	}

	// 2. Verify style.css defines progressive responsive breakpoints, split master-detail grid,
	//    and reading measure constraints using semantic tokens.
	cssRec := httptest.NewRecorder()
	h.ServeHTTP(cssRec, httptest.NewRequest(http.MethodGet, "/static/style.css", nil))
	if cssRec.Code != http.StatusOK {
		t.Fatalf("GET /static/style.css returned %d", cssRec.Code)
	}
	css := cssRec.Body.String()
	for _, want := range []string{
		"@media (min-width: 1024px)",
		".wrap.wrap-wide",
		"max-width: 1120px;",
		"@media (min-width: 1080px)",
		".wrap.wrap-edition",
		"max-width: 1340px;",
		"grid-template-columns: 420px minmax(0, 1fr);",
		"gap: 24px;",
		".queue-filter-card",
		".reading-pane",
		".reading-pane-body",
		"max-width: 680px;",
		".detail-body {\n  max-width: 68ch;",
		".reader-body {\n  max-width: 66ch;",
		"@media (min-width: 1360px)",
		"max-width: 1240px;",
		"@media (max-width: 640px)",
		"background: var(--accent-soft);",
		"border-left: 3px solid var(--accent);",
		"background: var(--surface-subtle);",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("style.css missing expected responsive rule %q", want)
		}
	}
}

func TestWebDesktopEditionSplitMasterDetailAndPaneEndpoint(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srcFree, err := st.AddSource(ctx, store.Source{Name: "Open Desk", URL: "https://opendesk.example/rss.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	srcPaid, err := st.AddSource(ctx, store.Source{Name: "Paid Wire", URL: "https://paidwire.example/rss.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}

	day := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	insertArt := func(srcID int64, u, title, status string) store.Article {
		t.Helper()
		id, err := st.UpsertArticle(ctx, store.Article{
			SourceID: srcID, CanonicalURL: u, OriginalURL: u, Title: title,
			PublishedAt: day, PaywallStatus: status, ContentHash: "h:" + u, RelevanceScore: 4.0,
		})
		if err != nil {
			t.Fatal(err)
		}
		return store.Article{ID: id, CanonicalURL: u}
	}

	art1 := insertArt(srcFree, "https://opendesk.example/story-1", "Grid Storage Reaches Scale", "free")
	art2Free := insertArt(srcFree, "https://opendesk.example/story-2", "Open Kernel Release Notes", "free")
	art2Paid := insertArt(srcPaid, "https://paidwire.example/story-2-paid", "Subscriber Kernel Column", "paywalled")

	if err := st.SaveEdition(ctx, store.Edition{
		Date: "2026-12-08", GeneratedAt: day, StoryCount: 2, ArticleCount: 3, IntroNote: "2 stories · 3 sources",
		Stories: []store.Story{
			{
				PrimaryTopic:    "Energy",
				Title:           "Grid Storage Reaches Scale",
				BriefSummary:    "Utility battery deployments hit record highs.",
				DetailedSummary: "First paragraph on utility batteries.\n\nSecond paragraph on grid stability.",
				Score:           6.0,
				Provider:        "extractive",
				Articles:        []store.Article{art1},
			},
			{
				PrimaryTopic:    "Technology > Linux",
				Title:           "Open Kernel Release Notes",
				BriefSummary:    "New kernel brings scheduler and filesystem improvements.",
				DetailedSummary: "Detailed kernel paragraph with <script>alert(1)</script> literal text.\n\nSecond kernel paragraph.",
				Score:           4.5,
				Provider:        "extractive",
				Articles:        []store.Article{art2Free, art2Paid},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	ed, err := st.GetEdition(ctx, "2026-12-08")
	if err != nil || ed == nil || len(ed.Stories) != 2 {
		t.Fatalf("GetEdition failed: %+v err=%v", ed, err)
	}
	story1ID := ed.Stories[0].ID
	story2ID := ed.Stories[1].ID

	// Mark story 2 as read so we verify both unread and read queue card states.
	if _, err := st.SetStoryRead(ctx, story2ID, true); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer("OpenLede", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// 1. Default GET / renders split workspace, external progressive JS under strict CSP,
	//    Story 1 of 2 active in the live reading pane, canonical /stories/{id} links, and read indicator on story 2.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / returned %d", rec.Code)
	}
	body := rec.Body.String()
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || strings.Contains(csp, "script-src") {
		t.Errorf("expected strict default-src 'self' CSP without relaxed script-src, got %q", csp)
	}
	for _, want := range []string{
		`<script src="/static/edition.js" defer></script>`,
		`data-edition-workspace`,
		`class="queue-filter-card"`,
		`data-topic-select`,
		`data-reading-pane`,
		`Story 1 of 2`,
		`First paragraph on utility batteries.`,
		`Second paragraph on grid stability.`,
		fmt.Sprintf(`href="/stories/%d"`, story1ID),
		fmt.Sprintf(`href="/stories/%d"`, story2ID),
		fmt.Sprintf(`href="/stories/%d/reader/%d"`, story1ID, art1.ID),
		`Non-Paywalled Sources (1)`,
		`story-card is-read`,
		`&#10003; Read`,
		`data-shortcuts-hint`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET / missing %q", want)
		}
	}
	if strings.Contains(body, "<script>") || strings.Contains(body, "onclick=") {
		t.Error("GET / must not contain inline scripts or inline event handlers")
	}

	// Verify /static/edition.js is served cleanly.
	jsRec := httptest.NewRecorder()
	h.ServeHTTP(jsRec, httptest.NewRequest(http.MethodGet, "/static/edition.js", nil))
	if jsRec.Code != http.StatusOK || !strings.Contains(jsRec.Body.String(), "data-edition-workspace") {
		t.Fatalf("GET /static/edition.js failed: code=%d", jsRec.Code)
	}

	// 2. Selecting story 2 via ?story={id} renders Story 2 of 2 in the reading pane,
	//    escapes HTML safely, preserves story param in pane return_to, and omits Reader View for paywalled article.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/?story=%d", story2ID), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /?story=%d returned %d", story2ID, rec.Code)
	}
	body = rec.Body.String()
	for _, want := range []string{
		`Story 2 of 2`,
		`&lt;script&gt;alert(1)&lt;/script&gt;`,
		`Second kernel paragraph.`,
		fmt.Sprintf(`value="/?story=%d"`, story2ID),
		fmt.Sprintf(`href="/stories/%d/reader/%d"`, story2ID, art2Free.ID),
		`Non-Paywalled Sources (2)`,
		`Paywalled</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /?story=%d missing %q", story2ID, want)
		}
	}
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Error("unescaped script tag appeared in reading pane")
	}
	if strings.Contains(body, fmt.Sprintf(`/stories/%d/reader/%d`, story2ID, art2Paid.ID)) {
		t.Error("paywalled source must not emit Reader View link in reading pane")
	}

	// 3. Partial fragment endpoint (?story={id}&pane=1) returns only the reading pane HTML with Cache-Control: no-store.
	paneRec := httptest.NewRecorder()
	h.ServeHTTP(paneRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/?story=%d&pane=1", story2ID), nil))
	if paneRec.Code != http.StatusOK {
		t.Fatalf("GET /?story=%d&pane=1 returned %d", story2ID, paneRec.Code)
	}
	if got := paneRec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("pane endpoint Cache-Control = %q, want no-store", got)
	}
	paneBody := paneRec.Body.String()
	if strings.Contains(paneBody, "<!doctype html>") || strings.Contains(paneBody, `<header class="masthead">`) {
		t.Error("pane fragment must not include full document chrome")
	}
	if !strings.Contains(paneBody, `Story 2 of 2`) || !strings.Contains(paneBody, `Second kernel paragraph.`) {
		t.Errorf("pane fragment missing expected story 2 content: %s", paneBody)
	}

	// 4. Requesting a filtered-out story ID under ?filter=unread must NOT leak the read story into the reading pane.
	unreadRec := httptest.NewRecorder()
	h.ServeHTTP(unreadRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/?filter=unread&story=%d", story2ID), nil))
	if unreadRec.Code != http.StatusOK {
		t.Fatalf("GET /?filter=unread&story=%d returned %d", story2ID, unreadRec.Code)
	}
	unreadBody := unreadRec.Body.String()
	if strings.Contains(unreadBody, "Open Kernel Release Notes") || strings.Contains(unreadBody, "Second kernel paragraph.") {
		t.Error("filtered-out read story must not render in reading pane under ?filter=unread")
	}
	if !strings.Contains(unreadBody, "Story 1 of 1") || !strings.Contains(unreadBody, "Grid Storage Reaches Scale") {
		t.Error("expected ?filter=unread with filtered-out story param to fall back to first visible unread story")
	}
}

func TestWebStoryToggleJSONAndScrollPreservationAnchors(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srcID, err := st.AddSource(ctx, store.Source{Name: "Open Wire", URL: "https://openwire.example/rss.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	insertArt := func(u, title string) store.Article {
		t.Helper()
		id, err := st.UpsertArticle(ctx, store.Article{
			SourceID: srcID, CanonicalURL: u, OriginalURL: u, Title: title,
			PublishedAt: day, PaywallStatus: "free", ContentHash: "h:" + u, RelevanceScore: 4.0,
		})
		if err != nil {
			t.Fatal(err)
		}
		return store.Article{ID: id, CanonicalURL: u}
	}

	art1 := insertArt("https://openwire.example/rugby", "Rugby Test Lineup")
	art2 := insertArt("https://openwire.example/football", "Football Cup Schedule")
	art3 := insertArt("https://openwire.example/go", "Go Release Highlights")

	if err := st.SaveEdition(ctx, store.Edition{
		Date: "2026-12-08", GeneratedAt: day, StoryCount: 3, ArticleCount: 3, IntroNote: "3 stories · 1 source",
		Stories: []store.Story{
			{
				PrimaryTopic:    "Sports > Rugby",
				Title:           "Rugby Test Lineup",
				BriefSummary:    "Lineup confirmed ahead of Saturday test.",
				DetailedSummary: "Detailed rugby preview.",
				Score:           6.0,
				Provider:        "extractive",
				Articles:        []store.Article{art1},
			},
			{
				PrimaryTopic:    "Sports > Football",
				Title:           "Football Cup Schedule",
				BriefSummary:    "Fixtures announced for knockout round.",
				DetailedSummary: "Detailed football fixtures.",
				Score:           5.0,
				Provider:        "extractive",
				Articles:        []store.Article{art2},
			},
			{
				PrimaryTopic:    "Technology > Go",
				Title:           "Go Release Highlights",
				BriefSummary:    "Compiler and standard library improvements.",
				DetailedSummary: "Detailed Go release overview.",
				Score:           4.0,
				Provider:        "extractive",
				Articles:        []store.Article{art3},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	ed, err := st.GetEdition(ctx, "2026-12-08")
	if err != nil || ed == nil || len(ed.Stories) != 3 {
		t.Fatalf("GetEdition failed: %+v err=%v", ed, err)
	}
	story1ID := ed.Stories[0].ID
	story2ID := ed.Stories[1].ID
	story3ID := ed.Stories[2].ID

	if _, err := st.SetStorySaved(ctx, story3ID, true); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer("OpenLede", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// 1. All view emits stable story IDs, progressive-enhancement hooks, and self-anchors for no-JS fallback.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / returned %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		fmt.Sprintf(`id="story-%d"`, story1ID),
		fmt.Sprintf(`id="story-%d"`, story2ID),
		fmt.Sprintf(`id="story-%d"`, story3ID),
		`data-edition-filter=""`,
		`data-edition-date="2026-12-08"`,
		`data-clear-filter-url="/"`,
		`data-filter-count="all"`,
		`data-filter-count="unread"`,
		`data-filter-count="saved"`,
		`data-story-action-form data-story-action="read"`,
		`data-story-action-form data-story-action="save"`,
		`data-pane-counter`,
		`data-pane-read-at`,
		fmt.Sprintf(`value="/#story-%d"`, story1ID),
		fmt.Sprintf(`value="/#story-%d"`, story2ID),
		fmt.Sprintf(`value="/#story-%d"`, story3ID),
		fmt.Sprintf(`value="/?story=%d#story-%d"`, story1ID, story1ID),
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET / missing %q", want)
		}
	}
	if strings.Contains(body, "<script>") || strings.Contains(body, "onclick=") {
		t.Error("GET / must not contain inline scripts or event handlers")
	}

	// Verify edition.js includes in-place JSON toggle logic.
	jsRec := httptest.NewRecorder()
	h.ServeHTTP(jsRec, httptest.NewRequest(http.MethodGet, "/static/edition.js", nil))
	if jsRec.Code != http.StatusOK {
		t.Fatalf("GET /static/edition.js returned %d", jsRec.Code)
	}
	jsBody := jsRec.Body.String()
	for _, want := range []string{"data-story-action-form", "application/json", "is-removing", "data-filter-count"} {
		if !strings.Contains(jsBody, want) {
			t.Errorf("edition.js missing %q", want)
		}
	}

	// 2. Filtered unread view routes Mark read return_to to neighboring story anchor (and keeps self-anchor on Save).
	unreadRec := httptest.NewRecorder()
	h.ServeHTTP(unreadRec, httptest.NewRequest(http.MethodGet, "/?filter=unread", nil))
	if unreadRec.Code != http.StatusOK {
		t.Fatalf("GET /?filter=unread returned %d", unreadRec.Code)
	}
	unreadBody := html.UnescapeString(unreadRec.Body.String())
	for _, want := range []string{
		`data-edition-filter="unread"`,
		// Story 1 read -> neighbor Story 2; Story 1 save -> stays on Story 1.
		fmt.Sprintf(`action="/stories/%d/read"`, story1ID),
		fmt.Sprintf(`value="/?filter=unread#story-%d"`, story2ID),
		fmt.Sprintf(`value="/?filter=unread#story-%d"`, story1ID),
		// Reading pane (Story 1 active) read -> selects & anchors Story 2.
		fmt.Sprintf(`value="/?filter=unread&story=%d#story-%d"`, story2ID, story2ID),
	} {
		if !strings.Contains(unreadBody, want) {
			t.Errorf("GET /?filter=unread missing %q", want)
		}
	}

	// 3. Filtered saved view with a single saved story omits story fragment on Unsave (empty state), keeps self-anchor on Read.
	savedRec := httptest.NewRecorder()
	h.ServeHTTP(savedRec, httptest.NewRequest(http.MethodGet, "/?filter=saved", nil))
	if savedRec.Code != http.StatusOK {
		t.Fatalf("GET /?filter=saved returned %d", savedRec.Code)
	}
	savedBody := html.UnescapeString(savedRec.Body.String())
	for _, want := range []string{
		`data-edition-filter="saved"`,
		fmt.Sprintf(`value="/?filter=saved#story-%d"`, story3ID),
		`value="/?filter=saved"`,
	} {
		if !strings.Contains(savedBody, want) {
			t.Errorf("GET /?filter=saved missing %q", want)
		}
	}

	// 3b. When ?story=<id> is explicitly selected in a filtered view, the selected card's Read form
	//     must replace stale story=<removedID> with neighbor story=<story2ID>.
	unreadSelectedRec := httptest.NewRecorder()
	h.ServeHTTP(unreadSelectedRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/?filter=unread&story=%d", story1ID), nil))
	if unreadSelectedRec.Code != http.StatusOK {
		t.Fatalf("GET /?filter=unread&story=%d returned %d", story1ID, unreadSelectedRec.Code)
	}
	unreadSelectedBody := html.UnescapeString(unreadSelectedRec.Body.String())
	story1CardReadFormPrefix := fmt.Sprintf(`<form class="inline-form" method="post" action="/stories/%d/read" data-story-action-form data-story-action="read" data-story-id="%d">`, story1ID, story1ID)
	story1FormIdx := strings.Index(unreadSelectedBody, story1CardReadFormPrefix)
	if story1FormIdx < 0 {
		t.Fatalf("GET /?filter=unread&story=%d missing Story 1 card read form", story1ID)
	}
	story1FormSnippet := unreadSelectedBody[story1FormIdx : story1FormIdx+len(story1CardReadFormPrefix)+200]
	wantUpdatedCardReturnTo := fmt.Sprintf(`value="/?filter=unread&story=%d#story-%d"`, story2ID, story2ID)
	if !strings.Contains(story1FormSnippet, wantUpdatedCardReturnTo) {
		t.Errorf("Story 1 card Read form missing updated neighbor return_to %q; got snippet:\n%s", wantUpdatedCardReturnTo, story1FormSnippet)
	}

	savedSelectedRec := httptest.NewRecorder()
	h.ServeHTTP(savedSelectedRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/?filter=saved&story=%d", story3ID), nil))
	if savedSelectedRec.Code != http.StatusOK {
		t.Fatalf("GET /?filter=saved&story=%d returned %d", story3ID, savedSelectedRec.Code)
	}
	savedSelectedBody := html.UnescapeString(savedSelectedRec.Body.String())
	story3CardSaveFormPrefix := fmt.Sprintf(`<form class="inline-form" method="post" action="/stories/%d/save" data-story-action-form data-story-action="save" data-story-id="%d">`, story3ID, story3ID)
	story3FormIdx := strings.Index(savedSelectedBody, story3CardSaveFormPrefix)
	if story3FormIdx < 0 {
		t.Fatalf("GET /?filter=saved&story=%d missing Story 3 card save form", story3ID)
	}
	story3FormSnippet := savedSelectedBody[story3FormIdx : story3FormIdx+len(story3CardSaveFormPrefix)+200]
	if !strings.Contains(story3FormSnippet, `value="/?filter=saved"`) {
		t.Errorf("expected single saved story card Unsave return_to to drop stale story param; got snippet:\n%s", story3FormSnippet)
	}

	// 4. Non-JS POST preserves safe #story-{id} fragment, strips unsafe fragments, and blocks open redirects.
	postForm := func(path string, values url.Values, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(values.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		r := httptest.NewRecorder()
		h.ServeHTTP(r, req)
		return r
	}

	redirRec := postForm(
		fmt.Sprintf("/stories/%d/read", story1ID),
		url.Values{"read": {"1"}, "return_to": {fmt.Sprintf("/?topic=Sports#story-%d", story1ID)}},
		nil,
	)
	wantAnchorLoc := fmt.Sprintf("/?topic=Sports#story-%d", story1ID)
	if redirRec.Code != http.StatusSeeOther || redirRec.Header().Get("Location") != wantAnchorLoc {
		t.Fatalf("POST read with fragment: got %d -> %q, want 303 -> %q", redirRec.Code, redirRec.Header().Get("Location"), wantAnchorLoc)
	}

	unsafeFragRec := postForm(
		fmt.Sprintf("/stories/%d/read", story1ID),
		url.Values{"read": {"0"}, "return_to": {"/?topic=Sports#bad<script>"}},
		nil,
	)
	if unsafeFragRec.Code != http.StatusSeeOther || unsafeFragRec.Header().Get("Location") != "/?topic=Sports" {
		t.Fatalf("POST read with unsafe fragment: got %d -> %q, want 303 -> /?topic=Sports", unsafeFragRec.Code, unsafeFragRec.Header().Get("Location"))
	}

	openRedirRec := postForm(
		fmt.Sprintf("/stories/%d/save", story1ID),
		url.Values{"saved": {"0"}, "return_to": {"https://evil.example/#story-1"}},
		nil,
	)
	wantFallback := fmt.Sprintf("/stories/%d", story1ID)
	if openRedirRec.Code != http.StatusSeeOther || openRedirRec.Header().Get("Location") != wantFallback {
		t.Fatalf("POST save with external URL + fragment: got %d -> %q, want 303 -> %q", openRedirRec.Code, openRedirRec.Header().Get("Location"), wantFallback)
	}

	// 5. Progressive-enhancement JSON mode returns updated story state and authoritative topic-scoped counts.
	jsonReadRec := postForm(
		fmt.Sprintf("/stories/%d/read", story1ID),
		url.Values{"read": {"1"}, "return_to": {fmt.Sprintf("/#story-%d", story1ID)}},
		map[string]string{"Accept": "application/json"},
	)
	if jsonReadRec.Code != http.StatusOK {
		t.Fatalf("JSON POST read returned %d (%s)", jsonReadRec.Code, jsonReadRec.Body.String())
	}
	if ct := jsonReadRec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("JSON POST read Content-Type = %q, want application/json", ct)
	}
	if cc := jsonReadRec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("JSON POST read Cache-Control = %q, want no-store", cc)
	}
	var toggleResp storyToggleResponse
	if err := json.Unmarshal(jsonReadRec.Body.Bytes(), &toggleResp); err != nil {
		t.Fatalf("decode JSON read response: %v", err)
	}
	if toggleResp.ID != story1ID || !toggleResp.Read || toggleResp.ReadAt == "" || toggleResp.Saved {
		t.Errorf("unexpected JSON read payload: %+v", toggleResp)
	}
	if toggleResp.Counts == nil || toggleResp.Counts.All != 3 || toggleResp.Counts.Unread != 2 || toggleResp.Counts.Saved != 1 {
		t.Errorf("unexpected edition counts after mark read: %+v", toggleResp.Counts)
	}

	// X-Requested-With: XMLHttpRequest also returns JSON and scopes counts to topic=Sports in return_to.
	jsonUnreadRec := postForm(
		fmt.Sprintf("/stories/%d/read", story1ID),
		url.Values{"read": {"0"}, "return_to": {fmt.Sprintf("/?topic=Sports#story-%d", story1ID)}},
		map[string]string{"X-Requested-With": "XMLHttpRequest"},
	)
	if jsonUnreadRec.Code != http.StatusOK {
		t.Fatalf("XHR POST unread returned %d", jsonUnreadRec.Code)
	}
	toggleResp = storyToggleResponse{}
	if err := json.Unmarshal(jsonUnreadRec.Body.Bytes(), &toggleResp); err != nil {
		t.Fatalf("decode XHR unread response: %v", err)
	}
	if toggleResp.ID != story1ID || toggleResp.Read || toggleResp.ReadAt != "" {
		t.Errorf("unexpected XHR unread payload: %+v", toggleResp)
	}
	if toggleResp.Counts == nil || toggleResp.Counts.All != 2 || toggleResp.Counts.Unread != 2 || toggleResp.Counts.Saved != 0 {
		t.Errorf("expected Sports-scoped counts {2,2,0}, got %+v", toggleResp.Counts)
	}

	// JSON Save / Unsave toggle updates saved state and counts accurately.
	jsonSaveRec := postForm(
		fmt.Sprintf("/stories/%d/save", story2ID),
		url.Values{"saved": {"1"}, "return_to": {fmt.Sprintf("/?topic=Sports#story-%d", story2ID)}},
		map[string]string{"Accept": "application/json"},
	)
	if jsonSaveRec.Code != http.StatusOK {
		t.Fatalf("JSON POST save returned %d", jsonSaveRec.Code)
	}
	toggleResp = storyToggleResponse{}
	if err := json.Unmarshal(jsonSaveRec.Body.Bytes(), &toggleResp); err != nil {
		t.Fatalf("decode JSON save response: %v", err)
	}
	if toggleResp.ID != story2ID || !toggleResp.Saved || toggleResp.Read {
		t.Errorf("unexpected JSON save payload: %+v", toggleResp)
	}
	if toggleResp.Counts == nil || toggleResp.Counts.All != 2 || toggleResp.Counts.Unread != 2 || toggleResp.Counts.Saved != 1 {
		t.Errorf("expected Sports-scoped counts {2,2,1}, got %+v", toggleResp.Counts)
	}

	jsonUnsaveRec := postForm(
		fmt.Sprintf("/stories/%d/save", story2ID),
		url.Values{"saved": {"0"}, "return_to": {fmt.Sprintf("/?filter=saved#story-%d", story3ID)}},
		map[string]string{"Accept": "application/json"},
	)
	if jsonUnsaveRec.Code != http.StatusOK {
		t.Fatalf("JSON POST unsave returned %d", jsonUnsaveRec.Code)
	}
	toggleResp = storyToggleResponse{}
	if err := json.Unmarshal(jsonUnsaveRec.Body.Bytes(), &toggleResp); err != nil {
		t.Fatalf("decode JSON unsave response: %v", err)
	}
	if toggleResp.ID != story2ID || toggleResp.Saved {
		t.Errorf("unexpected JSON unsave payload: %+v", toggleResp)
	}
	if toggleResp.Counts == nil || toggleResp.Counts.All != 3 || toggleResp.Counts.Unread != 3 || toggleResp.Counts.Saved != 1 {
		t.Errorf("expected full edition counts {3,3,1}, got %+v", toggleResp.Counts)
	}

	// Cross-origin JSON toggle must still be blocked by CSRF protection.
	csrfReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/stories/%d/read", story1ID), strings.NewReader("read=1"))
	csrfReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	csrfReq.Header.Set("Accept", "application/json")
	csrfReq.Header.Set("Sec-Fetch-Site", "cross-site")
	csrfReq.Header.Set("Origin", "https://evil.example")
	csrfRec := httptest.NewRecorder()
	h.ServeHTTP(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusForbidden {
		t.Errorf("expected 403 for cross-origin JSON POST read, got %d", csrfRec.Code)
	}
}

func TestWebAIUsageZeroUsageVisibilityAndFallbackWarnings(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	srv, err := NewServer("OpenLede AI Visibility", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.nowFunc = func() time.Time { return now }
	h := srv.Handler()

	// Seed an edition with both extractive and LLM stories to verify per-story provider visibility on /.
	srcID, err := st.AddSource(ctx, store.Source{Name: "Open Wire", URL: "https://wire.example/rss.xml", Kind: "rss", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	art1, err := st.UpsertArticle(ctx, store.Article{
		SourceID: srcID, CanonicalURL: "https://wire.example/1", OriginalURL: "https://wire.example/1",
		Title: "Story One", PublishedAt: now, Excerpt: "Excerpt one", PaywallStatus: "free", ContentHash: "h1", RelevanceScore: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	art2, err := st.UpsertArticle(ctx, store.Article{
		SourceID: srcID, CanonicalURL: "https://wire.example/2", OriginalURL: "https://wire.example/2",
		Title: "Story Two", PublishedAt: now, Excerpt: "Excerpt two", PaywallStatus: "free", ContentHash: "h2", RelevanceScore: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEdition(ctx, store.Edition{
		Date: "2026-12-10", GeneratedAt: now, StoryCount: 2, ArticleCount: 2, IntroNote: "Curated 2 stories.",
		Stories: []store.Story{
			{
				ClusterKey: "ck-1", PrimaryTopic: "Technology", Title: "LLM Story",
				BriefSummary: "LLM brief.", DetailedSummary: "LLM detailed.", Score: 3,
				Provider: "openai:gpt-4o-mini", Articles: []store.Article{{ID: art1}},
			},
			{
				ClusterKey: "ck-2", PrimaryTopic: "Technology", Title: "Extractive Story",
				BriefSummary: "Extractive brief.", DetailedSummary: "Extractive detailed.", Score: 2,
				Provider: "extractive", Articles: []store.Article{{ID: art2}},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Even with zero AI usage and no runtime status yet, /usage is reachable from nav.main-nav
	// and edition cards show per-story provider labels.
	homeRec := httptest.NewRecorder()
	h.ServeHTTP(homeRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if homeRec.Code != http.StatusOK {
		t.Fatalf("GET / returned %d", homeRec.Code)
	}
	homeBody := homeRec.Body.String()
	for _, want := range []string{
		`<a href="/usage" class="">AI Usage</a>`,
		`title="Summarized via openai:gpt-4o-mini">openai:gpt-4o-mini</span>`,
		`title="Summarized via extractive">Extractive</span>`,
	} {
		if !strings.Contains(homeBody, want) {
			t.Errorf("GET / missing %q", want)
		}
	}

	// 2. Aggregator publishes extractive config -> status bar & footer show "AI: Extractive" linking to /usage.
	if err := st.SetAIConfig(ctx, store.AIRunStatus{
		Summarizer:            "extractive",
		SummarizerDetailLevel: "standard",
	}); err != nil {
		t.Fatal(err)
	}
	homeRec = httptest.NewRecorder()
	h.ServeHTTP(homeRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(homeRec.Body.String(), `>AI: Extractive</a>`) {
		t.Errorf("expected 'AI: Extractive' status link when running in extractive mode")
	}
	usageRec := httptest.NewRecorder()
	h.ServeHTTP(usageRec, httptest.NewRequest(http.MethodGet, "/usage", nil))
	for _, want := range []string{"Active AI Status", "Extractive (offline)", "Offline", "No AI Usage Recorded for December 2026"} {
		if !strings.Contains(usageRec.Body.String(), want) {
			t.Errorf("GET /usage (extractive) missing %q", want)
		}
	}

	// 3. Aggregator publishes active LLM providers with 0 monthly calls -> status bar shows "AI: $0.00 (0 calls)".
	if err := st.SetAIConfig(ctx, store.AIRunStatus{
		Summarizer:            "openai:gpt-4o-mini",
		SummarizerDetailLevel: "comprehensive",
		FallbackToLocal:       true,
		Ranker:                "openai:gpt-4o-mini",
		Embedder:              "ollama:nomic-embed-text",
	}); err != nil {
		t.Fatal(err)
	}
	homeRec = httptest.NewRecorder()
	h.ServeHTTP(homeRec, httptest.NewRequest(http.MethodGet, "/", nil))
	homeBody = homeRec.Body.String()
	if !strings.Contains(homeBody, `>AI: $0.00 (0 calls)</a>`) || !strings.Contains(homeBody, "Summarizer: openai:gpt-4o-mini") {
		t.Errorf("expected 'AI: $0.00 (0 calls)' with configured provider tooltip, got:\n%s", homeBody)
	}
	usageRec = httptest.NewRecorder()
	h.ServeHTTP(usageRec, httptest.NewRequest(http.MethodGet, "/usage", nil))
	for _, want := range []string{"<code>openai:gpt-4o-mini</code>", "<code>ollama:nomic-embed-text</code>", "Active"} {
		if !strings.Contains(usageRec.Body.String(), want) {
			t.Errorf("GET /usage (LLM zero calls) missing %q", want)
		}
	}

	// 4. LastRunStats records LLM fallback errors -> calm warning banner appears on /, detailed diagnostics on /usage,
	// and any secret-looking string is sanitized before rendering.
	if err := st.SetLastRunStats(ctx, store.LastRunStats{
		CompletedAt:  now.Add(-5 * time.Minute),
		EditionDate:  "2026-12-10",
		StoriesBuilt: 2,
		SourcesOK:    1,
		AI: &store.AIRunStatus{
			Summarizer:            "openai:gpt-4o-mini",
			SummarizerDetailLevel: "standard",
			FallbackToLocal:       true,
			FallbackCount:         2,
			LastFallbackError:     "HTTP 401: Incorrect API key sk-proj-shouldnotleak123456",
			Fallbacks: []store.AIFallbackDiagnostic{
				{
					Operation: store.AIUsageOpSummarize,
					Provider:  "openai:gpt-4o-mini",
					Count:     2,
					LastError: "HTTP 401: Incorrect API key sk-proj-shouldnotleak123456",
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	homeRec = httptest.NewRecorder()
	h.ServeHTTP(homeRec, httptest.NewRequest(http.MethodGet, "/", nil))
	homeBody = homeRec.Body.String()
	for _, want := range []string{
		`class="ai-fallback-banner" role="alert"`,
		`Configured summarizer fell back to extractive (2 fallbacks in last run).`,
		`status-dot-warning`,
		`status-spend-warning`,
		`>AI: Fallback warning</a>`,
		`[REDACTED]`,
	} {
		if !strings.Contains(homeBody, want) {
			t.Errorf("GET / (fallback warning) missing %q", want)
		}
	}
	if strings.Contains(homeBody, "sk-proj-shouldnotleak123456") {
		t.Errorf("GET / leaked raw secret in fallback warning banner")
	}

	usageRec = httptest.NewRecorder()
	h.ServeHTTP(usageRec, httptest.NewRequest(http.MethodGet, "/usage", nil))
	usageBody := usageRec.Body.String()
	for _, want := range []string{
		`class="ai-fallback-notice" role="alert"`,
		`2 AI fallback errors`,
		`<strong>Summarizer</strong>`,
		`<code>openai:gpt-4o-mini</code>`,
		`2 fallbacks`,
		`[REDACTED]`,
	} {
		if !strings.Contains(usageBody, want) {
			t.Errorf("GET /usage (fallback diagnostics) missing %q", want)
		}
	}
	if strings.Contains(usageBody, `class="ai-fallback-banner"`) {
		t.Errorf("GET /usage should not duplicate global ai-fallback-banner above the detailed notice")
	}
	if strings.Contains(usageBody, "sk-proj-shouldnotleak123456") {
		t.Errorf("GET /usage leaked raw secret in fallback diagnostics")
	}

	// 5. /healthz exposes ai_summarizer and ai_fallback_count without leaking raw error text.
	healthRec := httptest.NewRecorder()
	h.ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	healthBody := healthRec.Body.String()
	if !strings.Contains(healthBody, `"ai_summarizer":"openai:gpt-4o-mini"`) || !strings.Contains(healthBody, `"ai_fallback_count":2`) {
		t.Errorf("unexpected /healthz AI telemetry: %s", healthBody)
	}
	if strings.Contains(healthBody, "Incorrect API key") {
		t.Errorf("/healthz must not expose raw fallback error messages: %s", healthBody)
	}

	// 6. Reconfiguring aggregator (updating SetAIConfig before next run) immediately reflects the new
	// provider config in /usage, and switching back to pure extractive clears stale LLM fallback warnings.
	if err := st.SetAIConfig(ctx, store.AIRunStatus{
		Summarizer:            "gemini:gemini-2.5-flash",
		SummarizerDetailLevel: "standard",
		FallbackToLocal:       true,
	}); err != nil {
		t.Fatal(err)
	}
	reconfRec := httptest.NewRecorder()
	h.ServeHTTP(reconfRec, httptest.NewRequest(http.MethodGet, "/usage", nil))
	if !strings.Contains(reconfRec.Body.String(), "<code>gemini:gemini-2.5-flash</code>") || !strings.Contains(reconfRec.Body.String(), "2 AI fallback errors") {
		t.Errorf("expected live gemini config merged with last-run fallback diagnostics, got:\n%s", reconfRec.Body.String())
	}

	if err := st.SetAIConfig(ctx, store.AIRunStatus{Summarizer: "extractive"}); err != nil {
		t.Fatal(err)
	}
	extRec := httptest.NewRecorder()
	h.ServeHTTP(extRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if strings.Contains(extRec.Body.String(), "ai-fallback-banner") || !strings.Contains(extRec.Body.String(), `>AI: Extractive</a>`) {
		t.Errorf("expected switching aggregator back to extractive to clear stale LLM fallback warning")
	}
}

func TestIssue62ReadStylingAutoMarkReadAndHideReadPreference(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srcID, err := st.AddSource(ctx, store.Source{Name: "Open Wire", URL: "https://openwire.example/rss.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	insertArt := func(u, title string) store.Article {
		t.Helper()
		id, err := st.UpsertArticle(ctx, store.Article{
			SourceID: srcID, CanonicalURL: u, OriginalURL: u, Title: title,
			PublishedAt: day, PaywallStatus: "free", ContentHash: "h:" + u, RelevanceScore: 4.0,
		})
		if err != nil {
			t.Fatal(err)
		}
		return store.Article{ID: id, CanonicalURL: u}
	}

	art1 := insertArt("https://openwire.example/grid", "Sodium-Ion Grid Storage")
	art2 := insertArt("https://openwire.example/postgres", "PostgreSQL 18 Async IO")
	art3 := insertArt("https://openwire.example/linux", "Linux 6.19 Zero-Copy")

	if err := st.SaveEdition(ctx, store.Edition{
		Date: "2026-12-10", GeneratedAt: day, StoryCount: 3, ArticleCount: 3, IntroNote: "3 stories",
		Stories: []store.Story{
			{
				PrimaryTopic:    "Technology > Energy",
				Title:           "Sodium-Ion Grid Storage",
				BriefSummary:    "Brief grid summary.",
				DetailedSummary: "Detailed grid summary.",
				Score:           6.0,
				Provider:        "extractive",
				Articles:        []store.Article{art1},
			},
			{
				PrimaryTopic:    "Technology > Databases",
				Title:           "PostgreSQL 18 Async IO",
				BriefSummary:    "Brief postgres summary.",
				DetailedSummary: "Detailed postgres summary.",
				Score:           5.0,
				Provider:        "extractive",
				Articles:        []store.Article{art2},
			},
			{
				PrimaryTopic:    "Technology > Linux",
				Title:           "Linux 6.19 Zero-Copy",
				BriefSummary:    "Brief linux summary.",
				DetailedSummary: "Detailed linux summary.",
				Score:           4.0,
				Provider:        "extractive",
				Articles:        []store.Article{art3},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	ed, err := st.GetEdition(ctx, "2026-12-10")
	if err != nil || ed == nil || len(ed.Stories) != 3 {
		t.Fatalf("GetEdition failed: %+v err=%v", ed, err)
	}
	story1ID := ed.Stories[0].ID
	story2ID := ed.Stories[1].ID
	story3ID := ed.Stories[2].ID
	if _, err := st.SetStorySaved(ctx, story1ID, true); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer("OpenLede #62", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// 1. Visiting Daily Edition or desktop summary preview (?pane=1) must NOT auto-mark stories read.
	homeRec := httptest.NewRecorder()
	h.ServeHTTP(homeRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if homeRec.Code != http.StatusOK {
		t.Fatalf("GET / returned %d", homeRec.Code)
	}
	paneRec := httptest.NewRecorder()
	h.ServeHTTP(paneRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/?story=%d&pane=1", story1ID), nil))
	if paneRec.Code != http.StatusOK {
		t.Fatalf("GET /?story=%d&pane=1 returned %d", story1ID, paneRec.Code)
	}
	st1Check, _ := st.GetStory(ctx, story1ID)
	if st1Check == nil || st1Check.ReadAt != nil {
		t.Fatalf("visiting / or summary ?pane=1 must not auto-mark story read; got ReadAt=%v", st1Check.ReadAt)
	}

	// 2. Opening Story Detail (GET /stories/{id}) auto-marks read and offers Mark unread with auto_read=0 return_to.
	storyRec := httptest.NewRecorder()
	h.ServeHTTP(storyRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d", story1ID), nil))
	if storyRec.Code != http.StatusOK {
		t.Fatalf("GET /stories/%d returned %d", story1ID, storyRec.Code)
	}
	storyBody := html.UnescapeString(storyRec.Body.String())
	for _, want := range []string{
		`class="pill read-badge">Read</span>`,
		`>Mark unread</button>`,
		fmt.Sprintf(`name="return_to" value="/stories/%d?auto_read=0"`, story1ID),
	} {
		if !strings.Contains(storyBody, want) {
			t.Errorf("GET /stories/%d missing %q", story1ID, want)
		}
	}
	st1AfterOpen, _ := st.GetStory(ctx, story1ID)
	if st1AfterOpen == nil || st1AfterOpen.ReadAt == nil {
		t.Fatal("expected GET /stories/{id} to persist ReadAt in SQLite")
	}

	// 3. Clicking Mark unread redirects with auto_read=0 and following it does NOT immediately re-mark read.
	postForm := func(path string, form url.Values, origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin == "" {
			req.Header.Set("Sec-Fetch-Site", "same-origin")
		} else {
			req.Header.Set("Sec-Fetch-Site", "cross-site")
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	undoRec := postForm(fmt.Sprintf("/stories/%d/read", story1ID), url.Values{
		"read":      {"0"},
		"return_to": {fmt.Sprintf("/stories/%d", story1ID)},
	}, "")
	wantUndoLoc := fmt.Sprintf("/stories/%d?auto_read=0", story1ID)
	if undoRec.Code != http.StatusSeeOther || undoRec.Header().Get("Location") != wantUndoLoc {
		t.Fatalf("Mark unread redirect = (%d, %q), want (303, %q)", undoRec.Code, undoRec.Header().Get("Location"), wantUndoLoc)
	}
	afterUndoRec := httptest.NewRecorder()
	h.ServeHTTP(afterUndoRec, httptest.NewRequest(http.MethodGet, wantUndoLoc, nil))
	if afterUndoRec.Code != http.StatusOK {
		t.Fatalf("GET %s returned %d", wantUndoLoc, afterUndoRec.Code)
	}
	afterUndoBody := afterUndoRec.Body.String()
	if strings.Contains(afterUndoBody, "read-badge") || !strings.Contains(afterUndoBody, ">Mark read</button>") {
		t.Errorf("GET %s should remain unread after Mark unread undo", wantUndoLoc)
	}
	st1AfterUndo, _ := st.GetStory(ctx, story1ID)
	if st1AfterUndo == nil || st1AfterUndo.ReadAt != nil {
		t.Fatalf("expected story %d to remain unread after following ?auto_read=0, got ReadAt=%v", story1ID, st1AfterUndo.ReadAt)
	}

	// Mark story 1 read again so we have 1 read (saved) + 2 unread stories for Hide read tests.
	if _, err := st.SetStoryRead(ctx, story1ID, true); err != nil {
		t.Fatal(err)
	}

	// 4. POST /preferences/hide-read CSRF protection, validation, and open-redirect defense.
	csrfRec := postForm("/preferences/hide-read", url.Values{"hide_read": {"1"}}, "https://evil.example")
	if csrfRec.Code != http.StatusForbidden {
		t.Errorf("cross-origin POST /preferences/hide-read = %d, want 403", csrfRec.Code)
	}
	badRec := postForm("/preferences/hide-read", url.Values{"hide_read": {"maybe"}}, "")
	if badRec.Code != http.StatusBadRequest {
		t.Errorf("invalid POST /preferences/hide-read = %d, want 400", badRec.Code)
	}
	openRedirRec := postForm("/preferences/hide-read", url.Values{"hide_read": {"1"}, "return_to": {"https://evil.example/phish"}}, "")
	if openRedirRec.Code != http.StatusSeeOther || openRedirRec.Header().Get("Location") != "/" {
		t.Fatalf("open redirect POST /preferences/hide-read = (%d, %q), want (303, \"/\")", openRedirRec.Code, openRedirRec.Header().Get("Location"))
	}

	// 5. With Hide read persisted ON, GET / and GET /editions/{date} hide read stories while keeping All override and Saved working.
	hiddenHome := httptest.NewRecorder()
	h.ServeHTTP(hiddenHome, httptest.NewRequest(http.MethodGet, "/", nil))
	if hiddenHome.Code != http.StatusOK {
		t.Fatalf("GET / with hide_read=1 returned %d", hiddenHome.Code)
	}
	hiddenBody := html.UnescapeString(hiddenHome.Body.String())
	if strings.Contains(hiddenBody, "Sodium-Ion Grid Storage") {
		t.Error("expected GET / with hide_read=1 to hide read story 1")
	}
	for _, want := range []string{
		"PostgreSQL 18 Async IO",
		"Linux 6.19 Zero-Copy",
		`data-edition-filter="unread"`,
		`data-hide-read="1"`,
		`href="/?filter=all"`,
		`class="hide-read-toggle is-on"`,
		`aria-pressed="true"`,
		fmt.Sprintf(`value="/#story-%d"`, story3ID),
	} {
		if !strings.Contains(hiddenBody, want) {
			t.Errorf("GET / with hide_read=1 missing %q", want)
		}
	}

	// Switching to All (?filter=all) reveals read stories on demand while keeping Hide read preference ON.
	allOverride := httptest.NewRecorder()
	h.ServeHTTP(allOverride, httptest.NewRequest(http.MethodGet, "/?filter=all", nil))
	if allOverride.Code != http.StatusOK {
		t.Fatalf("GET /?filter=all returned %d", allOverride.Code)
	}
	allBody := allOverride.Body.String()
	for _, want := range []string{
		"Sodium-Ion Grid Storage",
		"PostgreSQL 18 Async IO",
		"Linux 6.19 Zero-Copy",
		`class="story-card is-read`,
		`data-edition-filter=""`,
		`data-hide-read="1"`,
	} {
		if !strings.Contains(allBody, want) {
			t.Errorf("GET /?filter=all missing %q", want)
		}
	}

	// Toggling back from inline Reader View to Summary (?story=<readID>&pane=1) while Hide read or
	// ?filter=unread is active must still return the requested read story's pane (not the next story).
	for _, panePath := range []string{
		fmt.Sprintf("/?story=%d&pane=1", story1ID),
		fmt.Sprintf("/?filter=unread&story=%d&pane=1", story1ID),
	} {
		readPaneRec := httptest.NewRecorder()
		h.ServeHTTP(readPaneRec, httptest.NewRequest(http.MethodGet, panePath, nil))
		if readPaneRec.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d", panePath, readPaneRec.Code)
		}
		readPaneBody := readPaneRec.Body.String()
		for _, want := range []string{
			fmt.Sprintf(`data-reading-pane-story="%d"`, story1ID),
			"Sodium-Ion Grid Storage",
			`class="pill read-badge">Read</span>`,
			`>Mark unread</button>`,
		} {
			if !strings.Contains(readPaneBody, want) {
				t.Errorf("GET %s missing %q", panePath, want)
			}
		}
	}

	// Saved filter still shows read saved stories when Hide read is ON.
	savedRec := httptest.NewRecorder()
	h.ServeHTTP(savedRec, httptest.NewRequest(http.MethodGet, "/?filter=saved", nil))
	if savedRec.Code != http.StatusOK || !strings.Contains(savedRec.Body.String(), "Sodium-Ion Grid Storage") {
		t.Errorf("GET /?filter=saved should keep read saved story visible when hide_read=1")
	}

	// When all stories are read and Hide read is ON, empty state offers both Show all stories and Turn off Hide read.
	_, _ = st.SetStoryRead(ctx, story2ID, true)
	_, _ = st.SetStoryRead(ctx, story3ID, true)
	allReadRec := httptest.NewRecorder()
	h.ServeHTTP(allReadRec, httptest.NewRequest(http.MethodGet, "/", nil))
	allReadBody := html.UnescapeString(allReadRec.Body.String())
	for _, want := range []string{
		"All 3 stories",
		`href="/?filter=all">Show all stories</a>`,
		`action="/preferences/hide-read"`,
		"Turn off Hide read",
	} {
		if !strings.Contains(allReadBody, want) {
			t.Errorf("all-read empty state missing %q", want)
		}
	}

	// Turning Hide read OFF restores all stories on GET /.
	offRec := postForm("/preferences/hide-read", url.Values{"hide_read": {"0"}, "return_to": {"/"}}, "")
	if offRec.Code != http.StatusSeeOther || offRec.Header().Get("Location") != "/" {
		t.Fatalf("POST /preferences/hide-read off = (%d, %q), want (303, \"/\")", offRec.Code, offRec.Header().Get("Location"))
	}
	restoredRec := httptest.NewRecorder()
	h.ServeHTTP(restoredRec, httptest.NewRequest(http.MethodGet, "/", nil))
	restoredBody := restoredRec.Body.String()
	for _, want := range []string{
		"Sodium-Ion Grid Storage",
		"PostgreSQL 18 Async IO",
		"Linux 6.19 Zero-Copy",
		`data-hide-read="0"`,
		`aria-pressed="false"`,
	} {
		if !strings.Contains(restoredBody, want) {
			t.Errorf("GET / after turning Hide read off missing %q", want)
		}
	}

	// 6. Verify Option B read-card visual styling CSS rules and edition.js inline sync hooks exist.
	cssRec := httptest.NewRecorder()
	h.ServeHTTP(cssRec, httptest.NewRequest(http.MethodGet, "/static/style.css", nil))
	cssBody := cssRec.Body.String()
	for _, want := range []string{
		".story-card.is-read {",
		"border-style: dashed;",
		"box-shadow: none;",
		".story-card.is-read .story-brief {\n  color: var(--muted);",
		".wrap-edition .story-card.is-read .story-brief {\n  display: none;",
		".hide-read-toggle {",
		".toggle-switch-track {",
	} {
		if !strings.Contains(cssBody, want) {
			t.Errorf("style.css missing %q", want)
		}
	}

	jsRec := httptest.NewRecorder()
	h.ServeHTTP(jsRec, httptest.NewRequest(http.MethodGet, "/static/edition.js", nil))
	jsBody := jsRec.Body.String()
	for _, want := range []string{
		"data-hide-read",
		"data-pane-story-read",
		"pruneAutoReadCards",
		"Turn off Hide read",
	} {
		if !strings.Contains(jsBody, want) {
			t.Errorf("edition.js missing %q", want)
		}
	}
}
