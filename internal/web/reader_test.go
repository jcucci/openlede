package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/ingest"
	"github.com/jcucci/openlede/internal/paywall"
	"github.com/jcucci/openlede/internal/store"
)

func seedStoryWithArticle(t *testing.T, st *store.Store, editionDate, topic, storyTitle string, art store.Article) (int64, int64) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)

	if art.SourceID == 0 {
		srcID, err := st.AddSource(ctx, store.Source{
			Name:    "Open Newsroom " + storyTitle,
			URL:     fmt.Sprintf("https://feed.example.org/%s.xml", strings.ToLower(strings.ReplaceAll(storyTitle, " ", "-"))),
			Enabled: true,
		})
		if err != nil {
			t.Fatalf("AddSource: %v", err)
		}
		art.SourceID = srcID
	}
	if art.PublishedAt.IsZero() {
		art.PublishedAt = now
	}
	if art.PaywallStatus == "" {
		art.PaywallStatus = paywall.StatusFree
	}
	if art.ContentHash == "" {
		art.ContentHash = "hash:" + art.CanonicalURL
	}
	if art.RelevanceScore == 0 {
		art.RelevanceScore = 4.0
	}

	artID, err := st.UpsertArticle(ctx, art)
	if err != nil {
		t.Fatalf("UpsertArticle: %v", err)
	}

	ed, err := st.GetEdition(ctx, editionDate)
	if err != nil {
		t.Fatalf("GetEdition: %v", err)
	}
	var stories []store.Story
	if ed != nil {
		stories = ed.Stories
	}
	stories = append(stories, store.Story{
		PrimaryTopic:    topic,
		Title:           storyTitle,
		BriefSummary:    "Brief summary for " + storyTitle,
		DetailedSummary: "Detailed summary for " + storyTitle,
		Score:           5.0,
		Provider:        "extractive",
		Articles:        []store.Article{{ID: artID, CanonicalURL: art.CanonicalURL}},
	})
	if err := st.SaveEdition(ctx, store.Edition{
		Date:         editionDate,
		GeneratedAt:  now,
		StoryCount:   len(stories),
		ArticleCount: len(stories),
		Stories:      stories,
	}); err != nil {
		t.Fatalf("SaveEdition: %v", err)
	}

	savedEd, err := st.GetEdition(ctx, editionDate)
	if err != nil || savedEd == nil {
		t.Fatalf("reload edition: %v", err)
	}
	for _, s := range savedEd.Stories {
		if s.Title == storyTitle {
			return s.ID, artID
		}
	}
	t.Fatalf("story %q not found after SaveEdition", storyTitle)
	return 0, 0
}

func TestStoryReaderViewRenderingSanitizationAndZeroPersistence(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var fetchCount atomic.Int32
	articleBodySentinel := "UNIQUE_COPYRIGHTED_SENTINEL_BODY_TEXT_NEVER_PERSIST"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetchCount.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html>
<html>
<head>
  <title>Open Grid Standards</title>
  <meta name="author" content="By Nora Chen &lt;script&gt;alert(9)&lt;/script&gt;">
</head>
<body>
  <nav><a href="/">Home</a> <a href="/about">About</a></nav>
  <article class="article-body">
    <h1>Open Grid Standards</h1>
    <div class="ad-slot"><p>Sponsored ad clutter that must disappear.</p></div>
    <p>%s introduces a calm, structured reading experience with literal &lt;script&gt;alert(1)&lt;/script&gt; and &lt;img src=x onerror=alert(2)&gt; text safely escaped.</p>
    <img src="https://evil.example/tracker.png" alt="tracking pixel">
    <h2>Technical Highlights</h2>
    <p>Engineers published transparent specifications for municipal microgrids across coastal districts.</p>
    <blockquote><p>Reliability improves dramatically when local storage coordinates with open telemetry.</p></blockquote>
    <h3>Deployment Checklist</h3>
    <ul>
      <li>Verify bidirectional inverter firmware compliance.</li>
      <li>Publish quarterly uptime telemetry for public review.</li>
    </ul>
    <ol>
      <li>Run islanding failover drills.</li>
      <li>Certify automated substation reconnect timings.</li>
    </ol>
    <div class="related-articles">
      <h2>Related Stories</h2>
      <ul>
        <li><a href="/r1">Related link one</a></li>
        <li><a href="/r2">Related link two</a></li>
      </ul>
    </div>
    <script>alert("xss")</script>
  </article>
</body>
</html>`, articleBodySentinel)
	}))
	defer upstream.Close()

	artURL := upstream.URL + "/articles/open-grid?utm_source=rss"
	storyID, artID := seedStoryWithArticle(t, st, "2026-12-06", "Energy", "Open Grid Standards", store.Article{
		CanonicalURL: ingest.CanonicalizeURL(artURL),
		OriginalURL:  artURL,
		Title:        "Open Grid Standards",
		Excerpt:      "Short feed excerpt only.",
		AllowCopy:    false,
		FullText:     "",
	})

	srv, err := NewServer("OpenLede Reader Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.Fetcher.AllowPrivateNetworks = true
	h := srv.Handler()

	// 1. Story detail page must display the Reader View action link for non-paywalled articles.
	storyRec := httptest.NewRecorder()
	h.ServeHTTP(storyRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d", storyID), nil))
	if storyRec.Code != http.StatusOK {
		t.Fatalf("GET /stories/%d returned %d", storyID, storyRec.Code)
	}
	readerPath := fmt.Sprintf("/stories/%d/reader/%d", storyID, artID)
	if !strings.Contains(storyRec.Body.String(), fmt.Sprintf(`href="%s">Reader View</a>`, readerPath)) {
		t.Errorf("expected Reader View link %q on story page", readerPath)
	}

	// 2. GET Reader View fetches live and renders structured, sanitized editorial blocks.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, readerPath, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s returned %d:\n%s", readerPath, rec.Code, rec.Body.String())
	}
	if fetchCount.Load() != 1 {
		t.Errorf("expected exactly 1 live upstream fetch, got %d", fetchCount.Load())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want %q", cc, "no-store")
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "img-src 'none'") || !strings.Contains(csp, "default-src 'self'") {
		t.Errorf("unexpected strict CSP header: %q", csp)
	}

	body := rec.Body.String()
	for _, want := range []string{
		fmt.Sprintf(`href="/stories/%d"`, storyID),
		fmt.Sprintf(`href="%s/articles/open-grid"`, upstream.URL),
		`target="_blank" rel="noopener noreferrer"`,
		"Open original article",
		articleBodySentinel,
		"<h2>Technical Highlights</h2>",
		"<h3>Deployment Checklist</h3>",
		"<blockquote><p>Reliability improves dramatically when local storage coordinates with open telemetry.</p></blockquote>",
		"<ul>",
		"<li>Verify bidirectional inverter firmware compliance.</li>",
		"<ol>",
		"<li>Run islanding failover drills.</li>",
		"By Nora Chen",
		"&lt;script&gt;alert(1)&lt;/script&gt;",
		"&lt;img src=x onerror=alert(2)&gt;",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("reader HTML missing %q", want)
		}
	}

	for _, forbidden := range []string{
		"<script",
		"<img ",
		"tracker.png",
		"Sponsored ad clutter",
		"Related link one",
		`alert("xss")`,
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("reader HTML must not contain %q", forbidden)
		}
	}

	// 3. Zero DB persistence: copyrighted body text must NEVER be stored in SQLite.
	reloaded, err := st.GetStory(ctx, storyID)
	if err != nil || reloaded == nil || len(reloaded.Articles) != 1 {
		t.Fatalf("reload story failed: %+v err=%v", reloaded, err)
	}
	storedArt := reloaded.Articles[0]
	if storedArt.FullText != "" {
		t.Errorf("expected FullText to remain empty in SQLite, got %q", storedArt.FullText)
	}
	if strings.Contains(storedArt.Excerpt, articleBodySentinel) {
		t.Errorf("copyrighted article text leaked into stored Excerpt")
	}
}

func TestStoryReaderOwnershipChecks(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var fetchCount atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetchCount.Add(1)
		fmt.Fprint(w, `<article><p>Article prose that should never be fetched on ownership mismatch.</p></article>`)
	}))
	defer upstream.Close()

	storyA, artA := seedStoryWithArticle(t, st, "2026-12-06", "Tech", "Story Alpha", store.Article{
		CanonicalURL: ingest.CanonicalizeURL(upstream.URL + "/a"),
		OriginalURL:  upstream.URL + "/a",
		Title:        "Article A",
	})
	storyB, artB := seedStoryWithArticle(t, st, "2026-12-06", "Tech", "Story Beta", store.Article{
		CanonicalURL: ingest.CanonicalizeURL(upstream.URL + "/b"),
		OriginalURL:  upstream.URL + "/b",
		Title:        "Article B",
	})
	_ = storyB

	srv, err := NewServer("OpenLede Ownership Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.Fetcher.AllowPrivateNetworks = true
	h := srv.Handler()

	cases := []struct {
		name string
		path string
	}{
		{"mismatched article from other story", fmt.Sprintf("/stories/%d/reader/%d", storyA, artB)},
		{"unknown story id", fmt.Sprintf("/stories/99999/reader/%d", artA)},
		{"unknown article id", fmt.Sprintf("/stories/%d/reader/99999", storyA)},
		{"non-numeric story id", fmt.Sprintf("/stories/abc/reader/%d", artA)},
		{"non-numeric article id", fmt.Sprintf("/stories/%d/reader/abc", storyA)},
		{"zero article id", fmt.Sprintf("/stories/%d/reader/0", storyA)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if rec.Code != http.StatusNotFound {
				t.Errorf("GET %s = %d, want 404", tc.path, rec.Code)
			}
		})
	}
	if fetchCount.Load() != 0 {
		t.Errorf("expected 0 upstream fetches for rejected ownership checks, got %d", fetchCount.Load())
	}
}

func TestStoryReaderPaywallAndBlockedDomainRejection(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var fetchCount atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetchCount.Add(1)
		switch r.URL.Path {
		case "/live-jsonld-paywall":
			fmt.Fprint(w, `<html><head><script type="application/ld+json">{"@type":"NewsArticle","isAccessibleForFree":false}</script></head><body><article><p>Subscriber teaser text that must not appear in reader view.</p></article></body></html>`)
		case "/live-phrase-paywall":
			fmt.Fprint(w, `<html><body><article><p>Opening paragraph before the gate.</p><div class="paywall-gate"><p>Subscribe to continue reading this article.</p></div></article></body></html>`)
		case "/live-402":
			w.WriteHeader(http.StatusPaymentRequired)
			fmt.Fprint(w, `<html><body><p>Payment Required</p></body></html>`)
		default:
			fmt.Fprint(w, `<article><p>Should not be reached for pre-blocked domains.</p></article>`)
		}
	}))
	defer upstream.Close()

	// 1. Stored paywalled article.
	storyPaywalled, artPaywalled := seedStoryWithArticle(t, st, "2026-12-06", "World", "Stored Paywalled Story", store.Article{
		CanonicalURL:  ingest.CanonicalizeURL(upstream.URL + "/stored-paywalled"),
		OriginalURL:   upstream.URL + "/stored-paywalled",
		Title:         "Stored Paywalled Article",
		PaywallStatus: paywall.StatusPaywalled,
	})

	// 2. Config-blocked domain.
	storyCfgBlocked, artCfgBlocked := seedStoryWithArticle(t, st, "2026-12-06", "World", "Config Blocked Story", store.Article{
		CanonicalURL: "https://config-locked.example.com/article",
		OriginalURL:  "https://www.config-locked.example.com/article",
		Title:        "Config Blocked Article",
	})

	// 3. Persisted custom-blocked domain.
	storyCustomBlocked, artCustomBlocked := seedStoryWithArticle(t, st, "2026-12-06", "World", "Custom Blocked Story", store.Article{
		CanonicalURL: "https://custom-locked.example.org/post",
		OriginalURL:  "https://custom-locked.example.org/post",
		Title:        "Custom Blocked Article",
	})
	if _, _, _, err := st.BlockDomainAndMarkArticlesPaywalled(ctx, "custom-locked.example.org"); err != nil {
		t.Fatal(err)
	}
	// Also test an article whose PaywallStatus is still "free" while its domain is in the persisted blocklist.
	storyCustomFreeStatus, artCustomFreeStatus := seedStoryWithArticle(t, st, "2026-12-06", "World", "Custom Blocked Free Status Story", store.Article{
		CanonicalURL:  "https://sub.custom-locked.example.org/post2",
		OriginalURL:   "https://sub.custom-locked.example.org/post2",
		Title:         "Subdomain Custom Blocked Article",
		PaywallStatus: paywall.StatusFree,
	})

	// 4. Live-detected paywalls (JSON-LD, phrase gate, HTTP 402).
	storyLiveJSONLD, artLiveJSONLD := seedStoryWithArticle(t, st, "2026-12-06", "World", "Live JSONLD Paywall", store.Article{
		CanonicalURL: ingest.CanonicalizeURL(upstream.URL + "/live-jsonld-paywall"),
		OriginalURL:  upstream.URL + "/live-jsonld-paywall",
		Title:        "Live JSONLD Paywall",
	})
	storyLivePhrase, artLivePhrase := seedStoryWithArticle(t, st, "2026-12-06", "World", "Live Phrase Paywall", store.Article{
		CanonicalURL: ingest.CanonicalizeURL(upstream.URL + "/live-phrase-paywall"),
		OriginalURL:  upstream.URL + "/live-phrase-paywall",
		Title:        "Live Phrase Paywall",
	})
	storyLive402, artLive402 := seedStoryWithArticle(t, st, "2026-12-06", "World", "Live 402 Paywall", store.Article{
		CanonicalURL: ingest.CanonicalizeURL(upstream.URL + "/live-402"),
		OriginalURL:  upstream.URL + "/live-402",
		Title:        "Live 402 Paywall",
	})

	srv, err := NewServer("OpenLede Paywall Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.ConfigBlockedDomains = []string{"config-locked.example.com", "nytimes.com"}
	srv.Fetcher.AllowPrivateNetworks = true
	h := srv.Handler()

	// Pre-fetch rejections must hide the Reader View link on story page AND return 403 without hitting upstream.
	preBlocked := []struct {
		name    string
		storyID int64
		artID   int64
	}{
		{"stored paywalled", storyPaywalled, artPaywalled},
		{"config blocked domain", storyCfgBlocked, artCfgBlocked},
		{"persisted custom blocked domain", storyCustomBlocked, artCustomBlocked},
		{"persisted custom blocked subdomain", storyCustomFreeStatus, artCustomFreeStatus},
	}
	for _, tc := range preBlocked {
		t.Run(tc.name, func(t *testing.T) {
			storyRec := httptest.NewRecorder()
			h.ServeHTTP(storyRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d", tc.storyID), nil))
			if strings.Contains(storyRec.Body.String(), ">Reader View</a>") {
				t.Errorf("%s: story page must omit Reader View link", tc.name)
			}

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d/reader/%d", tc.storyID, tc.artID), nil))
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s: got status %d, want 403", tc.name, rec.Code)
			}
			if !strings.Contains(rec.Body.String(), "Open original article") {
				t.Errorf("%s: expected Open original article fallback link", tc.name)
			}
		})
	}
	if fetchCount.Load() != 0 {
		t.Errorf("pre-blocked checks must not contact upstream, got %d requests", fetchCount.Load())
	}

	// Live paywall detection must reject with 403 and never render subscriber teaser text.
	livePaywalls := []struct {
		name    string
		storyID int64
		artID   int64
		leak    string
	}{
		{"live JSON-LD paywall", storyLiveJSONLD, artLiveJSONLD, "Subscriber teaser text"},
		{"live phrase gate", storyLivePhrase, artLivePhrase, "Opening paragraph before the gate"},
		{"live HTTP 402", storyLive402, artLive402, "Payment Required"},
	}
	for _, tc := range livePaywalls {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d/reader/%d", tc.storyID, tc.artID), nil))
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s: got status %d, want 403", tc.name, rec.Code)
			}
			body := rec.Body.String()
			if strings.Contains(body, tc.leak) {
				t.Errorf("%s: leaked paywalled body %q", tc.name, tc.leak)
			}
			if !strings.Contains(body, "Paywall detected") || !strings.Contains(body, "Open original article") {
				t.Errorf("%s: expected calm paywall notice with original article link", tc.name)
			}
		})
	}

	// Redirect from an allowed URL to a blocked domain must be aborted in CheckRedirect BEFORE dialing the blocked host.
	t.Run("redirect to blocked domain aborted pre-dial", func(t *testing.T) {
		var blockedDialed atomic.Int32
		redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://www.nytimes.com/2026/12/06/world/locked.html", http.StatusFound)
		}))
		defer redirectSrv.Close()

		storyRedir, artRedir := seedStoryWithArticle(t, st, "2026-12-06", "World", "Redirect To Blocked Story", store.Article{
			CanonicalURL: ingest.CanonicalizeURL(redirectSrv.URL + "/go"),
			OriginalURL:  redirectSrv.URL + "/go",
			Title:        "Redirect To Blocked Article",
		})

		redirSrv, err := NewServer("OpenLede Redirect Test", st, nil, ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		redirSrv.ConfigBlockedDomains = []string{"nytimes.com"}
		redirSrv.Fetcher.AllowPrivateNetworks = true
		baseTransport := redirSrv.Fetcher.Client.Transport
		redirSrv.Fetcher.Client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Hostname(), "nytimes.com") {
				blockedDialed.Add(1)
				return nil, fmt.Errorf("unexpected request dialed blocked domain %s", req.URL)
			}
			return baseTransport.RoundTrip(req)
		})

		rec := httptest.NewRecorder()
		redirSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d/reader/%d", storyRedir, artRedir), nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("redirect to blocked domain: got %d, want 403", rec.Code)
		}
		if blockedDialed.Load() != 0 {
			t.Errorf("blocked domain must not be dialed after redirect; got %d requests", blockedDialed.Load())
		}
		if !strings.Contains(rec.Body.String(), "blocked domain") {
			t.Errorf("expected blocked domain notice, got:\n%s", rec.Body.String())
		}
	})

	// Redirect to non-HTTP scheme must be classified via ingest.ErrBlockedRedirect and return 403 security notice.
	t.Run("redirect to disallowed scheme", func(t *testing.T) {
		badRedirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "file:///etc/passwd")
			w.WriteHeader(http.StatusFound)
		}))
		defer badRedirSrv.Close()

		storyBadRedir, artBadRedir := seedStoryWithArticle(t, st, "2026-12-06", "Security", "Disallowed Scheme Redirect Story", store.Article{
			CanonicalURL: ingest.CanonicalizeURL(badRedirSrv.URL + "/bad-redir"),
			OriginalURL:  badRedirSrv.URL + "/bad-redir",
			Title:        "Disallowed Scheme Redirect",
		})

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d/reader/%d", storyBadRedir, artBadRedir), nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("redirect to file:// scheme: got %d, want 403", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "Reader View blocked for security") {
			t.Errorf("expected security notice for disallowed redirect scheme, got:\n%s", rec.Body.String())
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestStoryReaderSSRFRejection(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var hitPrivate atomic.Int32
	privateSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitPrivate.Add(1)
		fmt.Fprint(w, `<article><p>INTERNAL_SECRET_METADATA_DO_NOT_EXFILTRATE</p></article>`)
	}))
	defer privateSrv.Close()

	storyID, artID := seedStoryWithArticle(t, st, "2026-12-06", "Security", "Private Network Target", store.Article{
		CanonicalURL: ingest.CanonicalizeURL(privateSrv.URL + "/internal"),
		OriginalURL:  privateSrv.URL + "/internal",
		Title:        "Private Network Target",
	})

	// Default NewServer enforces AllowPrivateNetworks == false.
	srv, err := NewServer("OpenLede SSRF Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if srv.Fetcher.AllowPrivateNetworks {
		t.Fatal("NewServer Fetcher must default to AllowPrivateNetworks=false")
	}
	h := srv.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d/reader/%d", storyID, artID), nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for SSRF loopback fetch, got %d", rec.Code)
	}
	if hitPrivate.Load() != 0 {
		t.Errorf("SSRF protection failed: private server received %d requests", hitPrivate.Load())
	}
	body := rec.Body.String()
	if strings.Contains(body, "INTERNAL_SECRET_METADATA") {
		t.Error("response leaked internal target content")
	}
	if !strings.Contains(body, "Reader View blocked for security") {
		t.Errorf("expected calm SSRF security notice, got:\n%s", body)
	}
}

func TestStoryReaderGracefulUpstreamFallbacks(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status-403":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `<html><body>Access Denied</body></html>`)
		case "/status-429":
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `<html><body>Too Many Requests</body></html>`)
		case "/status-500":
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `<html><body>Server Error</body></html>`)
		case "/timeout":
			select {
			case <-time.After(500 * time.Millisecond):
			case <-r.Context().Done():
			}
		case "/empty-spa":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<html><body><nav><a href="/">Home</a></nav><div id="app"><p>Please enable JavaScript.</p></div></body></html>`)
		case "/pdf-doc":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte("%PDF-1.7\n1 0 obj\n<< /Type /Catalog >>\nendobj\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	cases := []struct {
		name       string
		path       string
		wantNotice string
	}{
		{"upstream 403", "/status-403", "Publisher blocked automated access"},
		{"upstream 429", "/status-429", "Publisher rate-limited request"},
		{"upstream 500", "/status-500", "The publisher returned HTTP 500"},
		{"upstream timeout", "/timeout", "Publisher request timed out"},
		{"empty extraction", "/empty-spa", "Readable content could not be extracted"},
		{"non-HTML PDF", "/pdf-doc", "Unsupported document format"},
	}

	srv, err := NewServer("OpenLede Fallback Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.Fetcher = ingest.NewFetcher("OpenLede-Test", 80*time.Millisecond)
	srv.Fetcher.AllowPrivateNetworks = true
	h := srv.Handler()

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			targetURL := upstream.URL + tc.path
			storyID, artID := seedStoryWithArticle(t, st, "2026-12-06", "Fallback", fmt.Sprintf("Fallback Story %d", i), store.Article{
				CanonicalURL: ingest.CanonicalizeURL(targetURL),
				OriginalURL:  targetURL,
				Title:        "Fallback Article " + tc.name,
			})

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d/reader/%d", storyID, artID), nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: expected 200 OK graceful fallback, got %d", tc.name, rec.Code)
			}
			body := rec.Body.String()
			if !strings.Contains(body, tc.wantNotice) {
				t.Errorf("%s: expected notice %q in body:\n%s", tc.name, tc.wantNotice, body)
			}
			if !strings.Contains(body, fmt.Sprintf(`href="%s" target="_blank" rel="noopener noreferrer"`, targetURL)) {
				t.Errorf("%s: expected direct link to original article %q in new tab", tc.name, targetURL)
			}
			if !strings.Contains(body, fmt.Sprintf(`href="/stories/%d"`, storyID)) {
				t.Errorf("%s: expected back link to story", tc.name)
			}
		})
	}
}

func TestStoryReaderAuthorNormalizationAndCanceledContext(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cancelStarted := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/no-byline":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<html><body><article><p>Clean article body with no embedded byline so stored feed author metadata is used instead.</p></article></body></html>`)
		case "/slow-cancel":
			close(cancelStarted)
			<-r.Context().Done()
		}
	}))
	defer upstream.Close()

	srv, err := NewServer("OpenLede Reader Edge Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.Fetcher.AllowPrivateNetworks = true
	h := srv.Handler()

	// Stored Author prefixed with "By " must not render "By By Jane Doe".
	storyID, artID := seedStoryWithArticle(t, st, "2026-12-06", "Tech", "Byline Normalization Story", store.Article{
		CanonicalURL: ingest.CanonicalizeURL(upstream.URL + "/no-byline"),
		OriginalURL:  upstream.URL + "/no-byline",
		Title:        "Byline Normalization",
		Author:       "By Jane Doe",
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d/reader/%d", storyID, artID), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "By By Jane Doe") {
		t.Error("rendered duplicate 'By By Jane Doe' prefix")
	}
	if !strings.Contains(body, "By Jane Doe") {
		t.Errorf("expected normalized 'By Jane Doe' in body")
	}

	// Client-canceled context during upstream fetch must return early without rendering a fallback page.
	storyCancel, artCancel := seedStoryWithArticle(t, st, "2026-12-06", "Tech", "Canceled Request Story", store.Article{
		CanonicalURL: ingest.CanonicalizeURL(upstream.URL + "/slow-cancel"),
		OriginalURL:  upstream.URL + "/slow-cancel",
		Title:        "Canceled Request",
	})
	cancelCtx, cancel := context.WithCancel(ctx)
	go func() {
		<-cancelStarted
		cancel()
	}()
	cancelReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d/reader/%d", storyCancel, artCancel), nil).WithContext(cancelCtx)
	cancelRec := httptest.NewRecorder()
	h.ServeHTTP(cancelRec, cancelReq)
	if cancelRec.Body.Len() != 0 {
		t.Errorf("expected empty response body when client context is canceled mid-fetch, got %d bytes", cancelRec.Body.Len())
	}
}

func TestIssue61PromotedReaderViewAcrossEditionStoryAndInlinePane(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var fetchCount atomic.Int32
	liveSentinel := "ISSUE61_INLINE_READER_SENTINEL_NEVER_STORE"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetchCount.Add(1)
		switch r.URL.Path {
		case "/lead-article":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, `<html><body><article><h1>Sodium-Ion Storage Breakthrough</h1><p>%s demonstrates inline Reader View without leaving the Daily Edition queue.</p><p>Second paragraph of clean editorial text for reliable extraction.</p></article></body></html>`, liveSentinel)
		case "/alt-article":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<html><body><article><h1>Regional Grid Report</h1><p>Alternate non-paywalled coverage switched cleanly in one click inside Reader View.</p><p>Additional engineering context from the regional public broadcaster.</p></article></body></html>`)
		case "/live-paywall":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<html><head><script type="application/ld+json">{"@type":"NewsArticle","isAccessibleForFree":false}</script></head><body><article><p>SECRET_SUBSCRIBER_TEASER_INLINE</p></article></body></html>`)
		case "/status-403":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `<html><body>Forbidden</body></html>`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	day := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	addSrc := func(name, feedURL string) int64 {
		t.Helper()
		id, err := st.AddSource(ctx, store.Source{Name: name, URL: feedURL, Enabled: true})
		if err != nil {
			t.Fatalf("AddSource(%s): %v", name, err)
		}
		return id
	}
	srcLead := addSrc("Open Wire", "https://openwire.example/rss.xml")
	srcAlt := addSrc("Public Broadcaster", "https://public.example/rss.xml")
	srcPaid := addSrc("Locked Times", "https://locked.example/rss.xml")

	addArt := func(srcID int64, rawURL, title, status string, allowCopy bool) store.Article {
		t.Helper()
		id, err := st.UpsertArticle(ctx, store.Article{
			SourceID:       srcID,
			CanonicalURL:   ingest.CanonicalizeURL(rawURL),
			OriginalURL:    rawURL,
			Title:          title,
			PublishedAt:    day,
			PaywallStatus:  status,
			AllowCopy:      allowCopy,
			ContentHash:    "h:" + rawURL,
			RelevanceScore: 4.5,
		})
		if err != nil {
			t.Fatalf("UpsertArticle(%s): %v", rawURL, err)
		}
		return store.Article{ID: id, CanonicalURL: ingest.CanonicalizeURL(rawURL)}
	}

	artLead := addArt(srcLead, upstream.URL+"/lead-article", "Sodium-Ion Storage Breakthrough", paywall.StatusFree, false)
	artAlt := addArt(srcAlt, upstream.URL+"/alt-article", "Regional Grid Report", paywall.StatusFree, true)
	artPaid := addArt(srcPaid, upstream.URL+"/paid-article", "Subscriber Grid Column", paywall.StatusPaywalled, false)
	artConfigBlocked := addArt(srcPaid, "https://config-blocked.example.com/story", "Config Blocked Piece", paywall.StatusFree, false)
	artCustomBlocked := addArt(srcPaid, "https://custom-blocked.example.org/story", "Custom Blocked Piece", paywall.StatusFree, false)
	artLivePaywall := addArt(srcLead, upstream.URL+"/live-paywall", "Live Paywall Inline", paywall.StatusFree, false)
	artUpstream403 := addArt(srcLead, upstream.URL+"/status-403", "Upstream 403 Inline", paywall.StatusFree, false)

	if _, _, _, err := st.BlockDomainAndMarkArticlesPaywalled(ctx, "custom-blocked.example.org"); err != nil {
		t.Fatal(err)
	}

	if err := st.SaveEdition(ctx, store.Edition{
		Date: "2026-12-10", GeneratedAt: day, StoryCount: 5, ArticleCount: 7, IntroNote: "5 stories",
		Stories: []store.Story{
			{
				PrimaryTopic:    "Energy",
				Title:           "Multi-Source Grid Story",
				BriefSummary:    "Brief multi-source summary.",
				DetailedSummary: "Detailed multi-source paragraph one.\n\nDetailed multi-source paragraph two.",
				Score:           6.0,
				Provider:        "extractive",
				Articles:        []store.Article{artLead, artAlt, artPaid},
			},
			{
				PrimaryTopic:    "Energy",
				Title:           "Config Blocked Story",
				BriefSummary:    "Blocked by config.",
				DetailedSummary: "Blocked by config detail.",
				Score:           5.0,
				Provider:        "extractive",
				Articles:        []store.Article{artConfigBlocked},
			},
			{
				PrimaryTopic:    "Energy",
				Title:           "Custom Blocked Story",
				BriefSummary:    "Blocked by custom list.",
				DetailedSummary: "Blocked by custom list detail.",
				Score:           4.0,
				Provider:        "extractive",
				Articles:        []store.Article{artCustomBlocked},
			},
			{
				PrimaryTopic:    "Energy",
				Title:           "Live Paywall Story",
				BriefSummary:    "Live paywall test.",
				DetailedSummary: "Live paywall detail.",
				Score:           3.0,
				Provider:        "extractive",
				Articles:        []store.Article{artLivePaywall},
			},
			{
				PrimaryTopic:    "Energy",
				Title:           "Upstream 403 Story",
				BriefSummary:    "Upstream 403 test.",
				DetailedSummary: "Upstream 403 detail.",
				Score:           2.0,
				Provider:        "extractive",
				Articles:        []store.Article{artUpstream403},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	ed, err := st.GetEdition(ctx, "2026-12-10")
	if err != nil || ed == nil || len(ed.Stories) != 5 {
		t.Fatalf("GetEdition failed: %+v err=%v", ed, err)
	}
	multiID := ed.Stories[0].ID
	cfgBlockedID := ed.Stories[1].ID
	customBlockedID := ed.Stories[2].ID
	livePaywallID := ed.Stories[3].ID
	upstream403ID := ed.Stories[4].ID

	srv, err := NewServer("OpenLede #61 Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.ConfigBlockedDomains = []string{"config-blocked.example.com"}
	srv.Fetcher.AllowPrivateNetworks = true
	h := srv.Handler()

	// 1. Daily Edition exposes 1-click Reader View directly on eligible story cards (desktop queue + mobile CTA),
	//    alternate non-paywalled source picker, and desktop segmented Summary|Reader switcher, while omitting blocked/paywalled links.
	edRec := httptest.NewRecorder()
	h.ServeHTTP(edRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if edRec.Code != http.StatusOK {
		t.Fatalf("GET / returned %d", edRec.Code)
	}
	edBody := edRec.Body.String()
	leadReaderURL := fmt.Sprintf("/stories/%d/reader/%d", multiID, artLead.ID)
	altReaderURL := fmt.Sprintf("/stories/%d/reader/%d", multiID, artAlt.ID)
	paidReaderURL := fmt.Sprintf("/stories/%d/reader/%d", multiID, artPaid.ID)
	for _, want := range []string{
		fmt.Sprintf(`data-reader-url="%s"`, leadReaderURL),
		fmt.Sprintf(`data-queue-reader="%d"`, multiID),
		fmt.Sprintf(`story-reader-cta" href="%s">Reader View</a>`, leadReaderURL),
		`Choose source for Reader View (2)`,
		fmt.Sprintf(`href="%s"`, altReaderURL),
		`data-reading-pane-mode="summary"`,
		`data-pane-reader-link`,
		`data-pane-reader-source`,
		`toggle reader`,
	} {
		if !strings.Contains(edBody, want) {
			t.Errorf("GET / missing %q", want)
		}
	}
	for _, forbidden := range []string{
		paidReaderURL,
		fmt.Sprintf("/stories/%d/reader/%d", cfgBlockedID, artConfigBlocked.ID),
		fmt.Sprintf("/stories/%d/reader/%d", customBlockedID, artCustomBlocked.ID),
		"<script>",
		"onclick=",
	} {
		if strings.Contains(edBody, forbidden) {
			t.Errorf("GET / must not contain %q", forbidden)
		}
	}

	// 2. Story Detail page promotes Reader View CTA near the top (before detail-body) + top Edition/Summary/Reader bar.
	storyRec := httptest.NewRecorder()
	h.ServeHTTP(storyRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d", multiID), nil))
	if storyRec.Code != http.StatusOK {
		t.Fatalf("GET /stories/%d returned %d", multiID, storyRec.Code)
	}
	storyBody := storyRec.Body.String()
	topCTA := fmt.Sprintf(`class="btn btn-sm btn-primary" href="%s">Reader View</a>`, leadReaderURL)
	topCTAIdx := strings.Index(storyBody, topCTA)
	detailBodyIdx := strings.Index(storyBody, `class="detail-body"`)
	if topCTAIdx < 0 || detailBodyIdx < 0 || topCTAIdx > detailBodyIdx {
		t.Errorf("expected primary Reader View CTA before .detail-body on story.html (cta=%d, body=%d)", topCTAIdx, detailBodyIdx)
	}
	for _, want := range []string{
		`href="/editions/2026-12-10"`,
		`class="mode-switcher"`,
		fmt.Sprintf(`class="mode-tab" href="%s">Reader</a>`, leadReaderURL),
	} {
		if !strings.Contains(storyBody, want) {
			t.Errorf("story.html missing %q", want)
		}
	}

	// 3. Full Reader View page includes <- Edition, Summary|Reader switcher, multi-source switcher, and Read/Save footer actions.
	readerRec := httptest.NewRecorder()
	h.ServeHTTP(readerRec, httptest.NewRequest(http.MethodGet, leadReaderURL, nil))
	if readerRec.Code != http.StatusOK {
		t.Fatalf("GET %s returned %d", leadReaderURL, readerRec.Code)
	}
	readerBody := readerRec.Body.String()
	for _, want := range []string{
		`href="/editions/2026-12-10"`,
		fmt.Sprintf(`class="mode-tab" href="/stories/%d">Summary</a>`, multiID),
		`class="reader-source-switcher"`,
		`Open Wire`,
		fmt.Sprintf(`href="%s">Public Broadcaster</a>`, altReaderURL),
		fmt.Sprintf(`action="/stories/%d/read"`, multiID),
		fmt.Sprintf(`value="/stories/%d?auto_read=0"`, multiID),
		`>Mark unread</button>`,
		fmt.Sprintf(`action="/stories/%d/save"`, multiID),
		fmt.Sprintf(`value="/stories/%d"`, multiID),
		liveSentinel,
	} {
		if !strings.Contains(readerBody, want) {
			t.Errorf("reader.html missing %q", want)
		}
	}
	footerIdx := strings.Index(readerBody, `class="reader-attribution"`)
	if footerIdx < 0 {
		t.Fatal("reader.html missing .reader-attribution footer")
	}
	if strings.Contains(readerBody[footerIdx:], fmt.Sprintf(`name="return_to" value="%s"`, leadReaderURL)) {
		t.Error("standalone reader.html Read/Save forms must not redirect back to reader URL (avoids redundant upstream fetch)")
	}
	if strings.Contains(readerBody, paidReaderURL) {
		t.Error("reader.html source switcher must omit paywalled source")
	}

	// 4. Inline desktop Reader View fragment (?pane=1) enforces no-store, strict CSP, safe return_to, multi-source switching,
	//    and zero DB persistence.
	paneRec := httptest.NewRecorder()
	h.ServeHTTP(paneRec, httptest.NewRequest(http.MethodGet, leadReaderURL+"?pane=1&return_to=%2F%3Ftopic%3DEnergy", nil))
	if paneRec.Code != http.StatusOK {
		t.Fatalf("GET %s?pane=1 returned %d", leadReaderURL, paneRec.Code)
	}
	if cc := paneRec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("reader pane Cache-Control = %q, want no-store", cc)
	}
	paneBody := paneRec.Body.String()
	if strings.Contains(paneBody, "<!doctype html>") || strings.Contains(paneBody, `<header class="masthead">`) {
		t.Error("reader pane fragment must not include full document chrome")
	}
	for _, want := range []string{
		`data-reading-pane-mode="reader"`,
		`data-pane-summary-link`,
		`data-pane-counter`,
		`data-pane-action="read"`,
		`data-pane-action="save"`,
		`value="/?topic=Energy"`,
		fmt.Sprintf(`data-pane-reader-source data-reader-url="%s"`, altReaderURL),
		liveSentinel,
	} {
		if !strings.Contains(paneBody, want) {
			t.Errorf("reader pane fragment missing %q", want)
		}
	}

	// Unsafe external return_to on ?pane=1 must be sanitized back to local edition URL.
	unsafeRetRec := httptest.NewRecorder()
	h.ServeHTTP(unsafeRetRec, httptest.NewRequest(http.MethodGet, altReaderURL+"?pane=1&return_to=https://evil.example/phish", nil))
	if unsafeRetRec.Code != http.StatusOK {
		t.Fatalf("GET alt ?pane=1 returned %d", unsafeRetRec.Code)
	}
	if strings.Contains(unsafeRetRec.Body.String(), "evil.example") {
		t.Error("reader pane leaked unsanitized external return_to")
	}
	if !strings.Contains(unsafeRetRec.Body.String(), `value="/editions/2026-12-10"`) {
		t.Error("reader pane did not fall back to safe local edition URL for unsafe return_to")
	}

	// Zero persistence check in SQLite after live reader fetches.
	reloaded, err := st.GetStory(ctx, multiID)
	if err != nil || reloaded == nil {
		t.Fatalf("GetStory reload failed: %v", err)
	}
	for _, a := range reloaded.Articles {
		if a.FullText != "" || strings.Contains(a.Excerpt, liveSentinel) {
			t.Errorf("copyrighted reader text persisted in SQLite for article %d", a.ID)
		}
	}

	// 5. Security & paywall guardrails on ?pane=1:
	//    a) Pre-blocked paywalled/blocked-domain returns 403 notice fragment without contacting upstream.
	beforeBlocked := fetchCount.Load()
	for _, path := range []string{
		paidReaderURL + "?pane=1",
		fmt.Sprintf("/stories/%d/reader/%d?pane=1", cfgBlockedID, artConfigBlocked.ID),
		fmt.Sprintf("/stories/%d/reader/%d?pane=1", customBlockedID, artCustomBlocked.ID),
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusForbidden {
			t.Errorf("GET %s = %d, want 403", path, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "<!doctype html>") || !strings.Contains(rec.Body.String(), "reader-notice-blocked") {
			t.Errorf("GET %s expected blocked notice fragment without full document chrome", path)
		}
	}
	if fetchCount.Load() != beforeBlocked {
		t.Errorf("pre-blocked ?pane=1 requests must not contact upstream")
	}

	//    b) Live paywall on ?pane=1 returns 403 notice fragment and never leaks teaser text.
	livePayRec := httptest.NewRecorder()
	h.ServeHTTP(livePayRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d/reader/%d?pane=1", livePaywallID, artLivePaywall.ID), nil))
	if livePayRec.Code != http.StatusForbidden {
		t.Errorf("live paywall ?pane=1 = %d, want 403", livePayRec.Code)
	}
	if strings.Contains(livePayRec.Body.String(), "SECRET_SUBSCRIBER_TEASER_INLINE") {
		t.Error("live paywall ?pane=1 leaked subscriber teaser text")
	}

	//    c) Graceful fallback on upstream 403 returns 200 OK fragment with Summary + Open original links.
	fbRec := httptest.NewRecorder()
	h.ServeHTTP(fbRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d/reader/%d?pane=1", upstream403ID, artUpstream403.ID), nil))
	if fbRec.Code != http.StatusOK {
		t.Errorf("upstream 403 ?pane=1 = %d, want 200", fbRec.Code)
	}
	if !strings.Contains(fbRec.Body.String(), "Publisher blocked automated access") || !strings.Contains(fbRec.Body.String(), "data-pane-summary-link") {
		t.Errorf("upstream 403 ?pane=1 missing graceful fallback notice or summary link")
	}

	//    d) Ownership mismatch on ?pane=1 returns 404.
	mismatchRec := httptest.NewRecorder()
	h.ServeHTTP(mismatchRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d/reader/%d?pane=1", cfgBlockedID, artLead.ID), nil))
	if mismatchRec.Code != http.StatusNotFound {
		t.Errorf("ownership mismatch ?pane=1 = %d, want 404", mismatchRec.Code)
	}

	//    e) SSRF rejection on ?pane=1 with default AllowPrivateNetworks=false returns 403 without hitting private server.
	ssrfSrv, err := NewServer("OpenLede SSRF Pane Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	beforeSSRF := fetchCount.Load()
	ssrfRec := httptest.NewRecorder()
	ssrfSrv.Handler().ServeHTTP(ssrfRec, httptest.NewRequest(http.MethodGet, leadReaderURL+"?pane=1", nil))
	if ssrfRec.Code != http.StatusForbidden {
		t.Errorf("SSRF ?pane=1 = %d, want 403", ssrfRec.Code)
	}
	if fetchCount.Load() != beforeSSRF {
		t.Error("SSRF ?pane=1 must not dial private network target")
	}
	if !strings.Contains(ssrfRec.Body.String(), "Reader View blocked for security") || strings.Contains(ssrfRec.Body.String(), liveSentinel) {
		t.Error("SSRF ?pane=1 did not return safe blocked security notice fragment")
	}
}

func TestIssue62ReaderAutoMarkReadAndErrorSafety(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/free-one", "/free-two":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<html><body><article><h1>Readable Open Article</h1><p>This is a full, freely accessible article with enough prose to extract cleanly in Reader View.</p><p>Second paragraph confirming readability extraction succeeds reliably.</p></article></body></html>`)
		case "/live-paywall":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<html><head><script type="application/ld+json">{"@type":"NewsArticle","isAccessibleForFree":false}</script></head><body><article><p>Subscriber teaser.</p></article></body></html>`)
		case "/status-403":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `<html><body>Forbidden</body></html>`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	storyFree1, artFree1 := seedStoryWithArticle(t, st, "2026-12-10", "Tech", "Free Standalone Story", store.Article{
		CanonicalURL: ingest.CanonicalizeURL(upstream.URL + "/free-one"),
		OriginalURL:  upstream.URL + "/free-one",
		Title:        "Free Standalone Story",
	})
	storyFree2, artFree2 := seedStoryWithArticle(t, st, "2026-12-10", "Tech", "Free Inline Pane Story", store.Article{
		CanonicalURL: ingest.CanonicalizeURL(upstream.URL + "/free-two"),
		OriginalURL:  upstream.URL + "/free-two",
		Title:        "Free Inline Pane Story",
	})
	storyPaywall, artPaywall := seedStoryWithArticle(t, st, "2026-12-10", "Tech", "Live Paywall Story", store.Article{
		CanonicalURL: ingest.CanonicalizeURL(upstream.URL + "/live-paywall"),
		OriginalURL:  upstream.URL + "/live-paywall",
		Title:        "Live Paywall Story",
	})
	story403, art403 := seedStoryWithArticle(t, st, "2026-12-10", "Tech", "Upstream 403 Story", store.Article{
		CanonicalURL: ingest.CanonicalizeURL(upstream.URL + "/status-403"),
		OriginalURL:  upstream.URL + "/status-403",
		Title:        "Upstream 403 Story",
	})

	srv, err := NewServer("OpenLede #62 Reader", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.Fetcher.AllowPrivateNetworks = true
	h := srv.Handler()

	// 1. Standalone Reader View auto-marks read on successful extraction.
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d/reader/%d", storyFree1, artFree1), nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("GET standalone reader returned %d", rec1.Code)
	}
	if !strings.Contains(rec1.Body.String(), ">Mark unread</button>") {
		t.Error("expected standalone reader to render Mark unread after auto-mark-read")
	}
	reloaded1, _ := st.GetStory(ctx, storyFree1)
	if reloaded1 == nil || reloaded1.ReadAt == nil {
		t.Fatal("expected standalone Reader View to auto-mark story read in SQLite")
	}

	// 2. Inline desktop Reader View (?pane=1) auto-marks read AND returns updated read/count data attributes for edition.js.
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d/reader/%d?pane=1&return_to=%%2F", storyFree2, artFree2), nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET inline reader ?pane=1 returned %d", rec2.Code)
	}
	paneBody := rec2.Body.String()
	for _, want := range []string{
		`data-pane-story-read="1"`,
		`data-counts-all="4"`,
		`data-counts-unread="2"`,
		`data-counts-saved="0"`,
		`class="pill read-badge">Read</span>`,
		`>Mark unread</button>`,
	} {
		if !strings.Contains(paneBody, want) {
			t.Errorf("inline reader_pane missing %q", want)
		}
	}
	reloaded2, _ := st.GetStory(ctx, storyFree2)
	if reloaded2 == nil || reloaded2.ReadAt == nil {
		t.Fatal("expected inline Reader View (?pane=1) to auto-mark story read in SQLite")
	}

	// 3. Paywall-blocked or upstream-error Reader View responses must NOT auto-mark stories read.
	recPW := httptest.NewRecorder()
	h.ServeHTTP(recPW, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d/reader/%d", storyPaywall, artPaywall), nil))
	if recPW.Code != http.StatusForbidden {
		t.Fatalf("live paywall reader = %d, want 403", recPW.Code)
	}
	if stPW, _ := st.GetStory(ctx, storyPaywall); stPW == nil || stPW.ReadAt != nil {
		t.Fatalf("paywall notice must not auto-mark story read: %+v", stPW)
	}

	rec403 := httptest.NewRecorder()
	h.ServeHTTP(rec403, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d/reader/%d?pane=1", story403, art403), nil))
	if rec403.Code != http.StatusOK {
		t.Fatalf("upstream 403 reader = %d, want 200 notice", rec403.Code)
	}
	if st403, _ := st.GetStory(ctx, story403); st403 == nil || st403.ReadAt != nil {
		t.Fatalf("upstream 403 fallback notice must not auto-mark story read: %+v", st403)
	}
}
