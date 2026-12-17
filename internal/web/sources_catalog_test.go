package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/store"
)

func TestWebSourcesCuratedPickerRenderingFilteringAndCSP(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Pre-add a normalized URL variant of RNZ Sport (http + no www + trailing slash)
	// to verify normalized-URL duplicate detection renders "Added".
	if _, err := st.AddSource(ctx, store.Source{
		Name:    "RNZ Sport Custom",
		URL:     "http://rnz.co.nz/rss/sport.xml/",
		Kind:    "rss",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer("OpenLede Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// 1. GET /sources renders Browse Curated Sources panel with license badges, region/topic tags,
	// strict CSP, external /static/sources.js, and zero inline JS.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sources", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /sources returned %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Browse Curated Sources",
		`action="/sources/catalog"`,
		"The Conversation (Global)",
		"CC-BY-ND-4.0 · Open Copy",
		"NASA News Releases",
		"Public Domain · Open Copy",
		"ProPublica",
		"CC-BY-NC-ND-3.0",
		"NPR News",
		"Free to read",
		"Deutsche Welle (DW)",
		"RNZ Sport",
		`<span class="pill open-copy">Added</span>`,
		`<script src="/static/sources.js" defer></script>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /sources missing %q", want)
		}
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || strings.Contains(csp, "script-src") {
		t.Errorf("expected strict default-src 'self' CSP without relaxed script-src, got %q", csp)
	}
	if strings.Contains(body, "<script>") || strings.Contains(body, "onclick=") {
		t.Error("GET /sources must not contain inline scripts or inline event handlers")
	}

	// Verify /static/sources.js is served cleanly.
	jsRec := httptest.NewRecorder()
	h.ServeHTTP(jsRec, httptest.NewRequest(http.MethodGet, "/static/sources.js", nil))
	if jsRec.Code != http.StatusOK || !strings.Contains(jsRec.Body.String(), "data-source-catalog") {
		t.Fatalf("GET /static/sources.js returned %d (len=%d)", jsRec.Code, jsRec.Body.Len())
	}

	// 2. Zero-JS server-side filtering by license=open shows open-licensed sources and hides non-open ones.
	openRec := httptest.NewRecorder()
	h.ServeHTTP(openRec, httptest.NewRequest(http.MethodGet, "/sources?license=open", nil))
	if openRec.Code != http.StatusOK {
		t.Fatalf("GET /sources?license=open returned %d", openRec.Code)
	}
	openBody := openRec.Body.String()
	if !strings.Contains(openBody, "The Conversation (Global)") || !strings.Contains(openBody, "Our World in Data") {
		t.Error("expected open-licensed sources in ?license=open filter")
	}
	if strings.Contains(openBody, `value="npr-news"`) {
		t.Error("did not expect non-open-licensed NPR News in ?license=open filter")
	}

	// 3. Server-side search + region filter.
	filterRec := httptest.NewRecorder()
	h.ServeHTTP(filterRec, httptest.NewRequest(http.MethodGet, "/sources?region=Europe&q=france", nil))
	if filterRec.Code != http.StatusOK {
		t.Fatalf("GET /sources?region=Europe&q=france returned %d", filterRec.Code)
	}
	filterBody := filterRec.Body.String()
	if !strings.Contains(filterBody, "France 24 (English)") {
		t.Error("expected France 24 (English) in Europe+france filter")
	}
	if strings.Contains(filterBody, `value="dw-world"`) {
		t.Error("did not expect DW in Europe+france filter")
	}
}

func TestWebSourcesCatalogOneClickAddDuplicatePreventionAndCSRF(t *testing.T) {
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

	postForm := func(path string, form url.Values, crossOrigin bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if crossOrigin {
			req.Header.Set("Sec-Fetch-Site", "cross-site")
			req.Header.Set("Origin", "https://evil.example")
		} else {
			req.Header.Set("Sec-Fetch-Site", "same-origin")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Cross-origin POST /sources/catalog is blocked by CSRF protection.
	if rec := postForm("/sources/catalog", url.Values{"source_id": {"npr-news"}}, true); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 CSRF rejection for /sources/catalog, got %d", rec.Code)
	}

	// 2. One-click add of an open-licensed source populates license and allow_full_copy=true.
	rec := postForm("/sources/catalog", url.Values{
		"source_id": {"the-conversation-global"},
		"return_to": {"/sources?license=open"},
	}, false)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /sources/catalog returned %d (%s)", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/sources?") || !strings.Contains(loc, "status=catalog_source_added") || !strings.Contains(loc, "added=1") {
		t.Fatalf("unexpected redirect location %q", loc)
	}

	sources, err := st.ListSources(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 {
		t.Fatalf("expected 1 source, got %d", len(sources))
	}
	if sources[0].Name != "The Conversation (Global)" || sources[0].License != "CC-BY-ND-4.0" || !sources[0].AllowFullCopy || sources[0].Kind != "atom" {
		t.Errorf("unexpected persisted curated source: %+v", sources[0])
	}

	// 3. Re-adding the same curated source is idempotent (skipped=1, no duplicate row).
	dupRec := postForm("/sources/catalog", url.Values{"source_id": {"the-conversation-global"}}, false)
	if dupRec.Code != http.StatusSeeOther {
		t.Fatalf("duplicate POST /sources/catalog returned %d", dupRec.Code)
	}
	if !strings.Contains(dupRec.Header().Get("Location"), "added=0") || !strings.Contains(dupRec.Header().Get("Location"), "skipped=1") {
		t.Errorf("expected added=0&skipped=1 on duplicate add, got %q", dupRec.Header().Get("Location"))
	}

	// 4. Adding a source whose normalized URL is already configured (e.g. http/www variant) is also prevented.
	if _, err := st.AddSource(ctx, store.Source{
		Name:    "NPR Custom",
		URL:     "http://www.feeds.npr.org/1001/rss.xml/",
		Kind:    "rss",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	normDupRec := postForm("/sources/catalog", url.Values{"source_id": {"npr-news"}}, false)
	if normDupRec.Code != http.StatusSeeOther {
		t.Fatalf("normalized-URL duplicate POST /sources/catalog returned %d", normDupRec.Code)
	}
	if !strings.Contains(normDupRec.Header().Get("Location"), "added=0") || !strings.Contains(normDupRec.Header().Get("Location"), "skipped=1") {
		t.Errorf("expected normalized-URL duplicate to be skipped, got %q", normDupRec.Header().Get("Location"))
	}
	sourcesAfter, err := st.ListSources(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(sourcesAfter) != 2 {
		t.Fatalf("expected 2 sources after duplicate checks, got %d", len(sourcesAfter))
	}

	// 5. Unknown source_id returns 400; empty selection returns 400.
	if badRec := postForm("/sources/catalog", url.Values{"source_id": {"nonexistent-feed"}}, false); badRec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for unknown source_id, got %d", badRec.Code)
	}
	if emptyRec := postForm("/sources/catalog", url.Values{}, false); emptyRec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for empty source_id, got %d", emptyRec.Code)
	}
}

func TestWebOnboardingStep2RecommendationsBulkSaveAndCSRF(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Configure interests matching Rugby and Linux & Self-Hosting.
	sportsID, err := st.AddInterest(ctx, nil, "Sports", []string{"world cup"}, nil, 1.0, 0)
	if err != nil {
		t.Fatal(err)
	}
	rugbyID, err := st.AddInterest(ctx, &sportsID, "Rugby", []string{"rugby"}, []string{"rugby league"}, 1.4, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddInterest(ctx, &rugbyID, "NZ All Blacks", []string{"all blacks"}, nil, 2.0, 0); err != nil {
		t.Fatal(err)
	}

	// Pre-add BBC Sport Rugby Union via http variant so Step 2 marks it Already added.
	if _, err := st.AddSource(ctx, store.Source{
		Name:    "BBC Rugby",
		URL:     "http://feeds.bbci.co.uk/sport/rugby-union/rss.xml",
		Kind:    "rss",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer("OpenLede Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// 1. GET /onboarding/sources recommends rugby/sports sources, highlights matches, and enforces strict CSP.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/onboarding/sources?interests_added=3", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /onboarding/sources returned %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Step 1: Choose Interests",
		"Step 2: Pick Paywall-Free Sources",
		"Step 1 saved: 3 interests added.",
		"Recommended for Your Interests",
		"RNZ Sport",
		"Matches:",
		"Sports &gt; Rugby &gt; NZ All Blacks",
		"Already added",
		`<script src="/static/sources.js" defer></script>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /onboarding/sources missing %q", want)
		}
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || strings.Contains(csp, "script-src") {
		t.Errorf("expected strict CSP on /onboarding/sources, got %q", csp)
	}
	if strings.Contains(body, "<script>") || strings.Contains(body, "onclick=") {
		t.Error("GET /onboarding/sources must not contain inline JS")
	}

	// 2. Cross-origin POST /onboarding/sources is blocked with 403.
	crossReq := httptest.NewRequest(http.MethodPost, "/onboarding/sources", strings.NewReader("source_id=rnz-sport"))
	crossReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	crossReq.Header.Set("Sec-Fetch-Site", "cross-site")
	crossReq.Header.Set("Origin", "https://evil.example")
	crossRec := httptest.NewRecorder()
	h.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 CSRF rejection for /onboarding/sources, got %d", crossRec.Code)
	}

	// 3. Bulk POST /onboarding/sources adds new sources, skips normalized-URL duplicate, and redirects to /.
	form := url.Values{
		"interests_added": {"3"},
		"source_id":       {"rnz-sport", "bbc-sport-rugby-union", "eff-deeplinks"},
	}
	saveReq := httptest.NewRequest(http.MethodPost, "/onboarding/sources", strings.NewReader(form.Encode()))
	saveReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	saveReq.Header.Set("Sec-Fetch-Site", "same-origin")
	saveRec := httptest.NewRecorder()
	h.ServeHTTP(saveRec, saveReq)
	if saveRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /onboarding/sources returned %d (%s)", saveRec.Code, saveRec.Body.String())
	}
	loc := saveRec.Header().Get("Location")
	for _, want := range []string{"status=onboarding_complete", "added=3", "sources_added=2", "sources_skipped=1"} {
		if !strings.Contains(loc, want) {
			t.Errorf("expected redirect %q to contain %q", loc, want)
		}
	}

	// Verify persisted sources include EFF Deeplinks with CC-BY-4.0 & AllowFullCopy=true, and no duplicate BBC Rugby.
	allSources, err := st.ListSources(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(allSources) != 3 {
		t.Fatalf("expected 3 total sources (1 pre-existing + 2 new), got %d: %+v", len(allSources), allSources)
	}
	foundEFF := false
	for _, src := range allSources {
		if src.Name == "EFF Deeplinks" {
			foundEFF = true
			if src.License != "CC-BY-4.0" || !src.AllowFullCopy {
				t.Errorf("unexpected EFF Deeplinks license metadata: %+v", src)
			}
		}
	}
	if !foundEFF {
		t.Error("expected EFF Deeplinks to be persisted")
	}

	// 4. Unknown source_id on POST /onboarding/sources returns 400.
	badReq := httptest.NewRequest(http.MethodPost, "/onboarding/sources", strings.NewReader("source_id=unknown-feed"))
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badReq.Header.Set("Sec-Fetch-Site", "same-origin")
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for unknown source_id on /onboarding/sources, got %d", badRec.Code)
	}
}

func TestInterestsPageHighlightsUncoveredTopicsAndRecommendedSources(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Configure Sports > Rugby and Sports > NFL > Cincinnati Bengals, but only a Rugby/NZ feed (RNZ Sport).
	sportsID, err := st.AddInterest(ctx, nil, "Sports", []string{"championship"}, nil, 1.0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddInterest(ctx, &sportsID, "Rugby", []string{"rugby"}, nil, 1.4, 0); err != nil {
		t.Fatal(err)
	}
	nflID, err := st.AddInterest(ctx, &sportsID, "NFL", []string{"nfl", "quarterback"}, nil, 1.4, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddInterest(ctx, &nflID, "Cincinnati Bengals", []string{"cincinnati bengals", "bengals"}, nil, 1.9, 0); err != nil {
		t.Fatal(err)
	}

	if _, err := st.AddSource(ctx, store.Source{
		Name:    "RNZ Sport",
		URL:     "https://www.rnz.co.nz/rss/sport.xml",
		Kind:    "rss",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer("OpenLede Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// 1. Before adding an NFL source, /interests should highlight NFL & Cincinnati Bengals as uncovered
	// (RNZ Sport tagged "Sports" + "Sports > Rugby" must NOT mask missing NFL coverage).
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/interests", nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("GET /interests returned %d", rec1.Code)
	}
	body1 := rec1.Body.String()
	for _, want := range []string{
		"Add Matching News Sources",
		"Sports &gt; NFL",
		"Sports &gt; NFL &gt; Cincinnati Bengals",
		`href="/onboarding/sources"`,
		"No source yet",
	} {
		if !strings.Contains(body1, want) {
			t.Errorf("expected /interests to contain %q", want)
		}
	}

	// 2. Adding ESPN (NFL) covers both Sports > NFL and Sports > NFL > Cincinnati Bengals -> callout clears.
	if _, err := st.AddSource(ctx, store.Source{
		Name:    "ESPN (NFL)",
		URL:     "https://www.espn.com/espn/rss/nfl/news",
		Kind:    "rss",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/interests", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /interests after adding NFL source returned %d", rec2.Code)
	}
	body2 := rec2.Body.String()
	if strings.Contains(body2, "No source yet") {
		t.Errorf("expected no uncovered badges after adding ESPN (NFL)")
	}
	if strings.Contains(body2, "Add Matching News Sources") {
		t.Errorf("expected source gap callout hidden once all active topics are covered")
	}

	// 3. Even when covered, arriving right after /interests/browse with status=catalog_added&added=1
	// still offers recommended sources if unadded catalog matches remain.
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/interests?status=catalog_added&added=1", nil))
	if rec3.Code != http.StatusOK {
		t.Fatalf("GET /interests?status=catalog_added&added=1 returned %d", rec3.Code)
	}
	if !strings.Contains(rec3.Body.String(), "Add Matching News Sources") {
		t.Errorf("expected post-catalog-add callout when unadded recommended sources exist")
	}
}

func TestInterestsCoverageRespectsCustomFeedStoriesAndDisabledCatalogSources(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sportsID, err := st.AddInterest(ctx, nil, "Sports", []string{"championship"}, nil, 1.0, 0)
	if err != nil {
		t.Fatal(err)
	}
	nflID, err := st.AddInterest(ctx, &sportsID, "NFL", []string{"nfl"}, nil, 1.4, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddInterest(ctx, &nflID, "Cincinnati Bengals", []string{"cincinnati bengals", "bengals"}, nil, 1.9, 0); err != nil {
		t.Fatal(err)
	}

	// Custom non-catalog feed + a recent saved edition story under Sports > NFL > Cincinnati Bengals.
	customSrcID, err := st.AddSource(ctx, store.Source{
		Name:    "Custom Bengals Blog",
		URL:     "https://bengals-fan-blog.example/rss.xml",
		Kind:    "rss",
		Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	artID, err := st.UpsertArticle(ctx, store.Article{
		SourceID:       customSrcID,
		CanonicalURL:   "https://bengals-fan-blog.example/sunday-win",
		OriginalURL:    "https://bengals-fan-blog.example/sunday-win",
		Title:          "Bengals rally for Sunday win",
		PublishedAt:    now.Add(-24 * time.Hour),
		PaywallStatus:  "free",
		ContentHash:    "hash-bengals-1",
		MatchedTopics:  []string{"Sports > NFL > Cincinnati Bengals"},
		RelevanceScore: 4.5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEdition(ctx, store.Edition{
		Date:         "2026-12-16",
		GeneratedAt:  now.Add(-12 * time.Hour),
		StoryCount:   1,
		ArticleCount: 1,
		Stories: []store.Story{
			{
				EditionDate:  "2026-12-16",
				ClusterKey:   "bengals-win",
				PrimaryTopic: "Sports > NFL > Cincinnati Bengals",
				Title:        "Bengals Rally for Sunday Win",
				BriefSummary: "Cincinnati secured a late victory.",
				Score:        4.5,
				Provider:     "extractive",
				Articles:     []store.Article{{ID: artID}},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer("OpenLede Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.nowFunc = func() time.Time { return now }
	h := srv.Handler()

	// 1. Recent story from custom non-catalog feed covers Sports > NFL > Cincinnati Bengals and its ancestors.
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/interests", nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("GET /interests returned %d", rec1.Code)
	}
	body1 := rec1.Body.String()
	if strings.Contains(body1, "No source yet") || strings.Contains(body1, "Add Matching News Sources") {
		t.Fatalf("expected recent story from custom feed to clear uncovered source warning")
	}

	// 2. Disable all recommended catalog sources in the DB (simulating a user who intentionally disabled them)
	// and verify computeInterestSourceCoverage does not count disabled catalog sources as unadded.
	for _, entry := range srv.sourceCatalog().Recommend([]string{"Sports", "Sports > NFL", "Sports > NFL > Cincinnati Bengals"}, srv.interestCatalog()) {
		if _, err := st.AddSource(ctx, store.Source{
			Name:    entry.Source.Name,
			URL:     entry.Source.URL,
			Kind:    entry.Source.Kind,
			Enabled: false,
		}); err != nil {
			t.Fatal(err)
		}
	}
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/interests?status=catalog_added&added=1", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /interests?status=catalog_added&added=1 returned %d", rec2.Code)
	}
	if strings.Contains(rec2.Body.String(), "Add Matching News Sources") {
		t.Errorf("expected disabled catalog sources not to trigger un-dismissible recommendation callout")
	}
}
