package pipeline_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/pipeline"
	"github.com/jcucci/openlede/internal/store"
	"github.com/jcucci/openlede/internal/summarize"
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

type countingSummarizer struct {
	provider string
	calls    int
	fail     bool
}

func (c *countingSummarizer) Name() string { return c.provider }

func (c *countingSummarizer) Summarize(_ context.Context, _ string, articles []store.Article) (summarize.Summary, error) {
	c.calls++
	if c.fail {
		return summarize.Summary{}, errors.New("simulated llm outage")
	}
	lead := articles[0]
	return summarize.Summary{
		Title:    fmt.Sprintf("[%s #%d] %s", c.provider, c.calls, lead.Title),
		Brief:    fmt.Sprintf("Brief from %s (%d sources)", c.provider, len(articles)),
		Detailed: fmt.Sprintf("Detailed summary from %s covering %d sources.", c.provider, len(articles)),
		Provider: c.provider,
	}, nil
}

func TestPipelinePermalinkStabilityAndSummaryCache(t *testing.T) {
	ctx := context.Background()
	baseDay := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)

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
	cfg.Sources = []config.SourceConfig{
		{Name: "Feed One", URL: srv.URL + "/feed1.xml"},
		{Name: "Feed Two", URL: srv.URL + "/feed2.xml"},
	}
	cfg.Interests = []config.InterestConfig{
		{Name: "Sports", Keywords: []string{"rugby", "all blacks", "eden park"}, Weight: 2.0},
		{Name: "Technology", Keywords: []string{"linux", "kernel", "wayland"}, Weight: 1.5},
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	if err := st.SeedFromConfig(ctx, cfg); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	currentTime := baseDay
	stubLLM := &countingSummarizer{provider: "fake:model-a"}
	pipe := pipeline.New(cfg, st)
	pipe.Fetcher.AllowPrivateNetworks = true
	pipe.Now = func() time.Time { return currentTime }
	pipe.Summarizer = stubLLM

	webSrv, err := web.NewServer(cfg.Server.Title, st, pipe, ctx, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	handler := webSrv.Handler()

	assertStory200 := func(storyID int64) string {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/stories/%d", storyID), nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /stories/%d returned %d, want 200", storyID, rec.Code)
		}
		return rec.Body.String()
	}

	findStoryByTopic := func(ed *store.Edition, topic string) store.Story {
		t.Helper()
		for _, s := range ed.Stories {
			if s.PrimaryTopic == topic {
				return s
			}
		}
		t.Fatalf("story with topic %q not found in edition %+v", topic, ed.Stories)
		return store.Story{}
	}

	// --- Run 1: build 2 stories with 2 LLM calls ---
	rugby1 := feedEntry{
		title: "All Blacks defeat Ireland at Eden Park in rugby thriller",
		path:  "/rugby-1",
		desc:  "New Zealand All Blacks held off Ireland 24-21 at Eden Park.",
		pub:   baseDay.Add(-2 * time.Hour),
		body:  "New Zealand All Blacks edged Ireland 24-21 at Eden Park in a tense rugby test.",
	}
	linux1 := feedEntry{
		title: "Linux 6.19 kernel improves Wayland frame pacing",
		path:  "/linux-1",
		desc:  "DRM scheduling patches cut Wayland desktop latency.",
		pub:   baseDay.Add(-90 * time.Minute),
		body:  "Linux 6.19 kernel introduces DRM scheduling improvements for Wayland desktops.",
	}
	feed1Items = []feedEntry{rugby1, linux1}
	feed2Items = nil

	stats1, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Run 1: %v", err)
	}
	if stats1.StoriesBuilt != 2 || stats1.SummariesReused != 0 || stubLLM.calls != 2 {
		t.Fatalf("Run 1 unexpected stats=%+v calls=%d", stats1, stubLLM.calls)
	}

	ed1, err := st.GetEdition(ctx, "2026-12-02")
	if err != nil || ed1 == nil || len(ed1.Stories) != 2 {
		t.Fatalf("GetEdition after Run 1 failed: ed=%+v err=%v", ed1, err)
	}
	rugbyStory1 := findStoryByTopic(ed1, "Sports")
	linuxStory1 := findStoryByTopic(ed1, "Technology")
	rugbyID := rugbyStory1.ID
	linuxID := linuxStory1.ID
	assertStory200(rugbyID)
	assertStory200(linuxID)

	// --- Run 2: unchanged same-day refresh -> 100% cache hit, 0 LLM calls, identical permalinks ---
	currentTime = baseDay.Add(2 * time.Hour)
	stats2, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Run 2: %v", err)
	}
	if stats2.StoriesBuilt != 2 || stats2.SummariesReused != 2 || stubLLM.calls != 2 {
		t.Fatalf("Run 2 expected 2 cached summaries and 0 new LLM calls, got stats=%+v calls=%d", stats2, stubLLM.calls)
	}
	ed2, err := st.GetEdition(ctx, "2026-12-02")
	if err != nil || ed2 == nil {
		t.Fatalf("GetEdition after Run 2 failed: %v", err)
	}
	rugbyStory2 := findStoryByTopic(ed2, "Sports")
	linuxStory2 := findStoryByTopic(ed2, "Technology")
	if rugbyStory2.ID != rugbyID || linuxStory2.ID != linuxID {
		t.Fatalf("Run 2 broke permalinks: rugby %d->%d, linux %d->%d", rugbyID, rugbyStory2.ID, linuxID, linuxStory2.ID)
	}
	if rugbyStory2.Title != rugbyStory1.Title || linuxStory2.Title != linuxStory1.Title {
		t.Errorf("Run 2 expected cached titles reused, got %q / %q", rugbyStory2.Title, linuxStory2.Title)
	}
	assertStory200(rugbyID)
	assertStory200(linuxID)

	// --- Run 3: corroborating article joins Sports cluster -> Sports re-summarizes (keeping ID), Technology hits cache ---
	currentTime = baseDay.Add(4 * time.Hour)
	rugby2 := feedEntry{
		title: "All Blacks beat Ireland at Eden Park in dramatic rugby test",
		path:  "/rugby-2",
		desc:  "All Blacks edged Ireland 24-21 at Eden Park with a late penalty.",
		pub:   baseDay.Add(3 * time.Hour),
		body:  "The All Blacks claimed a 24-21 rugby victory over Ireland at Eden Park in Auckland.",
	}
	feed2Items = []feedEntry{rugby2}

	stats3, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Run 3: %v", err)
	}
	if stats3.StoriesBuilt != 2 || stats3.SummariesReused != 1 || stubLLM.calls != 3 {
		t.Fatalf("Run 3 expected 1 cache hit and 1 new LLM call (total 3), got stats=%+v calls=%d", stats3, stubLLM.calls)
	}
	ed3, err := st.GetEdition(ctx, "2026-12-02")
	if err != nil || ed3 == nil {
		t.Fatalf("GetEdition after Run 3 failed: %v", err)
	}
	rugbyStory3 := findStoryByTopic(ed3, "Sports")
	linuxStory3 := findStoryByTopic(ed3, "Technology")
	if rugbyStory3.ID != rugbyID || linuxStory3.ID != linuxID {
		t.Fatalf("Run 3 broke permalinks on growing cluster: rugby %d->%d, linux %d->%d", rugbyID, rugbyStory3.ID, linuxID, linuxStory3.ID)
	}
	if len(rugbyStory3.Articles) != 2 || !strings.Contains(rugbyStory3.BriefSummary, "2 sources") {
		t.Errorf("Run 3 expected Sports story re-summarized with 2 sources, got articles=%d brief=%q", len(rugbyStory3.Articles), rugbyStory3.BriefSummary)
	}
	assertStory200(rugbyID)
	assertStory200(linuxID)

	// --- Run 4: Technology article content revised -> Technology invalidates, Sports hits cache, IDs preserved ---
	currentTime = baseDay.Add(5 * time.Hour)
	linux1Revised := linux1
	linux1Revised.body += " Benchmarks show a 30% reduction in p99 frame latency on AMD and Intel GPUs."
	feed1Items = []feedEntry{rugby1, linux1Revised}

	stats4, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Run 4: %v", err)
	}
	if stats4.StoriesBuilt != 2 || stats4.SummariesReused != 1 || stubLLM.calls != 4 {
		t.Fatalf("Run 4 expected 1 cache hit and 1 re-summary (total 4), got stats=%+v calls=%d", stats4, stubLLM.calls)
	}
	ed4, err := st.GetEdition(ctx, "2026-12-02")
	if err != nil || ed4 == nil {
		t.Fatalf("GetEdition after Run 4 failed: %v", err)
	}
	if findStoryByTopic(ed4, "Sports").ID != rugbyID || findStoryByTopic(ed4, "Technology").ID != linuxID {
		t.Fatalf("Run 4 broke permalinks on article revision")
	}

	// --- Run 5: provider/model switch -> both clusters invalidate & re-summarize, IDs preserved ---
	currentTime = baseDay.Add(6 * time.Hour)
	modelB := &countingSummarizer{provider: "fake:model-b"}
	pipe.Summarizer = modelB

	stats5, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Run 5: %v", err)
	}
	if stats5.StoriesBuilt != 2 || stats5.SummariesReused != 0 || modelB.calls != 2 {
		t.Fatalf("Run 5 expected 0 cache hits and 2 model-b calls, got stats=%+v calls=%d", stats5, modelB.calls)
	}
	ed5, err := st.GetEdition(ctx, "2026-12-02")
	if err != nil || ed5 == nil {
		t.Fatalf("GetEdition after Run 5 failed: %v", err)
	}
	if findStoryByTopic(ed5, "Sports").ID != rugbyID || findStoryByTopic(ed5, "Technology").ID != linuxID {
		t.Fatalf("Run 5 broke permalinks on model switch")
	}
	if findStoryByTopic(ed5, "Sports").Provider != "fake:model-b" {
		t.Errorf("expected provider updated to fake:model-b, got %q", findStoryByTopic(ed5, "Sports").Provider)
	}

	// --- Run 6: FallbackSummarizer outage -> falls back to extractive; next refresh upgrades when LLM recovers ---
	currentTime = baseDay.Add(7 * time.Hour)
	primaryC := &countingSummarizer{provider: "fake:model-c", fail: true}
	pipe.Summarizer = &summarize.FallbackSummarizer{
		Primary:  primaryC,
		Fallback: &summarize.ExtractiveSummarizer{},
	}

	stats6a, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Run 6a: %v", err)
	}
	if stats6a.StoriesBuilt != 2 || stats6a.SummariesReused != 0 || primaryC.calls != 2 {
		t.Fatalf("Run 6a expected 2 primary attempts before fallback, got stats=%+v calls=%d", stats6a, primaryC.calls)
	}
	ed6a, err := st.GetEdition(ctx, "2026-12-02")
	if err != nil || ed6a == nil {
		t.Fatalf("GetEdition after Run 6a failed: %v", err)
	}
	if findStoryByTopic(ed6a, "Sports").Provider != "extractive" {
		t.Fatalf("Run 6a expected extractive fallback saved, got %q", findStoryByTopic(ed6a, "Sports").Provider)
	}

	// Primary recovers -> must NOT stay stuck on cached extractive fallback; upgrades in place with same IDs.
	currentTime = baseDay.Add(8 * time.Hour)
	primaryC.fail = false
	stats6b, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Run 6b: %v", err)
	}
	if stats6b.StoriesBuilt != 2 || stats6b.SummariesReused != 0 || primaryC.calls != 4 {
		t.Fatalf("Run 6b expected fallback summaries upgraded via primary (total 4 attempts), got stats=%+v calls=%d", stats6b, primaryC.calls)
	}
	ed6b, err := st.GetEdition(ctx, "2026-12-02")
	if err != nil || ed6b == nil {
		t.Fatalf("GetEdition after Run 6b failed: %v", err)
	}
	if findStoryByTopic(ed6b, "Sports").ID != rugbyID || findStoryByTopic(ed6b, "Technology").ID != linuxID {
		t.Fatalf("Run 6b broke permalinks during fallback recovery")
	}
	if findStoryByTopic(ed6b, "Sports").Provider != "fake:model-c" {
		t.Errorf("Run 6b expected provider upgraded to fake:model-c, got %q", findStoryByTopic(ed6b, "Sports").Provider)
	}

	// Subsequent unchanged refresh -> now hits cache under FallbackSummarizer with 0 new primary calls!
	currentTime = baseDay.Add(9 * time.Hour)
	stats6c, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Run 6c: %v", err)
	}
	if stats6c.StoriesBuilt != 2 || stats6c.SummariesReused != 2 || primaryC.calls != 4 {
		t.Fatalf("Run 6c expected 2 cache hits and 0 new primary calls, got stats=%+v calls=%d", stats6c, primaryC.calls)
	}
	assertStory200(rugbyID)
	assertStory200(linuxID)
}

func TestPipelinePersistsLastRunStatsAndClearsRunningFlag(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 3, 7, 15, 0, 0, time.UTC)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>OK Feed</title>
<item>
  <title>Linux kernel releases stability update</title>
  <link>%s/linux-post</link>
  <description>Linux kernel maintenance update ships bug fixes.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, srv.URL, now.Add(-time.Hour).Format(time.RFC1123Z))
		case "/linux-post":
			fmt.Fprint(w, `<html><body><article><p>Linux kernel maintenance release improves stability for self-hosted servers.</p></article></body></html>`)
		case "/broken.xml":
			http.Error(w, "upstream error", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Storage.SQLitePath = ":memory:"
	cfg.Sources = []config.SourceConfig{
		{Name: "OK Feed", URL: srv.URL + "/ok.xml"},
		{Name: "Broken Feed", URL: srv.URL + "/broken.xml"},
	}
	cfg.Interests = []config.InterestConfig{
		{Name: "Technology", Keywords: []string{"linux", "kernel"}, Weight: 1.5},
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SeedFromConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}

	pipe := pipeline.New(cfg, st)
	pipe.Fetcher.AllowPrivateNetworks = true
	pipe.Now = func() time.Time { return now }

	stats, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if stats.StoriesBuilt != 1 || stats.SourcesFetched != 1 || stats.SourcesFailed != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	lastRun, err := st.GetLastRunStats(ctx)
	if err != nil || lastRun == nil {
		t.Fatalf("expected persisted LastRunStats, got (%+v, %v)", lastRun, err)
	}
	if !lastRun.CompletedAt.Equal(now) || lastRun.EditionDate != "2026-12-03" ||
		lastRun.StoriesBuilt != 1 || lastRun.SourcesOK != 1 || lastRun.SourcesFailed != 1 || lastRun.Error != "" {
		t.Errorf("unexpected persisted LastRunStats: %+v", lastRun)
	}

	// Running refresh flag must be cleared after RunOnce finishes.
	req, err := st.GetRefreshRequest(ctx)
	if err != nil || req != nil {
		t.Errorf("expected refresh_requested cleared after RunOnce, got (%+v, %v)", req, err)
	}
}

func TestRunIfTriggeredDoesNotClaimWhileBusy(t *testing.T) {
	ctx := context.Background()
	startedFetch := make(chan struct{})
	releaseFetch := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case startedFetch <- struct{}{}:
		default:
		}
		<-releaseFetch
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Slow Feed</title></channel></rss>`)
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Storage.SQLitePath = ":memory:"
	cfg.Sources = []config.SourceConfig{{Name: "Slow Feed", URL: srv.URL + "/feed.xml"}}
	cfg.Interests = []config.InterestConfig{{Name: "Tech", Keywords: []string{"linux"}}}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SeedFromConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}

	pipe := pipeline.New(cfg, st)
	pipe.Fetcher.AllowPrivateNetworks = true

	runDone := make(chan error, 1)
	go func() {
		_, err := pipe.RunOnce(ctx)
		runDone <- err
	}()

	// Wait until RunOnce is actively holding the pipeline lock.
	<-startedFetch

	// While busy, RunIfTriggered must NOT invoke shouldRun (preventing premature claim / stuck running flag).
	called := false
	_, ran, err := pipe.RunIfTriggered(ctx, func(context.Context) (bool, error) {
		called = true
		return true, nil
	})
	if err != nil || ran || called {
		close(releaseFetch)
		<-runDone
		t.Fatalf("expected RunIfTriggered to skip while busy without calling shouldRun, got ran=%v called=%v err=%v", ran, called, err)
	}

	close(releaseFetch)
	if err := <-runDone; err != nil {
		t.Fatalf("first RunOnce failed: %v", err)
	}

	// Once idle, a queued refresh request is claimed and executed cleanly under the lock.
	if _, queued, err := st.RequestRefresh(ctx); err != nil || !queued {
		t.Fatalf("RequestRefresh: queued=%v err=%v", queued, err)
	}
	_, ran, err = pipe.RunIfTriggered(ctx, st.ClaimRefreshRequest)
	if err != nil || !ran {
		t.Fatalf("expected RunIfTriggered to claim and execute once idle, got ran=%v err=%v", ran, err)
	}
	if req, err := st.GetRefreshRequest(ctx); err != nil || req != nil {
		t.Errorf("expected refresh_requested cleared after RunIfTriggered, got (%+v, %v)", req, err)
	}
}

func TestPipelinePausedParentSuppressesChildMatchingAndRenameApplies(t *testing.T) {
	ctx := context.Background()
	pubDate := time.Now().UTC().Format(time.RFC1123Z)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Open Sport</title>
<item>
  <title>All Blacks prepare for Eden Park test match</title>
  <link>%s/all-blacks</link>
  <description>New Zealand All Blacks train in Auckland ahead of Saturday rugby test.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, srv.URL, pubDate)
		case "/all-blacks":
			fmt.Fprint(w, `<html><body><article><p>New Zealand All Blacks held a sharp rugby training session at Eden Park ahead of Saturday's test match.</p></article></body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Storage.SQLitePath = ":memory:"
	cfg.Sources = []config.SourceConfig{{Name: "Open Sport", URL: srv.URL + "/feed.xml"}}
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
						{Name: "NZ All Blacks", Keywords: []string{"all blacks", "eden park"}, Weight: 2.0},
					},
				},
			},
		},
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SeedFromConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}

	pipe := pipeline.New(cfg, st)
	pipe.Fetcher.AllowPrivateNetworks = true

	// Pass 1: active hierarchy matches leaf topic.
	stats, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("pass 1 RunOnce: %v", err)
	}
	if stats.StoriesBuilt != 1 {
		t.Fatalf("expected 1 story on active hierarchy, got %d", stats.StoriesBuilt)
	}

	flat, err := st.ListInterestsFlat(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	var sportsID int64
	for _, it := range flat {
		if it.Path == "Sports" {
			sportsID = it.ID
			break
		}
	}
	if sportsID == 0 {
		t.Fatalf("Sports interest not found in %+v", flat)
	}

	// Pass 2: pause parent Sports -> child NZ All Blacks is suppressed and does NOT fall back to General.
	if found, err := st.SetInterestEnabled(ctx, sportsID, false); err != nil || !found {
		t.Fatalf("SetInterestEnabled(false): found=%v err=%v", found, err)
	}
	stats, err = pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("pass 2 RunOnce: %v", err)
	}
	if stats.StoriesBuilt != 0 {
		t.Fatalf("expected 0 stories when root parent is paused, got %d", stats.StoriesBuilt)
	}

	// Pass 3: re-enable and rename parent Sports -> Athletics -> story resurfaces under updated descendant path.
	if found, err := st.SetInterestEnabled(ctx, sportsID, true); err != nil || !found {
		t.Fatalf("SetInterestEnabled(true): found=%v err=%v", found, err)
	}
	if err := st.UpdateInterest(ctx, sportsID, "Athletics", []string{"test match"}, nil, 1.0); err != nil {
		t.Fatalf("UpdateInterest rename: %v", err)
	}
	stats, err = pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("pass 3 RunOnce: %v", err)
	}
	if stats.StoriesBuilt != 1 {
		t.Fatalf("expected 1 story after re-enabling and renaming parent, got %d", stats.StoriesBuilt)
	}
	ed, err := st.GetLatestEdition(ctx)
	if err != nil || ed == nil || len(ed.Stories) != 1 {
		t.Fatalf("GetLatestEdition: ed=%+v err=%v", ed, err)
	}
	if ed.Stories[0].PrimaryTopic != "Athletics > Rugby > NZ All Blacks" {
		t.Errorf("expected renamed primary topic %q, got %q", "Athletics > Rugby > NZ All Blacks", ed.Stories[0].PrimaryTopic)
	}
}
