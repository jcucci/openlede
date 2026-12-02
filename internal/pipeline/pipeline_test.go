package pipeline_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/pipeline"
	"github.com/jcucci/openlede/internal/store"
	"github.com/jcucci/openlede/internal/web"
)

func TestPipelineAndWebEndToEnd(t *testing.T) {
	pubDate := time.Now().UTC().Format(time.RFC1123Z)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed1.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Open Sport</title>
<item>
  <title>All Blacks defeat Ireland at Eden Park in rugby thriller</title>
  <link>%s/open-all-blacks</link>
  <description>New Zealand All Blacks held off Ireland 24-21 in Auckland.</description>
  <pubDate>%s</pubDate>
</item>
<item>
  <title>All Blacks insider analysis behind paywall</title>
  <link>%s/paywalled-analysis</link>
  <description>Exclusive tactical breakdown.</description>
  <pubDate>%s</pubDate>
</item>
<item>
  <title>All Blacks dead link should not ingest as free</title>
  <link>%s/missing-404</link>
  <description>Missing article page.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, srv.URL, pubDate, srv.URL, pubDate, srv.URL, pubDate)

		case "/feed2.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Public Rugby Wire</title>
<item>
  <title>All Blacks beat Ireland at Eden Park in dramatic rugby test</title>
  <link>%s/cc-all-blacks</link>
  <description>All Blacks edged Ireland 24-21 at Eden Park with a late penalty.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, srv.URL, pubDate)

		case "/open-all-blacks":
			fmt.Fprint(w, `<html><body><article><p>New Zealand All Blacks edged Ireland 24-21 at Eden Park in a dramatic rugby union test match that went down to the final whistle.</p><p>Captain and forwards controlled possession during the closing ten minutes.</p></article></body></html>`)

		case "/cc-all-blacks":
			fmt.Fprint(w, `<html><body><article><p>The All Blacks claimed a 24-21 victory over Ireland at Eden Park in Auckland on Saturday night.</p><p>A late penalty sealed the win in front of a sold-out crowd.</p></article><footer><a rel="license" href="https://creativecommons.org/licenses/by/4.0/">CC BY 4.0</a></footer></body></html>`)

		case "/paywalled-analysis":
			fmt.Fprint(w, `<html><head><script type="application/ld+json">{"@type":"NewsArticle","isAccessibleForFree": false}</script></head><body><p>Subscribe to continue reading this exclusive story.</p></body></html>`)

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Storage.SQLitePath = ":memory:"
	cfg.Ingest.Concurrency = 0 // Verify Concurrency == 0 clamps safely instead of deadlocking.
	cfg.Sources = []config.SourceConfig{
		{Name: "Open Sport", URL: srv.URL + "/feed1.xml"},
		{Name: "Public Rugby Wire", URL: srv.URL + "/feed2.xml"},
	}
	cfg.Interests = []config.InterestConfig{
		{
			Name:     "Sports",
			Keywords: []string{"test match"},
			Weight:   1.0,
			Children: []config.InterestConfig{
				{
					Name:     "Rugby",
					Keywords: []string{"rugby"},
					Weight:   1.4,
					Children: []config.InterestConfig{
						{
							Name:     "NZ All Blacks",
							Keywords: []string{"all blacks", "eden park"},
							Weight:   2.0,
						},
					},
				},
			},
		},
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	if err := st.SeedFromConfig(context.Background(), cfg); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	pipe := pipeline.New(cfg, st)
	pipe.Fetcher.AllowPrivateNetworks = true // Explicit opt-in for local httptest server.

	stats, err := pipe.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("pipeline RunOnce: %v", err)
	}

	if stats.PaywalledSkip != 1 {
		t.Errorf("expected 1 paywalled article skipped, got %d", stats.PaywalledSkip)
	}
	if stats.FetchErrorSkip != 1 {
		t.Errorf("expected 1 dead 404 article skipped (not ingested as free), got %d", stats.FetchErrorSkip)
	}
	if stats.ArticlesIngest != 2 {
		t.Errorf("expected 2 free articles ingested, got %d", stats.ArticlesIngest)
	}
	if stats.StoriesBuilt != 1 {
		t.Errorf("expected 2 matching articles to deduplicate into 1 story, got %d", stats.StoriesBuilt)
	}

	ed, err := st.GetLatestEdition(context.Background())
	if err != nil || ed == nil || len(ed.Stories) != 1 {
		t.Fatalf("expected 1 story in latest edition, got ed=%+v err=%v", ed, err)
	}

	story := ed.Stories[0]
	if story.PrimaryTopic != "Sports > Rugby > NZ All Blacks" {
		t.Errorf("unexpected primary topic: %q", story.PrimaryTopic)
	}
	if len(story.Articles) != 2 {
		t.Fatalf("expected 2 clustered source articles, got %d", len(story.Articles))
	}

	// Verify open-licensed copy policy: CC-BY article has FullText stored, non-CC article does NOT.
	copyCount := 0
	for _, a := range story.Articles {
		if a.AllowCopy {
			copyCount++
			if a.FullText == "" {
				t.Errorf("expected FullText for CC-BY article %s", a.CanonicalURL)
			}
		} else if a.FullText != "" {
			t.Errorf("expected empty FullText for non-open-licensed article %s", a.CanonicalURL)
		}
	}
	if copyCount != 1 {
		t.Errorf("expected exactly 1 open-licensed copy article, got %d", copyCount)
	}

	// Verify Web UI renders edition, story detail, sources, interests, and healthz cleanly.
	webSrv, err := web.NewServer(cfg.Server.Title, st, pipe, context.Background(), nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	handler := webSrv.Handler()

	for _, path := range []string{"/", fmt.Sprintf("/stories/%d", story.ID), "/sources", "/interests", "/healthz"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s returned %d", path, rec.Code)
		}
		if path == "/" && !strings.Contains(rec.Body.String(), "Sports &gt; Rugby &gt; NZ All Blacks") {
			t.Errorf("expected topic heading on / page")
		}
	}
}

func TestPipelineCrossDayDeduplication(t *testing.T) {
	ctx := context.Background()
	day1 := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	day3 := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)

	type feedEntry struct {
		title string
		path  string
		desc  string
		pub   time.Time
		body  string
	}

	var feed1Items, feed2Items []feedEntry
	var srv *httptest.Server

	renderFeed := func(title string, items []feedEntry) string {
		var b strings.Builder
		fmt.Fprintf(&b, `<?xml version="1.0"?><rss version="2.0"><channel><title>%s</title>`, title)
		for _, it := range items {
			fmt.Fprintf(&b, `<item><title>%s</title><link>%s%s</link><description>%s</description><pubDate>%s</pubDate></item>`,
				it.title, srv.URL, it.path, it.desc, it.pub.Format(time.RFC1123Z))
		}
		b.WriteString(`</channel></rss>`)
		return b.String()
	}

	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed1.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprint(w, renderFeed("Feed One", feed1Items))
			return
		case "/feed2.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprint(w, renderFeed("Feed Two", feed2Items))
			return
		}
		for _, list := range [][]feedEntry{feed1Items, feed2Items} {
			for _, it := range list {
				if r.URL.Path == it.path {
					fmt.Fprintf(w, `<html><body><article><p>%s</p></article></body></html>`, it.body)
					return
				}
			}
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Storage.SQLitePath = ":memory:"
	cfg.Ingest.MaxArticleAgeHours = 48
	cfg.Sources = []config.SourceConfig{
		{Name: "Feed One", URL: srv.URL + "/feed1.xml"},
		{Name: "Feed Two", URL: srv.URL + "/feed2.xml"},
	}
	cfg.Interests = []config.InterestConfig{
		{
			Name:     "Sports",
			Keywords: []string{"rugby", "all blacks", "eden park"},
			Weight:   1.5,
		},
		{
			Name:     "Technology",
			Keywords: []string{"linux", "kernel", "sqlite", "wayland"},
			Weight:   1.5,
		},
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	if err := st.SeedFromConfig(ctx, cfg); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	currentTime := day1
	pipe := pipeline.New(cfg, st)
	pipe.Fetcher.AllowPrivateNetworks = true
	pipe.Now = func() time.Time { return currentTime }

	// --- Day 1: Story A (2 articles) + Story B (1 article) ---
	storyA1 := feedEntry{
		title: "All Blacks defeat Ireland at Eden Park in rugby thriller",
		path:  "/d1-ab-1",
		desc:  "New Zealand All Blacks held off Ireland 24-21 at Eden Park.",
		pub:   day1.Add(-2 * time.Hour),
		body:  "New Zealand All Blacks edged Ireland 24-21 at Eden Park in a dramatic rugby union match.",
	}
	storyA2 := feedEntry{
		title: "All Blacks beat Ireland at Eden Park in dramatic rugby test",
		path:  "/d1-ab-2",
		desc:  "All Blacks edged Ireland 24-21 at Eden Park with a late penalty.",
		pub:   day1.Add(-1 * time.Hour),
		body:  "The All Blacks claimed a 24-21 rugby victory over Ireland at Eden Park in Auckland.",
	}
	storyB1 := feedEntry{
		title: "Linux 6.19 kernel improves Wayland frame pacing",
		path:  "/d1-linux-1",
		desc:  "New DRM scheduling patches cut desktop Linux display latency.",
		pub:   day1.Add(-90 * time.Minute),
		body:  "Linux 6.19 kernel introduces DRM scheduling improvements that reduce Wayland frame pacing jitter.",
	}
	feed1Items = []feedEntry{storyA1, storyB1}
	feed2Items = []feedEntry{storyA2}

	stats1, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Day 1 RunOnce: %v", err)
	}
	if stats1.EditionDate != "2026-11-30" || stats1.StoriesBuilt != 2 {
		t.Fatalf("Day 1 expected 2 stories for 2026-11-30, got %+v", stats1)
	}

	// Same-day refresh (+6h) must NOT suppress Day 1's own stories.
	currentTime = day1.Add(6 * time.Hour)
	stats1Refresh, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Day 1 refresh RunOnce: %v", err)
	}
	if stats1Refresh.StoriesBuilt != 2 || stats1Refresh.PriorArticlesSkipped != 0 {
		t.Fatalf("same-day refresh should retain both stories without prior skips, got %+v", stats1Refresh)
	}

	// --- Day 2 (morning): Day 1 articles still within 48h + 1 straggler on Story B + 1 brand-new Story C ---
	currentTime = day2
	storyBStraggler := feedEntry{
		title: "Linux 6.19 kernel improves Wayland frame pacing on desktops",
		path:  "/d2-linux-straggler",
		desc:  "DRM scheduling patches in Linux 6.19 cut desktop Wayland display latency.",
		pub:   day2.Add(-2 * time.Hour),
		body:  "Linux 6.19 kernel DRM scheduling patches cut Wayland frame pacing latency on desktop systems.",
	}
	storyC := feedEntry{
		title: "SQLite adds faster WAL checkpoint concurrency mode",
		path:  "/d2-sqlite-new",
		desc:  "New SQLite release reduces lock contention during WAL checkpoints.",
		pub:   day2.Add(-1 * time.Hour),
		body:  "A fresh SQLite release improves WAL checkpoint concurrency for self-hosted web applications.",
	}
	feed1Items = []feedEntry{storyA1, storyB1, storyC}
	feed2Items = []feedEntry{storyA2, storyBStraggler}

	stats2a, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Day 2 morning RunOnce: %v", err)
	}
	if stats2a.EditionDate != "2026-12-01" {
		t.Fatalf("expected edition 2026-12-01, got %q", stats2a.EditionDate)
	}
	if stats2a.StoriesBuilt != 1 {
		t.Fatalf("expected only brand-new Story C on Day 2 morning, got %d stories (%+v)", stats2a.StoriesBuilt, stats2a)
	}
	if stats2a.PriorArticlesSkipped != 3 || stats2a.PriorStoriesSkipped != 1 {
		t.Errorf("expected 3 prior articles and 1 straggler story skipped, got %+v", stats2a)
	}

	ed2a, err := st.GetEdition(ctx, "2026-12-01")
	if err != nil || ed2a == nil || len(ed2a.Stories) != 1 {
		t.Fatalf("GetEdition(2026-12-01) unexpected: %+v err=%v", ed2a, err)
	}
	if !strings.Contains(ed2a.Stories[0].Title, "SQLite") || ed2a.Stories[0].IsUpdate {
		t.Errorf("expected non-update SQLite story, got %+v", ed2a.Stories[0])
	}

	// --- Day 2 (afternoon): 2 new corroborating follow-up articles arrive for Story A -> surfaces as Update ---
	currentTime = day2.Add(4 * time.Hour)
	storyAFollowUp1 := feedEntry{
		title: "All Blacks beat Ireland at Eden Park: injury update before rematch",
		path:  "/d2-ab-fu1",
		desc:  "All Blacks coaching staff confirm injury news after edging Ireland 24-21 at Eden Park.",
		pub:   day2.Add(2 * time.Hour),
		body:  "New Zealand All Blacks confirmed two players face fitness tests following the 24-21 rugby win over Ireland at Eden Park.",
	}
	storyAFollowUp2 := feedEntry{
		title: "All Blacks defeat Ireland at Eden Park: World Rugby citing review",
		path:  "/d2-ab-fu2",
		desc:  "World Rugby opens review after All Blacks 24-21 rugby thriller against Ireland at Eden Park.",
		pub:   day2.Add(3 * time.Hour),
		body:  "World Rugby disciplinary panel will review a late tackle from the All Blacks 24-21 victory over Ireland at Eden Park.",
	}
	feed1Items = []feedEntry{storyA1, storyB1, storyC, storyAFollowUp1}
	feed2Items = []feedEntry{storyA2, storyBStraggler, storyAFollowUp2}

	stats2b, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Day 2 afternoon RunOnce: %v", err)
	}
	if stats2b.StoriesBuilt != 2 || stats2b.UpdateStoriesBuilt != 1 {
		t.Fatalf("expected 2 stories (1 new + 1 update) on Day 2 afternoon, got %+v", stats2b)
	}

	ed2b, err := st.GetEdition(ctx, "2026-12-01")
	if err != nil || ed2b == nil || len(ed2b.Stories) != 2 {
		t.Fatalf("GetEdition(2026-12-01) after follow-ups unexpected: %+v err=%v", ed2b, err)
	}

	var updateStory *store.Story
	for i := range ed2b.Stories {
		if ed2b.Stories[i].IsUpdate {
			updateStory = &ed2b.Stories[i]
		}
	}
	if updateStory == nil {
		t.Fatalf("expected an Update story in Day 2 edition, got %+v", ed2b.Stories)
	}
	if updateStory.PreviousEditionDate != "2026-11-30" {
		t.Errorf("expected PreviousEditionDate=2026-11-30, got %q", updateStory.PreviousEditionDate)
	}
	if len(updateStory.Articles) != 2 {
		t.Fatalf("expected exactly 2 new follow-up articles in Update story, got %d", len(updateStory.Articles))
	}
	for _, art := range updateStory.Articles {
		if strings.HasSuffix(art.CanonicalURL, "/d1-ab-1") || strings.HasSuffix(art.CanonicalURL, "/d1-ab-2") {
			t.Errorf("Day 1 article %s reappeared in Day 2 Update story", art.CanonicalURL)
		}
	}

	// Verify Web UI renders the Update badge on / and follow-up edition link on /stories/{id}.
	webSrv, err := web.NewServer(cfg.Server.Title, st, pipe, ctx, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	handler := webSrv.Handler()

	recHome := httptest.NewRecorder()
	handler.ServeHTTP(recHome, httptest.NewRequest(http.MethodGet, "/", nil))
	if recHome.Code != http.StatusOK || !strings.Contains(recHome.Body.String(), `class="pill update-badge">Update</span>`) {
		t.Errorf("expected Update badge rendered on /, code=%d", recHome.Code)
	}

	recStory := httptest.NewRecorder()
	handler.ServeHTTP(recStory, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d", updateStory.ID), nil))
	if recStory.Code != http.StatusOK || !strings.Contains(recStory.Body.String(), `/editions/2026-11-30`) {
		t.Errorf("expected follow-up link to 2026-11-30 on story detail page, code=%d", recStory.Code)
	}

	// --- Day 3: No new articles -> Day 2's stories (including the Update) must NOT reappear ---
	currentTime = day3
	stats3, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Day 3 RunOnce: %v", err)
	}
	if stats3.StoriesBuilt != 0 {
		t.Fatalf("expected 0 stories on Day 3 when no new articles arrived, got %+v", stats3)
	}
}

func TestPipelineDisplacedStoryAndRevisedHashDeduplication(t *testing.T) {
	ctx := context.Background()
	day1 := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)

	type feedEntry struct {
		title string
		path  string
		desc  string
		pub   time.Time
		body  string
	}

	var feed1Items, feed2Items []feedEntry
	var srv *httptest.Server

	renderFeed := func(title string, items []feedEntry) string {
		var b strings.Builder
		fmt.Fprintf(&b, `<?xml version="1.0"?><rss version="2.0"><channel><title>%s</title>`, title)
		for _, it := range items {
			fmt.Fprintf(&b, `<item><title>%s</title><link>%s%s</link><description>%s</description><pubDate>%s</pubDate></item>`,
				it.title, srv.URL, it.path, it.desc, it.pub.Format(time.RFC1123Z))
		}
		b.WriteString(`</channel></rss>`)
		return b.String()
	}

	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed1.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprint(w, renderFeed("Feed One", feed1Items))
			return
		case "/feed2.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprint(w, renderFeed("Feed Two", feed2Items))
			return
		}
		for _, list := range [][]feedEntry{feed1Items, feed2Items} {
			for _, it := range list {
				if r.URL.Path == it.path {
					fmt.Fprintf(w, `<html><body><article><p>%s</p></article></body></html>`, it.body)
					return
				}
			}
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Storage.SQLitePath = ":memory:"
	cfg.Ingest.MaxArticleAgeHours = 48
	cfg.Edition.MaxStoriesPerDay = 1
	cfg.Sources = []config.SourceConfig{
		{Name: "Feed One", URL: srv.URL + "/feed1.xml"},
		{Name: "Feed Two", URL: srv.URL + "/feed2.xml"},
	}
	cfg.Interests = []config.InterestConfig{
		{
			Name:     "Sports",
			Keywords: []string{"rugby"},
			Weight:   1.0,
			Children: []config.InterestConfig{
				{Name: "NZ All Blacks", Keywords: []string{"all blacks", "eden park"}, Weight: 3.0},
			},
		},
		{
			Name:     "Technology",
			Keywords: []string{"linux", "kernel"},
			Weight:   1.0,
		},
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	if err := st.SeedFromConfig(ctx, cfg); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	currentTime := day1
	pipe := pipeline.New(cfg, st)
	pipe.Fetcher.AllowPrivateNetworks = true
	pipe.Now = func() time.Time { return currentTime }

	// Day 1 morning: Story A (lower score) occupies the single MaxStoriesPerDay=1 slot.
	storyA := feedEntry{
		title: "Linux 6.19 kernel improves desktop scheduler",
		path:  "/d1-story-a",
		desc:  "Linux kernel scheduler cuts latency.",
		pub:   day1.Add(-2 * time.Hour),
		body:  "Linux 6.19 kernel introduces scheduler refinements for interactive desktop workloads.",
	}
	feed1Items = []feedEntry{storyA}
	feed2Items = nil

	stats1a, err := pipe.RunOnce(ctx)
	if err != nil || stats1a.StoriesBuilt != 1 {
		t.Fatalf("Day 1 morning expected 1 story, got %+v err=%v", stats1a, err)
	}

	// Day 1 afternoon: Higher-scoring Story B (2 articles) displaces Story A in Day 1's snapshot.
	currentTime = day1.Add(4 * time.Hour)
	storyB1Orig := feedEntry{
		title: "All Blacks defeat Ireland at Eden Park in rugby thriller",
		path:  "/d1-story-b1",
		desc:  "All Blacks edged Ireland 24-21 at Eden Park.",
		pub:   day1.Add(2 * time.Hour),
		body:  "New Zealand All Blacks defeated Ireland 24-21 at Eden Park in a tense rugby match.",
	}
	storyB2Orig := feedEntry{
		title: "All Blacks beat Ireland at Eden Park in dramatic rugby test",
		path:  "/d1-story-b2",
		desc:  "All Blacks won 24-21 over Ireland at Eden Park.",
		pub:   day1.Add(3 * time.Hour),
		body:  "The All Blacks secured a 24-21 rugby win against Ireland at Eden Park in Auckland.",
	}
	feed1Items = []feedEntry{storyA, storyB1Orig}
	feed2Items = []feedEntry{storyB2Orig}

	stats1b, err := pipe.RunOnce(ctx)
	if err != nil || stats1b.StoriesBuilt != 1 {
		t.Fatalf("Day 1 afternoon expected 1 story (B displacing A), got %+v err=%v", stats1b, err)
	}

	// Day 2:
	// 1) Displaced Story A is still in the 48h window -> must NOT reappear.
	// 2) Story B's two original URLs are edited (changing articles.content_hash),
	//    while two new mirror URLs republish Day 1's exact original Story B text ->
	//    must NOT pass as 2 fresh articles and trigger a false Update!
	currentTime = day2
	storyB1Revised := storyB1Orig
	storyB1Revised.body += " Updated with final attendance figures."
	storyB2Revised := storyB2Orig
	storyB2Revised.body += " Updated with post-match press conference notes."

	storyB1Mirror := storyB1Orig
	storyB1Mirror.path = "/d2-mirror-b1"
	storyB1Mirror.pub = day2.Add(-1 * time.Hour)
	storyB2Mirror := storyB2Orig
	storyB2Mirror.path = "/d2-mirror-b2"
	storyB2Mirror.pub = day2.Add(-30 * time.Minute)

	feed1Items = []feedEntry{storyA, storyB1Revised, storyB1Mirror}
	feed2Items = []feedEntry{storyB2Revised, storyB2Mirror}

	stats2, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Day 2 RunOnce: %v", err)
	}
	if stats2.StoriesBuilt != 0 {
		ed2, _ := st.GetEdition(ctx, "2026-12-01")
		t.Fatalf("expected displaced Story A and mirrors of revised Story B to be deduplicated (0 stories), got %+v ed=%+v", stats2, ed2)
	}
}
