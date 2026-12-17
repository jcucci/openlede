package pipeline_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/pipeline"
	"github.com/jcucci/openlede/internal/rank"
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

func TestRunOnceWaitsForIdleRunIfTriggeredPoll(t *testing.T) {
	ctx := context.Background()
	var holdFetch atomic.Bool
	releaseFetch := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if holdFetch.Load() {
			<-releaseFetch
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Fast Feed</title></channel></rss>`)
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Storage.SQLitePath = ":memory:"
	cfg.Sources = []config.SourceConfig{{Name: "Fast Feed", URL: srv.URL + "/feed.xml"}}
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

	// Case 1: RunIfTriggered is mid-poll and finds no work (returns false).
	// A concurrent RunOnce must wait for the brief poll rather than failing with ErrAlreadyRunning.
	inPoll := make(chan struct{})
	releasePoll := make(chan struct{})
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		_, ran, pollErr := pipe.RunIfTriggered(ctx, func(context.Context) (bool, error) {
			close(inPoll)
			<-releasePoll
			return false, nil
		})
		if pollErr != nil || ran {
			t.Errorf("idle RunIfTriggered returned ran=%v err=%v", ran, pollErr)
		}
	}()

	<-inPoll

	type runResult struct {
		stats pipeline.RunStats
		err   error
	}
	runCh := make(chan runResult, 1)
	go func() {
		stats, runErr := pipe.RunOnce(ctx)
		runCh <- runResult{stats: stats, err: runErr}
	}()

	// Give RunOnce time to block on p.mu while shouldRun is still executing.
	select {
	case res := <-runCh:
		close(releasePoll)
		<-pollDone
		t.Fatalf("RunOnce returned early while idle poll was in progress: stats=%+v err=%v", res.stats, res.err)
	case <-time.After(25 * time.Millisecond):
	}

	close(releasePoll)
	<-pollDone

	res := <-runCh
	if res.err != nil {
		t.Fatalf("RunOnce after idle poll failed: %v", res.err)
	}
	if res.stats.SourcesFetched != 1 {
		t.Fatalf("expected SourcesFetched=1, got %d", res.stats.SourcesFetched)
	}

	// Case 2: RunIfTriggered is mid-poll and DOES claim work (returns true).
	// A concurrent RunOnce must return ErrAlreadyRunning once the claim succeeds.
	holdFetch.Store(true)
	inClaim := make(chan struct{})
	releaseClaim := make(chan struct{})
	claimDone := make(chan error, 1)
	go func() {
		_, ran, claimErr := pipe.RunIfTriggered(ctx, func(context.Context) (bool, error) {
			close(inClaim)
			<-releaseClaim
			return true, nil
		})
		if !ran && claimErr == nil {
			claimErr = errors.New("expected RunIfTriggered to run when shouldRun returned true")
		}
		claimDone <- claimErr
	}()

	<-inClaim

	busyCh := make(chan error, 1)
	go func() {
		_, runErr := pipe.RunOnce(ctx)
		busyCh <- runErr
	}()

	time.Sleep(25 * time.Millisecond)
	close(releaseClaim)

	runErr := <-busyCh
	close(releaseFetch)
	if !errors.Is(runErr, pipeline.ErrAlreadyRunning) {
		<-claimDone
		t.Fatalf("expected ErrAlreadyRunning when poll claimed a run, got %v", runErr)
	}
	if claimErr := <-claimDone; claimErr != nil {
		t.Fatalf("claimed RunIfTriggered failed: %v", claimErr)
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
	if err := st.UpdateInterest(ctx, sportsID, "Athletics", []string{"test match"}, nil, 1.0, 0); err != nil {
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

func TestPipelineConditionalGetAndExponentialBackoff(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)

	const (
		healthyETag = `"healthy-etag-1"`
		healthyLM   = "Fri, 04 Dec 2026 07:30:00 GMT"
	)

	var (
		mu                 sync.Mutex
		healthyFeedHits    int
		healthy304Count    int
		healthyArticleHits int
		flakyFeedHits      int
		flakyMode          = "403"
		srv                *httptest.Server
	)

	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		mode := flakyMode
		curNow := now
		mu.Unlock()

		switch r.URL.Path {
		case "/healthy.xml":
			mu.Lock()
			healthyFeedHits++
			mu.Unlock()
			if r.Header.Get("If-None-Match") == healthyETag && r.Header.Get("If-Modified-Since") == healthyLM {
				mu.Lock()
				healthy304Count++
				mu.Unlock()
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/rss+xml")
			w.Header().Set("ETag", healthyETag)
			w.Header().Set("Last-Modified", healthyLM)
			fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Healthy Wire</title>
<item>
  <title>Linux kernel improves SQLite I/O performance</title>
  <link>%s/healthy-article</link>
  <description>Benchmark results show lower latency for SQLite workloads on Linux.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, srv.URL, curNow.Add(-30*time.Minute).Format(time.RFC1123Z))

		case "/healthy-article":
			mu.Lock()
			healthyArticleHits++
			mu.Unlock()
			fmt.Fprint(w, `<html><body><article><p>New Linux kernel optimizations reduce SQLite write latency across NVMe storage devices.</p></article></body></html>`)

		case "/flaky.xml":
			mu.Lock()
			flakyFeedHits++
			mu.Unlock()
			switch mode {
			case "403":
				http.Error(w, "forbidden", http.StatusForbidden)
			case "malformed":
				w.Header().Set("Content-Type", "application/rss+xml")
				fmt.Fprint(w, `<html><body>not xml feed</body></html>`)
			case "500":
				http.Error(w, "upstream down", http.StatusInternalServerError)
			case "ok":
				w.Header().Set("Content-Type", "application/rss+xml")
				w.Header().Set("ETag", `"flaky-recovered"`)
				fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Flaky Wire</title>
<item>
  <title>Wayland compositor release adds HDR support on Linux</title>
  <link>%s/flaky-article</link>
  <description>The latest Wayland compositor release brings HDR output to Linux desktops.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, srv.URL, curNow.Add(-15*time.Minute).Format(time.RFC1123Z))
			}

		case "/flaky-article":
			fmt.Fprint(w, `<html><body><article><p>Wayland desktop compositors on Linux now ship improved HDR tone mapping.</p></article></body></html>`)

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Storage.SQLitePath = ":memory:"
	cfg.Sources = []config.SourceConfig{
		{Name: "Healthy Wire", URL: srv.URL + "/healthy.xml"},
		{Name: "Flaky Wire", URL: srv.URL + "/flaky.xml"},
	}
	cfg.Interests = []config.InterestConfig{
		{Name: "Technology", Keywords: []string{"linux", "sqlite", "wayland"}, Weight: 1.5},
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

	findSource := func(name string) store.Source {
		t.Helper()
		srcs, err := st.ListSources(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range srcs {
			if s.Name == name {
				return s
			}
		}
		t.Fatalf("source %q not found", name)
		return store.Source{}
	}

	// Run 1 (T0): healthy succeeds (200) and stores ETag/Last-Modified; flaky fails #1 (403 -> warning, 30m backoff).
	stats1, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if stats1.SourcesFetched != 1 || stats1.SourcesNotModified != 0 || stats1.SourcesFailed != 1 || stats1.SourcesBackedOff != 0 {
		t.Fatalf("unexpected run 1 stats: %+v", stats1)
	}
	if healthyArticleHits != 1 || flakyFeedHits != 1 {
		t.Fatalf("run 1 hits: healthyArticle=%d flakyFeed=%d", healthyArticleHits, flakyFeedHits)
	}
	healthySrc := findSource("Healthy Wire")
	if healthySrc.HealthStatus() != store.SourceHealthHealthy || healthySrc.ETag != healthyETag || healthySrc.LastModified != healthyLM {
		t.Errorf("unexpected healthy source state after run 1: %+v", healthySrc)
	}
	flakySrc := findSource("Flaky Wire")
	if flakySrc.HealthStatus() != store.SourceHealthWarning || flakySrc.ConsecutiveFailures != 1 || !strings.Contains(flakySrc.LastError, "http 403") {
		t.Errorf("unexpected flaky source state after run 1: %+v", flakySrc)
	}
	if flakySrc.NextRetryAt == nil || !flakySrc.NextRetryAt.Equal(now.Add(30*time.Minute)) {
		t.Errorf("expected 30m backoff after failure #1, got %v", flakySrc.NextRetryAt)
	}

	// Run 2 (T0 + 10m): healthy receives 304 Not Modified (no article re-fetch); flaky is skipped in backoff (zero hits!).
	now = now.Add(10 * time.Minute)
	stats2, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if stats2.SourcesFetched != 1 || stats2.SourcesNotModified != 1 || stats2.SourcesBackedOff != 1 || stats2.SourcesFailed != 0 {
		t.Fatalf("unexpected run 2 stats: %+v", stats2)
	}
	if healthy304Count != 1 || healthyArticleHits != 1 {
		t.Errorf("expected 304 bandwidth savings (no article re-fetch): 304s=%d articleHits=%d", healthy304Count, healthyArticleHits)
	}
	if flakyFeedHits != 1 {
		t.Errorf("backed-off failing feed must not be contacted during backoff, got %d hits", flakyFeedHits)
	}
	if stats2.StoriesBuilt != 1 {
		t.Errorf("expected existing story preserved on 304 run, got %d", stats2.StoriesBuilt)
	}

	// Run 3 (T0 + 35m): backoff expired; flaky returns malformed XML -> failure #2 (1h backoff).
	now = now.Add(25 * time.Minute)
	flakyMode = "malformed"
	stats3, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("run 3: %v", err)
	}
	if stats3.SourcesFailed != 1 || flakyFeedHits != 2 {
		t.Fatalf("run 3: stats=%+v flakyFeedHits=%d", stats3, flakyFeedHits)
	}
	flakySrc = findSource("Flaky Wire")
	if flakySrc.HealthStatus() != store.SourceHealthWarning || flakySrc.ConsecutiveFailures != 2 || !strings.Contains(flakySrc.LastError, "parse feed") {
		t.Errorf("unexpected flaky state after malformed XML: %+v", flakySrc)
	}
	if flakySrc.NextRetryAt == nil || !flakySrc.NextRetryAt.Equal(now.Add(1*time.Hour)) {
		t.Errorf("expected 1h backoff after failure #2, got %v", flakySrc.NextRetryAt)
	}

	// Run 4 (after 1h backoff): failure #3 -> failing status (2h backoff).
	now = now.Add(65 * time.Minute)
	flakyMode = "500"
	if _, err := pipe.RunOnce(ctx); err != nil {
		t.Fatalf("run 4: %v", err)
	}
	flakySrc = findSource("Flaky Wire")
	if flakySrc.HealthStatus() != store.SourceHealthFailing || flakySrc.ConsecutiveFailures != 3 {
		t.Errorf("expected failing state after 3 failures: %+v", flakySrc)
	}
	if flakySrc.NextRetryAt == nil || !flakySrc.NextRetryAt.Equal(now.Add(2*time.Hour)) {
		t.Errorf("expected 2h backoff after failure #3, got %v", flakySrc.NextRetryAt)
	}

	// Run 5 (manual backoff reset + feed recovers): flaky is fetched immediately, resets to healthy, and ingests its story.
	now = now.Add(5 * time.Minute) // still well inside the 2h backoff window
	flakyMode = "ok"
	if err := st.ResetSourceBackoff(ctx, flakySrc.ID); err != nil {
		t.Fatalf("ResetSourceBackoff: %v", err)
	}
	stats5, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("run 5: %v", err)
	}
	if stats5.SourcesFetched != 2 || stats5.SourcesFailed != 0 || stats5.SourcesBackedOff != 0 {
		t.Fatalf("unexpected run 5 recovery stats: %+v", stats5)
	}
	flakySrc = findSource("Flaky Wire")
	if flakySrc.HealthStatus() != store.SourceHealthHealthy || flakySrc.ConsecutiveFailures != 0 || flakySrc.LastError != "" || flakySrc.NextRetryAt != nil {
		t.Errorf("expected full recovery on flaky source: %+v", flakySrc)
	}
	if flakySrc.ETag != `"flaky-recovered"` {
		t.Errorf("expected recovered ETag persisted, got %q", flakySrc.ETag)
	}
	if stats5.StoriesBuilt != 2 {
		t.Errorf("expected both healthy and recovered stories in edition, got %d", stats5.StoriesBuilt)
	}
}

func TestPipelineBackedOffTimeoutFeedDoesNotSlowHealthyFeeds(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)

	var slowHits atomic.Int32
	releaseSlow := make(chan struct{})
	defer close(releaseSlow)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow.xml":
			slowHits.Add(1)
			select {
			case <-releaseSlow:
			case <-r.Context().Done():
			}
		case "/fast.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Fast</title></channel></rss>`)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Storage.SQLitePath = ":memory:"
	cfg.Ingest.Concurrency = 1 // Single worker: a hanging feed would block healthy feeds if not backed off.
	cfg.Ingest.TimeoutSeconds = 1
	cfg.Sources = []config.SourceConfig{
		{Name: "Slow Feed", URL: srv.URL + "/slow.xml"},
		{Name: "Fast Feed", URL: srv.URL + "/fast.xml"},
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
	pipe.Fetcher.Client.Timeout = 120 * time.Millisecond
	pipe.Now = func() time.Time { return now }

	// Run 1: slow feed times out and enters backoff; fast feed still succeeds.
	stats1, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if stats1.SourcesFetched != 1 || stats1.SourcesFailed != 1 || slowHits.Load() != 1 {
		t.Fatalf("run 1: stats=%+v slowHits=%d", stats1, slowHits.Load())
	}

	// Run 2 (5m later): slow feed is skipped before acquiring the single worker, so run completes rapidly!
	now = now.Add(5 * time.Minute)
	start := time.Now()
	stats2, err := pipe.RunOnce(ctx)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if stats2.SourcesFetched != 1 || stats2.SourcesBackedOff != 1 || stats2.SourcesFailed != 0 {
		t.Fatalf("run 2: unexpected stats %+v", stats2)
	}
	if slowHits.Load() != 1 {
		t.Errorf("expected slow feed skipped during backoff, got %d hits", slowHits.Load())
	}
	if elapsed >= 100*time.Millisecond {
		t.Errorf("backed-off slow feed should not delay healthy run (elapsed %v)", elapsed)
	}
}

func TestPipelineCancelledDuringArticleFetchDoesNotAdvanceETag(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	const feedETag = `"etag-interrupt-v1"`
	var (
		cancelOnce atomic.Bool
		cancelRun  context.CancelFunc
		srv        *httptest.Server
	)
	cancelOnce.Store(true)

	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed.xml":
			if r.Header.Get("If-None-Match") == feedETag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/rss+xml")
			w.Header().Set("ETag", feedETag)
			fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Wire</title>
<item>
  <title>Linux kernel improves SQLite durability</title>
  <link>%s/article-1</link>
  <description>Detailed benchmarks on Linux SQLite durability.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, srv.URL, now.Add(-15*time.Minute).Format(time.RFC1123Z))
		case "/article-1":
			if cancelOnce.Swap(false) {
				cancelRun()
				<-r.Context().Done()
				return
			}
			fmt.Fprint(w, `<html><body><article><p>Linux kernel storage engineers verified SQLite durability improvements under power loss.</p></article></body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Storage.SQLitePath = ":memory:"
	cfg.Sources = []config.SourceConfig{
		{Name: "Wire", URL: srv.URL + "/feed.xml"},
	}
	cfg.Interests = []config.InterestConfig{
		{Name: "Technology", Keywords: []string{"linux", "sqlite"}, Weight: 1.5},
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SeedFromConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}

	pipe := pipeline.New(cfg, st)
	pipe.Fetcher.AllowPrivateNetworks = true
	pipe.Now = func() time.Time { return now }

	// Pass 1: cancelled mid-article-fetch (Step 2) -> must NOT persist ETag yet.
	runCtx, cancel := context.WithCancel(context.Background())
	cancelRun = cancel
	defer cancel()

	if _, err := pipe.RunOnce(runCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on interrupted run, got %v", err)
	}
	srcs, err := st.ListSources(context.Background(), false)
	if err != nil || len(srcs) != 1 {
		t.Fatalf("ListSources: srcs=%+v err=%v", srcs, err)
	}
	if srcs[0].ETag != "" {
		t.Fatalf("ETag must not advance when run is cancelled before Step 3, got %q", srcs[0].ETag)
	}

	// Pass 2: normal run fetches 200 OK, ingests the article, and persists ETag.
	stats, err := pipe.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("recovery RunOnce: %v", err)
	}
	if stats.ArticlesIngest != 1 || stats.StoriesBuilt != 1 {
		t.Fatalf("expected interrupted article to be ingested on next run, got %+v", stats)
	}
	srcs, _ = st.ListSources(context.Background(), false)
	if srcs[0].ETag != feedETag {
		t.Errorf("expected ETag %q persisted after completed Step 3, got %q", feedETag, srcs[0].ETag)
	}
}

func TestPipelineRuntimeSQLiteBlockedDomains(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 14, 0, 0, 0, time.UTC)

	var (
		mu             sync.Mutex
		paywallHits    int
		includeSecond  bool
		feedSrv, okSrv *httptest.Server
	)

	// Separate free-article server using 127.0.0.1 vs blocked custom host via custom RoundTripper
	// so we can distinguish two distinct hostnames completely offline.
	okSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-1":
			fmt.Fprint(w, `<html><body><article><p>Open Linux kernel release brings faster SQLite storage benchmarks for self-hosted servers.</p></article></body></html>`)
		case "/locked-1":
			mu.Lock()
			paywallHits++
			mu.Unlock()
			fmt.Fprint(w, `<html><body><article><p>Linux kernel security update details published on newly paywalled publication.</p></article></body></html>`)
		case "/locked-2":
			mu.Lock()
			paywallHits++
			mu.Unlock()
			fmt.Fprint(w, `<html><body><article><p>Second Linux kernel analysis from newly paywalled publication after blocking.</p></article></body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer okSrv.Close()

	feedSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		extra := ""
		if includeSecond {
			extra = `
    <item>
      <title>Second story from newly paywalled domain</title>
      <link>http://newly-paywalled.example/locked-2</link>
      <pubDate>Fri, 04 Dec 2026 13:30:00 GMT</pubDate>
      <description>Linux kernel follow-up coverage.</description>
    </item>`
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>Aggregator Wire</title>
  <item>
    <title>Open Linux storage update</title>
    <link>http://open-wire.example/open-1</link>
    <pubDate>Fri, 04 Dec 2026 12:00:00 GMT</pubDate>
    <description>Linux kernel storage benchmarks.</description>
  </item>
  <item>
    <title>Initial story from newly paywalled domain</title>
    <link>http://newly-paywalled.example/locked-1</link>
    <pubDate>Fri, 04 Dec 2026 12:30:00 GMT</pubDate>
    <description>Linux kernel security update.</description>
  </item>%s
</channel></rss>`, extra)
	}))
	defer feedSrv.Close()

	cfg := config.Default()
	cfg.Storage.SQLitePath = ":memory:"
	cfg.Sources = []config.SourceConfig{
		{Name: "Wire", URL: feedSrv.URL + "/rss.xml"},
	}
	cfg.Interests = []config.InterestConfig{
		{Name: "Technology", Keywords: []string{"linux", "kernel", "sqlite"}, Weight: 1.5},
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SeedFromConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}

	// Route *.example hostnames to local httptest server offline.
	baseTransport := okSrv.Client().Transport
	targetURL := okSrv.URL
	pipe := pipeline.New(cfg, st)
	pipe.Fetcher.AllowPrivateNetworks = true
	pipe.Fetcher.Client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() == "open-wire.example" || req.URL.Hostname() == "newly-paywalled.example" {
			cloned := req.Clone(req.Context())
			cloned.URL.Scheme = "http"
			cloned.URL.Host = strings.TrimPrefix(targetURL, "http://")
			resp, err := baseTransport.RoundTrip(cloned)
			if resp != nil {
				resp.Request = req
			}
			return resp, err
		}
		return baseTransport.RoundTrip(req)
	})
	pipe.Now = func() time.Time { return now }

	// Pass 1: before blocking, both domains are ingested.
	stats1, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("pass 1 RunOnce: %v", err)
	}
	if stats1.ArticlesIngest != 2 || stats1.PaywalledSkip != 0 {
		t.Fatalf("pass 1 expected 2 ingested, 0 paywalled; got %+v", stats1)
	}

	// User marks newly-paywalled.example as paywalled in SQLite.
	domain, added, marked, err := st.BlockDomainAndMarkArticlesPaywalled(ctx, "newly-paywalled.example")
	if err != nil || domain != "newly-paywalled.example" || !added || marked != 1 {
		t.Fatalf("BlockDomainAndMarkArticlesPaywalled: domain=%q added=%v marked=%d err=%v", domain, added, marked, err)
	}

	mu.Lock()
	hitsBeforePass2 := paywallHits
	includeSecond = true
	mu.Unlock()

	// Pass 2: pipeline merges SQLite blocked_domains at runtime without recreating Pipeline;
	// both existing and new items from newly-paywalled.example are skipped without fetching their pages.
	stats2, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("pass 2 RunOnce: %v", err)
	}
	if stats2.PaywalledSkip != 2 {
		t.Fatalf("pass 2 expected 2 paywalled skips for blocked domain, got %+v", stats2)
	}
	mu.Lock()
	hitsAfterPass2 := paywallHits
	mu.Unlock()
	if hitsAfterPass2 != hitsBeforePass2 {
		t.Errorf("expected blocked domain article pages not to be fetched; hits went from %d to %d", hitsBeforePass2, hitsAfterPass2)
	}

	ed, err := st.GetEdition(ctx, "2026-12-04")
	if err != nil || ed == nil {
		t.Fatalf("GetEdition: ed=%+v err=%v", ed, err)
	}
	for _, story := range ed.Stories {
		for _, art := range story.Articles {
			if strings.Contains(art.CanonicalURL, "newly-paywalled.example") {
				t.Errorf("rebuilt edition must not contain article from blocked domain: %s", art.CanonicalURL)
			}
		}
	}

	// Removing custom blocked domain from SQLite allows future ingestion again on Pass 3.
	if removed, err := st.RemoveBlockedDomain(ctx, "newly-paywalled.example"); err != nil || !removed {
		t.Fatalf("RemoveBlockedDomain: removed=%v err=%v", removed, err)
	}
	stats3, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("pass 3 RunOnce: %v", err)
	}
	if stats3.PaywalledSkip != 0 || stats3.ArticlesIngest != 3 {
		t.Fatalf("pass 3 expected domain unblocked (0 skipped, 3 ingested), got %+v", stats3)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestPipelineIngestsNonRSSSourceAdaptersAndConditional304(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)

	const (
		ghETag    = `"gh-v1"`
		lemmyETag = `"lemmy-v1"`
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/openlede/openlede/releases":
			if r.Header.Get("If-None-Match") == ghETag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", ghETag)
			fmt.Fprintf(w, `[
  {
    "html_url": "%s/articles/gh-release",
    "tag_name": "v2.0.0",
    "name": "OpenLede v2.0.0 adds Golang adapter architecture",
    "body": "Major Golang and SQLite release with pluggable non-RSS adapters.",
    "published_at": "%s",
    "author": {"login": "jcucci"}
  }
]`, srv.URL, now.Add(-1*time.Hour).Format(time.RFC3339))

		case "/api/v3/post/list":
			if r.Header.Get("If-None-Match") == lemmyETag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", lemmyETag)
			fmt.Fprintf(w, `{
  "posts": [
    {
      "post": {
        "id": 77,
        "name": "Linux Wayland compositor performance guide",
        "url": "%s/articles/lemmy-wayland",
        "body": "Deep dive into Linux Wayland frame pacing and latency.",
        "published": "%s"
      },
      "creator": {"name": "linuxfan"}
    }
  ]
}`, srv.URL, now.Add(-2*time.Hour).Format(time.RFC3339))

		case "/r/golang/.json":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{
  "kind": "Listing",
  "data": {
    "children": [
      {
        "kind": "t3",
        "data": {
          "title": "Self-hosted Docker stack patterns in Golang",
          "url": "%s/articles/reddit-docker",
          "author": "gopher",
          "selftext": "Practical Docker and Golang homelab architecture.",
          "created_utc": %d
        }
      }
    ]
  }
}`, srv.URL, now.Add(-90*time.Minute).Unix())

		case "/api/v1/accounts/lookup":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"500","username":"dev"}`)

		case "/api/v1/accounts/500/statuses":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `[
  {
    "id": "5001",
    "url": "%s/articles/masto-post",
    "created_at": "%s",
    "content": "<p>Shipping new SQLite full-text search improvements for self-hosted apps.</p>",
    "account": {"username": "dev", "display_name": "Dev Maintainer"}
  }
]`, srv.URL, now.Add(-45*time.Minute).Format(time.RFC3339))

		case "/xrpc/app.bsky.feed.getAuthorFeed":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{
  "feed": [
    {
      "post": {
        "uri": "%s/articles/bsky-post",
        "author": {"handle": "kernel.bsky.social", "displayName": "Kernel News"},
        "record": {
          "text": "Linux kernel 6.18 scheduler improvements land in mainline.",
          "createdAt": "%s"
        }
      }
    }
  ]
}`, srv.URL, now.Add(-30*time.Minute).Format(time.RFC3339))

		default:
			if strings.HasPrefix(r.URL.Path, "/articles/") {
				fmt.Fprintf(w, `<html><body><article><p>Open access technical article for %s covering Linux, Golang, Docker, and SQLite.</p></article></body></html>`, r.URL.Path)
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Storage.SQLitePath = ":memory:"
	cfg.Sources = []config.SourceConfig{
		{Name: "OpenLede Releases", URL: srv.URL + "/repos/openlede/openlede/releases", Kind: "github-releases"},
		{Name: "Lemmy Linux", URL: srv.URL + "/c/linux", Kind: "lemmy"},
		{Name: "r/golang", URL: srv.URL + "/r/golang/.json", Kind: "reddit"},
		{Name: "Mastodon Dev", URL: srv.URL + "/@dev", Kind: "mastodon"},
		{Name: "Bluesky Kernel", URL: srv.URL + "/xrpc/app.bsky.feed.getAuthorFeed?actor=kernel.bsky.social", Kind: "bluesky"},
	}
	cfg.Interests = []config.InterestConfig{
		{
			Name:     "Technology",
			Keywords: []string{"linux", "golang", "docker", "sqlite", "wayland"},
			Weight:   1.5,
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
	pipe.Now = func() time.Time { return now }

	// Pass 1: all 5 non-RSS adapters fetch and ingest cleanly.
	stats1, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("pass 1 RunOnce: %v", err)
	}
	if stats1.SourcesFetched != 5 || stats1.SourcesFailed != 0 {
		t.Fatalf("pass 1 expected 5 sources ok / 0 failed, got %+v", stats1)
	}
	if stats1.ArticlesIngest != 5 || stats1.StoriesBuilt == 0 {
		t.Fatalf("pass 1 expected 5 articles ingested and stories built, got %+v", stats1)
	}

	// Pass 2: conditional GET returns 304 for GitHub Releases and Lemmy sources.
	stats2, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("pass 2 RunOnce: %v", err)
	}
	if stats2.SourcesFetched != 5 || stats2.SourcesFailed != 0 || stats2.SourcesNotModified != 2 {
		t.Fatalf("pass 2 expected 5 fetched, 0 failed, 2 not modified, got %+v", stats2)
	}
}

func TestPipelineSemanticTopicMatchingClusteringCachingAndFallback(t *testing.T) {
	ctx := context.Background()
	day1 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	day2 := day1.Add(24 * time.Hour)

	var feed1Body, feed2Body string
	var feedSrv *httptest.Server
	feedSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed1.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprint(w, feed1Body)
		case "/feed2.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprint(w, feed2Body)
		case "/nz-win-1":
			fmt.Fprint(w, `<html><body><article><p>New Zealand national squad edged the visiting side in Auckland with a late kick in front of a packed crowd.</p></article></body></html>`)
		case "/nz-win-2":
			fmt.Fprint(w, `<html><body><article><p>Southern hemisphere hosts celebrated a narrow three-point triumph after strong defensive play in the closing minutes.</p></article></body></html>`)
		case "/library":
			fmt.Fprint(w, `<html><body><article><p>Municipal planners opened a quiet neighborhood reading room with community study desks.</p></article></body></html>`)
		case "/day2-recap":
			fmt.Fprint(w, `<html><body><article><p>Coaches praised the Auckland stadium atmosphere following the narrow weekend victory over the visitors.</p></article></body></html>`)
		case "/keyword-rugby":
			fmt.Fprint(w, `<html><body><article><p>All Blacks confirm squad list for upcoming Eden Park rugby fixture.</p></article></body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer feedSrv.Close()

	// Articles intentionally omit exact keywords ("all blacks", "rugby", "eden park", "championship")
	// and use completely distinct phrasing so lexical matching & Jaccard clustering alone miss them.
	day1Pub := day1.Add(-1 * time.Hour).Format(time.RFC1123Z)
	feed1Body = fmt.Sprintf(`<?xml version="1.0"?><rss version="2.0"><channel><title>Feed One</title>
<item>
  <title>New Zealand national side edges visiting squad in Auckland</title>
  <link>%s/nz-win-1</link>
  <description>Late kick decides intense Saturday contest in Auckland.</description>
  <pubDate>%s</pubDate>
</item>
<item>
  <title>City council opens neighborhood library branch</title>
  <link>%s/library</link>
  <description>New public reading room welcomes local residents.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, feedSrv.URL, day1Pub, feedSrv.URL, day1Pub)

	feed2Body = fmt.Sprintf(`<?xml version="1.0"?><rss version="2.0"><channel><title>Feed Two</title>
<item>
  <title>Southern hemisphere hosts celebrate narrow three-point triumph</title>
  <link>%s/nz-win-2</link>
  <description>Strong defensive finish seals dramatic evening victory.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, feedSrv.URL, day1Pub)

	vectorFor := func(text string) []float32 {
		lower := strings.ToLower(text)
		switch {
		case strings.Contains(lower, "nz all blacks") || strings.Contains(lower, "new zealand national") || strings.Contains(lower, "southern hemisphere hosts") || strings.Contains(lower, "auckland stadium atmosphere"):
			return []float32{0.97, 0.24, 0}
		case strings.Contains(lower, "sports > rugby"):
			return []float32{0.88, 0.47, 0}
		case strings.Contains(lower, "sports"):
			return []float32{0.75, 0.66, 0}
		default:
			return []float32{0, 0, 1.0}
		}
	}

	var ollamaCalls atomic.Int32
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embed" {
			http.NotFound(w, r)
			return
		}
		ollamaCalls.Add(1)
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		vecs := make([][]float32, len(req.Input))
		for i, txt := range req.Input {
			vecs[i] = vectorFor(txt)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": req.Model, "embeddings": vecs})
	}))
	defer ollamaSrv.Close()

	makeBaseConfig := func() *config.Config {
		cfg := config.Default()
		cfg.Storage.SQLitePath = ":memory:"
		cfg.Sources = []config.SourceConfig{
			{Name: "Feed One", URL: feedSrv.URL + "/feed1.xml"},
			{Name: "Feed Two", URL: feedSrv.URL + "/feed2.xml"},
		}
		cfg.Interests = []config.InterestConfig{
			{
				Name:     "Sports",
				Keywords: []string{"championship"},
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
		return cfg
	}

	// 1. Ollama embeddings enabled: semantic topic match + cosine clustering + SQLite cache reuse + cross-day dedup.
	t.Run("ollama semantic matching clustering caching and cross-day dedup", func(t *testing.T) {
		cfg := makeBaseConfig()
		cfg.Embeddings.Enabled = true
		cfg.Embeddings.Provider = "ollama"
		cfg.Embeddings.Endpoint = ollamaSrv.URL
		cfg.Embeddings.Model = "nomic-embed-text"
		cfg.Embeddings.DedupThreshold = 0.85
		cfg.Embeddings.TopicThreshold = 0.70

		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if err := st.SeedFromConfig(ctx, cfg); err != nil {
			t.Fatal(err)
		}

		currentTime := day1
		pipe := pipeline.New(cfg, st)
		pipe.Fetcher.AllowPrivateNetworks = true
		pipe.Now = func() time.Time { return currentTime }

		ollamaCalls.Store(0)
		stats1, err := pipe.RunOnce(ctx)
		if err != nil {
			t.Fatalf("Day 1 RunOnce: %v", err)
		}
		if stats1.ArticlesIngest != 2 {
			t.Fatalf("expected 2 semantically matched articles ingested (library excluded), got %d", stats1.ArticlesIngest)
		}
		if stats1.StoriesBuilt != 1 {
			t.Fatalf("expected 2 paraphrased articles to cluster into 1 story via cosine similarity, got %d", stats1.StoriesBuilt)
		}
		ed1, err := st.GetEdition(ctx, "2026-12-01")
		if err != nil || ed1 == nil || len(ed1.Stories) != 1 {
			t.Fatalf("unexpected Day 1 edition: %+v err=%v", ed1, err)
		}
		if ed1.Stories[0].PrimaryTopic != "Sports > Rugby > NZ All Blacks" {
			t.Errorf("expected deepest semantic topic Sports > Rugby > NZ All Blacks, got %q", ed1.Stories[0].PrimaryTopic)
		}
		if len(ed1.Stories[0].Articles) != 2 {
			t.Errorf("expected 2 clustered articles, got %d", len(ed1.Stories[0].Articles))
		}
		callsAfterRun1 := ollamaCalls.Load()
		if callsAfterRun1 == 0 {
			t.Fatal("expected mock Ollama /api/embed to be called on Run 1")
		}

		// Re-run on same day with unchanged feeds: interest + relevant article embeddings are cached,
		// so only the unstored library article needs checking (and stored articles are not re-embedded).
		// Remove library from feed1 to verify 0 embedding calls when all feed items + interests are cached!
		origFeed1 := feed1Body
		feed1Body = fmt.Sprintf(`<?xml version="1.0"?><rss version="2.0"><channel><title>Feed One</title>
<item>
  <title>New Zealand national side edges visiting squad in Auckland</title>
  <link>%s/nz-win-1</link>
  <description>Late kick decides intense Saturday contest in Auckland.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, feedSrv.URL, day1Pub)
		defer func() { feed1Body = origFeed1 }()

		ollamaCalls.Store(0)
		if _, err := pipe.RunOnce(ctx); err != nil {
			t.Fatalf("Day 1 cached RunOnce: %v", err)
		}
		if got := ollamaCalls.Load(); got != 0 {
			t.Errorf("expected 0 /api/embed calls when interests and articles are already cached in SQLite, got %d", got)
		}

		// Day 2: single paraphrased recap is suppressed cross-day using published_stories embedding.
		currentTime = day2
		day2Pub := day2.Add(-30 * time.Minute).Format(time.RFC1123Z)
		feed1Body = fmt.Sprintf(`<?xml version="1.0"?><rss version="2.0"><channel><title>Feed One</title>
<item>
  <title>Auckland stadium atmosphere hailed after weekend triumph</title>
  <link>%s/day2-recap</link>
  <description>Coaches reflect on narrow victory over visiting side.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, feedSrv.URL, day2Pub)
		feed2Body = `<?xml version="1.0"?><rss version="2.0"><channel><title>Feed Two</title></channel></rss>`

		stats2, err := pipe.RunOnce(ctx)
		if err != nil {
			t.Fatalf("Day 2 RunOnce: %v", err)
		}
		if stats2.PriorStoriesSkipped != 1 || stats2.StoriesBuilt != 0 {
			t.Errorf("expected Day 2 paraphrased straggler suppressed cross-day, got %+v", stats2)
		}
	})

	// Restore Day 1 feeds for subsequent subtests.
	feed1Body = fmt.Sprintf(`<?xml version="1.0"?><rss version="2.0"><channel><title>Feed One</title>
<item>
  <title>New Zealand national side edges visiting squad in Auckland</title>
  <link>%s/nz-win-1</link>
  <description>Late kick decides intense Saturday contest in Auckland.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, feedSrv.URL, day1Pub)
	feed2Body = fmt.Sprintf(`<?xml version="1.0"?><rss version="2.0"><channel><title>Feed Two</title>
<item>
  <title>Southern hemisphere hosts celebrate narrow three-point triumph</title>
  <link>%s/nz-win-2</link>
  <description>Strong defensive finish seals dramatic evening victory.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, feedSrv.URL, day1Pub)

	// 2. OpenAI-compatible /v1/embeddings server works end-to-end with Bearer auth.
	t.Run("openai-compatible embeddings endpoint", func(t *testing.T) {
		var seenAuth string
		openaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/embeddings" {
				http.NotFound(w, r)
				return
			}
			seenAuth = r.Header.Get("Authorization")
			var req struct {
				Input []string `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			data := make([]map[string]any, len(req.Input))
			for i, txt := range req.Input {
				data[i] = map[string]any{"index": i, "embedding": vectorFor(txt)}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		}))
		defer openaiSrv.Close()

		t.Setenv("TEST_OPENAI_EMBED_KEY", "sk-embed-test")
		cfg := makeBaseConfig()
		cfg.Embeddings.Enabled = true
		cfg.Embeddings.Provider = "openai"
		cfg.Embeddings.Endpoint = openaiSrv.URL + "/v1"
		cfg.Embeddings.Model = "text-embedding-3-small"
		cfg.Embeddings.APIKeyEnv = "TEST_OPENAI_EMBED_KEY"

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
		pipe.Now = func() time.Time { return day1 }

		stats, err := pipe.RunOnce(ctx)
		if err != nil {
			t.Fatalf("OpenAI embeddings RunOnce: %v", err)
		}
		if seenAuth != "Bearer sk-embed-test" {
			t.Errorf("expected Bearer auth header, got %q", seenAuth)
		}
		if stats.ArticlesIngest != 2 || stats.StoriesBuilt != 1 {
			t.Errorf("expected 2 articles clustered into 1 story via OpenAI embeddings, got %+v", stats)
		}
	})

	// 3. Unavailable embedding server falls back seamlessly to keyword + Jaccard pipeline.
	t.Run("unavailable embedding server falls back to keyword and jaccard", func(t *testing.T) {
		brokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "embedding backend offline", http.StatusServiceUnavailable)
		}))
		defer brokenSrv.Close()

		feed1Body = fmt.Sprintf(`<?xml version="1.0"?><rss version="2.0"><channel><title>Feed One</title>
<item>
  <title>All Blacks confirm Eden Park rugby squad</title>
  <link>%s/keyword-rugby</link>
  <description>All Blacks name squad for Eden Park rugby fixture.</description>
  <pubDate>%s</pubDate>
</item>
<item>
  <title>New Zealand national side edges visiting squad in Auckland</title>
  <link>%s/nz-win-1</link>
  <description>No exact keywords here.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, feedSrv.URL, day1Pub, feedSrv.URL, day1Pub)
		feed2Body = `<?xml version="1.0"?><rss version="2.0"><channel><title>Feed Two</title></channel></rss>`

		cfg := makeBaseConfig()
		cfg.Embeddings.Enabled = true
		cfg.Embeddings.Provider = "ollama"
		cfg.Embeddings.Endpoint = brokenSrv.URL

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
		pipe.Now = func() time.Time { return day1 }

		stats, err := pipe.RunOnce(ctx)
		if err != nil {
			t.Fatalf("expected graceful fallback instead of error when embedder is unavailable, got: %v", err)
		}
		if stats.ArticlesIngest != 1 || stats.StoriesBuilt != 1 {
			t.Errorf("expected keyword-only fallback to ingest 1 matching article and build 1 story, got %+v", stats)
		}
	})

	// 4. Custom Embedder returning a short vector slice must degrade gracefully without panicking.
	t.Run("short vector response degrades gracefully without panic", func(t *testing.T) {
		cfg := makeBaseConfig()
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
		pipe.Now = func() time.Time { return day1 }
		pipe.Embedder = shortResponseEmbedder{}

		stats, err := pipe.RunOnce(ctx)
		if err != nil {
			t.Fatalf("expected graceful fallback on short embedder response, got: %v", err)
		}
		if stats.ArticlesIngest != 1 || stats.StoriesBuilt != 1 {
			t.Errorf("expected keyword-only fallback to ingest 1 matching article and build 1 story, got %+v", stats)
		}
	})
}

type shortResponseEmbedder struct{}

func (shortResponseEmbedder) Name() string { return "custom:short" }
func (shortResponseEmbedder) Embed(_ context.Context, _ []string) ([][]float32, error) {
	return nil, nil // intentionally shorter than len(texts) without returning an error
}

// memoryPipelineRepo is a minimal non-SQLite store.Repository proving pipeline.Pipeline
// has zero runtime dependency on concrete *store.Store.
type memoryPipelineRepo struct {
	store.Repository // nil embed; panics if an unexpected method is called

	sources           []store.Source
	interests         []store.Interest
	articles          map[string]store.Article
	nextArticleID     int64
	editions          map[string]store.Edition
	aiUsage           []store.AIUsage
	lastRun           *store.LastRunStats
	markRunningCalls  int
	clearRunningCalls int
	fetchSuccessCalls int
	pruneCalls        int
}

func newMemoryPipelineRepo(sources []store.Source, interests []store.Interest) *memoryPipelineRepo {
	return &memoryPipelineRepo{
		sources:   sources,
		interests: interests,
		articles:  make(map[string]store.Article),
		editions:  make(map[string]store.Edition),
	}
}

func (m *memoryPipelineRepo) Close() error { return nil }
func (m *memoryPipelineRepo) MarkRefreshRunning(context.Context) error {
	m.markRunningCalls++
	return nil
}
func (m *memoryPipelineRepo) ClearRunningRefresh(context.Context) error {
	m.clearRunningCalls++
	return nil
}
func (m *memoryPipelineRepo) SetLastRunStats(_ context.Context, stats store.LastRunStats) error {
	cp := stats
	m.lastRun = &cp
	return nil
}
func (m *memoryPipelineRepo) ListSources(_ context.Context, onlyEnabled bool) ([]store.Source, error) {
	var out []store.Source
	for _, s := range m.sources {
		if onlyEnabled && !s.Enabled {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}
func (m *memoryPipelineRepo) ListInterestTree(context.Context, bool) ([]store.Interest, error) {
	return m.interests, nil
}
func (m *memoryPipelineRepo) ListBlockedDomains(context.Context) ([]store.BlockedDomain, error) {
	return nil, nil
}
func (m *memoryPipelineRepo) RecordSourceFetchSuccess(_ context.Context, _ int64, _ time.Time, _, _ string) error {
	m.fetchSuccessCalls++
	return nil
}
func (m *memoryPipelineRepo) RecordSourceFetchError(_ context.Context, _ int64, when time.Time, _ string) (int, time.Time, error) {
	return 1, when.Add(time.Hour), nil
}
func (m *memoryPipelineRepo) MarkArticlePaywalled(context.Context, string) error { return nil }
func (m *memoryPipelineRepo) UpsertArticle(_ context.Context, a store.Article) (int64, error) {
	if existing, ok := m.articles[a.CanonicalURL]; ok {
		a.ID = existing.ID
		m.articles[a.CanonicalURL] = a
		return a.ID, nil
	}
	m.nextArticleID++
	a.ID = m.nextArticleID
	m.articles[a.CanonicalURL] = a
	return a.ID, nil
}
func (m *memoryPipelineRepo) ListRecentFreeArticles(_ context.Context, _ time.Time, _ float64) ([]store.Article, error) {
	out := make([]store.Article, 0, len(m.articles))
	for _, a := range m.articles {
		if a.PaywallStatus == "free" {
			out = append(out, a)
		}
	}
	return out, nil
}
func (m *memoryPipelineRepo) UpdateArticleTopics(_ context.Context, id int64, matched []string, score float64) error {
	for k, a := range m.articles {
		if a.ID == id {
			a.MatchedTopics = matched
			a.RelevanceScore = score
			m.articles[k] = a
		}
	}
	return nil
}
func (m *memoryPipelineRepo) ListPriorPublishedArticleRefs(context.Context, string, time.Time, string) (map[int64]struct{}, map[string]struct{}, error) {
	return map[int64]struct{}{}, map[string]struct{}{}, nil
}
func (m *memoryPipelineRepo) ListPriorStories(context.Context, string, string) ([]store.PriorStoryRef, error) {
	return nil, nil
}
func (m *memoryPipelineRepo) GetEdition(_ context.Context, date string) (*store.Edition, error) {
	ed, ok := m.editions[date]
	if !ok {
		return nil, nil
	}
	cp := ed
	return &cp, nil
}
func (m *memoryPipelineRepo) GetEditionStoryIDs(_ context.Context, date string) (map[string]int64, error) {
	ed, ok := m.editions[date]
	if !ok {
		return map[string]int64{}, nil
	}
	out := make(map[string]int64, len(ed.Stories))
	for _, st := range ed.Stories {
		if st.ClusterKey != "" && st.ID > 0 {
			out[st.ClusterKey] = st.ID
		}
	}
	return out, nil
}
func (m *memoryPipelineRepo) SaveEdition(_ context.Context, ed store.Edition) error {
	m.editions[ed.Date] = ed
	return nil
}
func (m *memoryPipelineRepo) RecordAIUsage(_ context.Context, usage store.AIUsage) (int64, error) {
	usage.ID = int64(len(m.aiUsage) + 1)
	m.aiUsage = append(m.aiUsage, usage)
	return usage.ID, nil
}
func (m *memoryPipelineRepo) ListAIUsage(_ context.Context, _ store.AIUsageListOptions) ([]store.AIUsage, error) {
	out := make([]store.AIUsage, len(m.aiUsage))
	copy(out, m.aiUsage)
	return out, nil
}
func (m *memoryPipelineRepo) PruneOldArticles(context.Context, time.Time) (int64, error) {
	m.pruneCalls++
	return 0, nil
}

func TestPipelineRunsWithNonSQLiteRepository(t *testing.T) {
	now := time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Repo Test Feed</title>
<item>
  <title>Postgres and SQLite share clean Go repository boundary</title>
  <link>%s/article-1</link>
  <description>A clean Go repository interface decouples ingestion pipelines from SQLite.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, srv.URL, now.Add(-1*time.Hour).Format(time.RFC1123Z))
		case "/article-1":
			fmt.Fprint(w, `<html><body><article><p>A clean Go repository interface lets OpenLede support both zero-ops SQLite and optional Postgres backends.</p></article></body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	repo := newMemoryPipelineRepo(
		[]store.Source{{ID: 1, Name: "Repo Test Feed", URL: srv.URL + "/feed.xml", Kind: "rss", Enabled: true}},
		[]store.Interest{{ID: 1, Name: "Storage", Path: "Storage", Keywords: []string{"postgres", "sqlite", "repository"}, Weight: 1.5, Enabled: true}},
	)

	cfg := config.Default()
	pipe := pipeline.New(cfg, repo)
	pipe.Fetcher.AllowPrivateNetworks = true
	pipe.Now = func() time.Time { return now }

	stats, err := pipe.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce against non-SQLite repository failed: %v", err)
	}
	if stats.StoriesBuilt != 1 || stats.ArticlesIngest != 1 || stats.SourcesFetched != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if repo.markRunningCalls != 1 || repo.clearRunningCalls != 1 || repo.fetchSuccessCalls != 1 || repo.pruneCalls != 1 {
		t.Errorf("unexpected repo lifecycle calls: mark=%d clear=%d fetchSuccess=%d prune=%d",
			repo.markRunningCalls, repo.clearRunningCalls, repo.fetchSuccessCalls, repo.pruneCalls)
	}
	if repo.lastRun == nil || repo.lastRun.StoriesBuilt != 1 {
		t.Errorf("expected persisted LastRunStats in non-SQLite repo, got %+v", repo.lastRun)
	}
	ed, ok := repo.editions["2026-06-15"]
	if !ok || len(ed.Stories) != 1 || ed.Stories[0].PrimaryTopic != "Storage" {
		t.Fatalf("expected saved edition in non-SQLite repo, got %+v", ed)
	}

	// Typed nil *store.Store normalizes to untyped nil so nil checks remain safe.
	var nilStore *store.Store
	if p := pipeline.New(cfg, nilStore); p.Store != nil {
		t.Errorf("expected pipeline.New with typed nil *store.Store to normalize Store to nil")
	}
}

type recordingSummarizer struct {
	provider     string
	detailLevel  string
	calls        int
	seenArticles [][]store.Article
}

func (r *recordingSummarizer) Name() string { return r.provider }
func (r *recordingSummarizer) SummaryDetailLevel() string {
	return config.NormalizeDetailLevel(r.detailLevel)
}
func (r *recordingSummarizer) Summarize(_ context.Context, _ string, articles []store.Article) (summarize.Summary, error) {
	r.calls++
	cloned := make([]store.Article, len(articles))
	copy(cloned, articles)
	r.seenArticles = append(r.seenArticles, cloned)
	lead := articles[0]
	return summarize.Summary{
		Title:    lead.Title,
		Brief:    fmt.Sprintf("Brief [%s #%d]", r.SummaryDetailLevel(), r.calls),
		Detailed: fmt.Sprintf("Detailed [%s #%d] transient_len=%d", r.SummaryDetailLevel(), r.calls, len(lead.TransientText)),
		Provider: r.provider,
	}, nil
}

func TestPipelineTransientFullTextForwardingCachingAndOnTheFlyHydration(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)

	const (
		feedETag    = `"feed-v1"`
		rssExcerpt  = "Short RSS blurb about the new Linux kernel release."
		bodyMarker1 = "Schedulers cut tail latency by 28 percent across multi-socket AMD and Intel servers."
		bodyMarker2 = "Storage maintainers also merged lockless writeback improvements for NVMe arrays."
	)

	var articleFetches atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed.xml":
			if r.Header.Get("If-None-Match") == feedETag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/rss+xml")
			w.Header().Set("ETag", feedETag)
			fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Open Tech Daily</title>
<item>
  <title>Linux 6.20 kernel debuts scheduler and NVMe upgrades</title>
  <link>%s/linux-6-20</link>
  <description>%s</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, srv.URL, rssExcerpt, now.Add(-1*time.Hour).Format(time.RFC1123Z))
		case "/linux-6-20":
			articleFetches.Add(1)
			fmt.Fprintf(w, `<html><body><article>
<p>Linux 6.20 kernel was released today after an eight-week stabilization cycle covering enterprise and desktop workloads.</p>
<p>%s</p>
<p>%s</p>
<p>Distributions including Fedora, Arch, and Ubuntu plan to roll out updated kernel packages later this quarter.</p>
</article></body></html>`, bodyMarker1, bodyMarker2)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Storage.SQLitePath = ":memory:"
	cfg.Summarizer.DetailLevel = config.DetailLevelStandard
	cfg.Sources = []config.SourceConfig{
		{Name: "Open Tech Daily", URL: srv.URL + "/feed.xml"}, // Non-CC source: AllowFullCopy=false
	}
	cfg.Interests = []config.InterestConfig{
		{Name: "Technology", Keywords: []string{"linux", "kernel", "nvme"}, Weight: 1.5},
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	if err := st.SeedFromConfig(ctx, cfg); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	rec := &recordingSummarizer{provider: "fake:llm", detailLevel: config.DetailLevelStandard}
	pipe := pipeline.New(cfg, st)
	pipe.Fetcher.AllowPrivateNetworks = true
	pipe.Now = func() time.Time { return now }
	pipe.Summarizer = rec

	// --- Run 1: initial ingest forwards extracted full text transiently without storing it in SQLite ---
	stats1, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Run 1 failed: %v", err)
	}
	if stats1.StoriesBuilt != 1 || stats1.SummariesReused != 0 || rec.calls != 1 {
		t.Fatalf("Run 1 unexpected stats=%+v calls=%d", stats1, rec.calls)
	}
	if got := articleFetches.Load(); got != 1 {
		t.Fatalf("Run 1 expected exactly 1 article page fetch (no duplicate Step 5 fetch), got %d", got)
	}
	if len(rec.seenArticles) != 1 || len(rec.seenArticles[0]) != 1 {
		t.Fatalf("expected 1 article passed to summarizer, got %+v", rec.seenArticles)
	}
	passed1 := rec.seenArticles[0][0]
	if passed1.FullText != "" {
		t.Errorf("non-CC article must keep FullText empty even during summarization, got %q", passed1.FullText)
	}
	if !strings.Contains(passed1.TransientText, bodyMarker1) || !strings.Contains(passed1.TransientText, bodyMarker2) {
		t.Errorf("expected full extracted body forwarded via TransientText, got %q", passed1.TransientText)
	}

	// Verify SQLite NEVER stored FullText for the non-CC article.
	ed1, err := st.GetEdition(ctx, "2026-12-05")
	if err != nil || ed1 == nil || len(ed1.Stories) != 1 || len(ed1.Stories[0].Articles) != 1 {
		t.Fatalf("GetEdition after Run 1 unexpected: ed=%+v err=%v", ed1, err)
	}
	if stored := ed1.Stories[0].Articles[0]; stored.AllowCopy || stored.FullText != "" || stored.TransientText != "" {
		t.Errorf("non-CC article leaked text into SQLite: allow=%v full=%q transient=%q", stored.AllowCopy, stored.FullText, stored.TransientText)
	}

	// --- Run 2: feed returns 304 Not Modified, unchanged detail_level -> cache hit, 0 fetches, 0 LLM calls ---
	now = now.Add(2 * time.Hour)
	stats2, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Run 2 failed: %v", err)
	}
	if stats2.SourcesNotModified != 1 || stats2.StoriesBuilt != 1 || stats2.SummariesReused != 1 || rec.calls != 1 {
		t.Fatalf("Run 2 expected 304 + 1 reused summary + 0 new LLM calls, got stats=%+v calls=%d", stats2, rec.calls)
	}
	if got := articleFetches.Load(); got != 1 {
		t.Errorf("Run 2 cache hit should not re-fetch article page, total fetches=%d", got)
	}

	// --- Run 3: feed still 304, user switches detail_level to comprehensive -> invalidates cache & hydrates on-the-fly ---
	now = now.Add(2 * time.Hour)
	rec.detailLevel = config.DetailLevelComprehensive
	stats3, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Run 3 failed: %v", err)
	}
	if stats3.SourcesNotModified != 1 || stats3.StoriesBuilt != 1 || stats3.SummariesReused != 0 || rec.calls != 2 {
		t.Fatalf("Run 3 expected detail_level invalidation and 1 new LLM call, got stats=%+v calls=%d", stats3, rec.calls)
	}
	if got := articleFetches.Load(); got != 2 {
		t.Errorf("Run 3 expected 1 on-the-fly article fetch for 304 article, total fetches=%d", got)
	}
	passed3 := rec.seenArticles[1][0]
	if passed3.FullText != "" || !strings.Contains(passed3.TransientText, bodyMarker1) {
		t.Errorf("Run 3 expected on-the-fly TransientText with empty FullText, got full=%q transient=%q", passed3.FullText, passed3.TransientText)
	}
	ed3, err := st.GetEdition(ctx, "2026-12-05")
	if err != nil || ed3 == nil || ed3.Stories[0].Articles[0].FullText != "" {
		t.Errorf("Run 3 must not persist FullText into SQLite after on-the-fly fetch")
	}

	// --- Run 4: unchanged comprehensive refresh -> hits cache again with 0 fetches and 0 LLM calls ---
	now = now.Add(1 * time.Hour)
	stats4, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Run 4 failed: %v", err)
	}
	if stats4.SummariesReused != 1 || rec.calls != 2 || articleFetches.Load() != 2 {
		t.Fatalf("Run 4 expected cache hit with no extra fetches, got stats=%+v calls=%d fetches=%d", stats4, rec.calls, articleFetches.Load())
	}

	// --- Run 5: FetchArticlePages=false + detail_level switch -> no on-the-fly fetch, graceful excerpt fallback ---
	now = now.Add(1 * time.Hour)
	pipe.Cfg.Ingest.FetchArticlePages = false
	rec.detailLevel = config.DetailLevelConcise
	stats5, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Run 5 failed: %v", err)
	}
	if stats5.SummariesReused != 0 || rec.calls != 3 || articleFetches.Load() != 2 {
		t.Fatalf("Run 5 expected re-summarize without page fetch when FetchArticlePages=false, got stats=%+v calls=%d fetches=%d", stats5, rec.calls, articleFetches.Load())
	}
	passed5 := rec.seenArticles[2][0]
	if passed5.TransientText != "" || passed5.Excerpt != rssExcerpt {
		t.Errorf("Run 5 expected empty TransientText and intact Excerpt, got transient=%q excerpt=%q", passed5.TransientText, passed5.Excerpt)
	}

	// --- Run 6: ExtractiveSummarizer end-to-end with FetchArticlePages=true pulls rich transient text ---
	now = now.Add(1 * time.Hour)
	pipe.Cfg.Ingest.FetchArticlePages = true
	pipe.Summarizer = &summarize.ExtractiveSummarizer{DetailLevel: config.DetailLevelStandard}
	stats6, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Run 6 extractive failed: %v", err)
	}
	if stats6.StoriesBuilt != 1 || stats6.SummariesReused != 0 {
		t.Fatalf("Run 6 unexpected stats=%+v", stats6)
	}
	ed6, err := st.GetEdition(ctx, "2026-12-05")
	if err != nil || ed6 == nil || len(ed6.Stories) != 1 {
		t.Fatalf("GetEdition after Run 6 failed: ed=%+v err=%v", ed6, err)
	}
	if !strings.Contains(ed6.Stories[0].DetailedSummary, bodyMarker1) {
		t.Errorf("expected extractive detailed summary to incorporate transient full text, got %q", ed6.Stories[0].DetailedSummary)
	}
	if ed6.Stories[0].Articles[0].FullText != "" {
		t.Errorf("non-CC article FullText must remain empty in SQLite after extractive run")
	}
}

func TestPipelineOnTheFlyHydrationRunsConcurrently(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)

	const feedETag = `"concurrent-v1"`
	var inFlight, maxInFlight atomic.Int32
	var releaseAfterFirstRun atomic.Bool
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed.xml":
			if r.Header.Get("If-None-Match") == feedETag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/rss+xml")
			w.Header().Set("ETag", feedETag)
			fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Concurrent Feed</title>
<item><title>Linux kernel memory allocator rewrite lands</title><link>%s/a1</link><description>Short blurb 1.</description><pubDate>%s</pubDate></item>
<item><title>PostgreSQL vacuum worker scaling benchmark</title><link>%s/a2</link><description>Short blurb 2.</description><pubDate>%s</pubDate></item>
<item><title>Wayland color management protocol finalized</title><link>%s/a3</link><description>Short blurb 3.</description><pubDate>%s</pubDate></item>
</channel></rss>`,
				srv.URL, now.Add(-1*time.Hour).Format(time.RFC1123Z),
				srv.URL, now.Add(-2*time.Hour).Format(time.RFC1123Z),
				srv.URL, now.Add(-3*time.Hour).Format(time.RFC1123Z),
			)
		case "/a1", "/a2", "/a3":
			if releaseAfterFirstRun.Load() {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(40 * time.Millisecond)
				inFlight.Add(-1)
			}
			fmt.Fprintf(w, `<html><body><article><p>Detailed full article body for %s covering Linux PostgreSQL Wayland engineering milestones in depth.</p></article></body></html>`, r.URL.Path)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Storage.SQLitePath = ":memory:"
	cfg.Ingest.Concurrency = 3
	cfg.Sources = []config.SourceConfig{{Name: "Concurrent Feed", URL: srv.URL + "/feed.xml"}}
	cfg.Interests = []config.InterestConfig{
		{Name: "Tech", Keywords: []string{"linux", "postgresql", "wayland"}, Weight: 1.5},
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	if err := st.SeedFromConfig(ctx, cfg); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	rec := &recordingSummarizer{provider: "fake:llm", detailLevel: config.DetailLevelStandard}
	pipe := pipeline.New(cfg, st)
	pipe.Fetcher.AllowPrivateNetworks = true
	pipe.Now = func() time.Time { return now }
	pipe.Summarizer = rec

	if _, err := pipe.RunOnce(ctx); err != nil {
		t.Fatalf("Run 1 failed: %v", err)
	}

	// Run 2: feed returns 304 Not Modified, detail_level switches -> all 3 stories hydrate concurrently.
	now = now.Add(1 * time.Hour)
	rec.detailLevel = config.DetailLevelComprehensive
	releaseAfterFirstRun.Store(true)
	stats2, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Run 2 failed: %v", err)
	}
	if stats2.SourcesNotModified != 1 || stats2.StoriesBuilt != 3 || stats2.SummariesReused != 0 {
		t.Fatalf("unexpected Run 2 stats: %+v", stats2)
	}
	if maxInFlight.Load() < 2 {
		t.Errorf("expected concurrent on-the-fly hydration (>=2 in-flight fetches), observed maxInFlight=%d", maxInFlight.Load())
	}
}

type meteredSummarizer struct {
	provider         string
	detailLevel      string
	promptTokens     int
	completionTokens int
	costUSD          float64
	costKnown        bool
	fail             bool
	calls            int
}

func (m *meteredSummarizer) Name() string               { return m.provider }
func (m *meteredSummarizer) SummaryDetailLevel() string { return m.detailLevel }
func (m *meteredSummarizer) Summarize(_ context.Context, _ string, articles []store.Article) (summarize.Summary, error) {
	m.calls++
	if m.fail {
		return summarize.Summary{}, errors.New("provider outage")
	}
	return summarize.Summary{
		Title:            fmt.Sprintf("[%s #%d] %s", m.provider, m.calls, articles[0].Title),
		Brief:            fmt.Sprintf("Brief #%d from %s.", m.calls, m.provider),
		Detailed:         fmt.Sprintf("Detailed summary #%d from %s.", m.calls, m.provider),
		Provider:         m.provider,
		PromptTokens:     m.promptTokens,
		CompletionTokens: m.completionTokens,
		CostUSD:          m.costUSD,
		CostKnown:        m.costKnown,
	}, nil
}

func TestPipelineTokenCostCachePreservationAndAIUsageLedger(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Cost Wire</title>
<item>
  <title>Linux kernel scheduler cuts tail latency</title>
  <link>%s/a1</link>
  <description>Linux scheduler benchmarks show lower tail latency across server workloads.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, srv.URL, now.Add(-1*time.Hour).Format(time.RFC1123Z))
		case "/a1":
			fmt.Fprint(w, `<html><body><article><p>Linux kernel developers merged a scheduler optimization that lowers server tail latency by 18 percent.</p></article></body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Storage.SQLitePath = ":memory:"
	cfg.Sources = []config.SourceConfig{{Name: "Cost Wire", URL: srv.URL + "/feed.xml"}}
	cfg.Interests = []config.InterestConfig{
		{Name: "Linux", Keywords: []string{"linux", "kernel", "scheduler"}, Weight: 2.0},
	}

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	if err := st.SeedFromConfig(ctx, cfg); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	metered := &meteredSummarizer{
		provider:         "gemini:gemini-2.5-flash",
		detailLevel:      config.DetailLevelStandard,
		promptTokens:     1400,
		completionTokens: 320,
		costUSD:          0.00122,
		costKnown:        true,
	}
	pipe := pipeline.New(cfg, st)
	pipe.Fetcher.AllowPrivateNetworks = true
	pipe.Now = func() time.Time { return now }
	pipe.Summarizer = metered

	// Run 1: fresh LLM call -> story stores tokens/cost and ai_usage gets 1 row linked to story_id.
	stats1, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Run 1 failed: %v", err)
	}
	if stats1.StoriesBuilt != 1 || stats1.SummariesReused != 0 || metered.calls != 1 {
		t.Fatalf("unexpected Run 1 stats=%+v calls=%d", stats1, metered.calls)
	}
	ed1, err := st.GetEdition(ctx, "2026-12-06")
	if err != nil || ed1 == nil || len(ed1.Stories) != 1 {
		t.Fatalf("GetEdition after Run 1: (%+v, %v)", ed1, err)
	}
	s1 := ed1.Stories[0]
	if s1.PromptTokens != 1400 || s1.CompletionTokens != 320 || !s1.CostKnown || s1.CostUSD != 0.00122 {
		t.Errorf("Run 1 story missing token/cost fields: %+v", s1)
	}
	usage1, err := st.ListAIUsage(ctx, store.AIUsageListOptions{})
	if err != nil || len(usage1) != 1 {
		t.Fatalf("expected 1 ai_usage row after Run 1, got (%+v, %v)", usage1, err)
	}
	if usage1[0].Operation != store.AIUsageOpSummarize || usage1[0].Provider != "gemini" || usage1[0].Model != "gemini-2.5-flash" {
		t.Errorf("unexpected ai_usage metadata: %+v", usage1[0])
	}
	if usage1[0].StoryID == nil || *usage1[0].StoryID != s1.ID {
		t.Errorf("expected ai_usage story_id=%d, got %v", s1.ID, usage1[0].StoryID)
	}
	if usage1[0].PromptTokens != 1400 || usage1[0].CompletionTokens != 320 || usage1[0].CostUSD != 0.00122 || !usage1[0].CostKnown {
		t.Errorf("unexpected ai_usage metrics: %+v", usage1[0])
	}

	// Run 2: identical inputs -> cached summary reused; story preserves tokens/cost and ai_usage does NOT double count.
	now = now.Add(30 * time.Minute)
	stats2, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Run 2 failed: %v", err)
	}
	if stats2.SummariesReused != 1 || metered.calls != 1 {
		t.Fatalf("expected cache hit on Run 2, got stats=%+v calls=%d", stats2, metered.calls)
	}
	ed2, err := st.GetEdition(ctx, "2026-12-06")
	if err != nil || ed2 == nil || len(ed2.Stories) != 1 {
		t.Fatalf("GetEdition after Run 2: (%+v, %v)", ed2, err)
	}
	s2 := ed2.Stories[0]
	if s2.ID != s1.ID || s2.PromptTokens != 1400 || s2.CompletionTokens != 320 || !s2.CostKnown || s2.CostUSD != 0.00122 {
		t.Errorf("Run 2 cache reuse lost token/cost metadata: %+v", s2)
	}
	usage2, err := st.ListAIUsage(ctx, store.AIUsageListOptions{})
	if err != nil || len(usage2) != 1 {
		t.Fatalf("expected still 1 ai_usage row after cached rerun (no double-counting), got %d rows (err=%v)", len(usage2), err)
	}
	decStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	decEnd := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	sumAfterCache, err := st.GetAIUsageSummary(ctx, decStart, decEnd)
	if err != nil {
		t.Fatalf("GetAIUsageSummary after cached rerun: %v", err)
	}
	if sumAfterCache.CallCount != 1 || sumAfterCache.PromptTokens != 1400 || sumAfterCache.CompletionTokens != 320 || sumAfterCache.CostUSD != 0.00122 || !sumAfterCache.CostKnown() {
		t.Errorf("cached summary reuse must not inflate monthly AIUsageSummary: got %+v", sumAfterCache)
	}

	// Run 3: detail level changes -> cache invalidated; new LLM call updates story and appends a 2nd ai_usage row.
	now = now.Add(30 * time.Minute)
	metered.detailLevel = config.DetailLevelComprehensive
	metered.promptTokens = 2100
	metered.completionTokens = 540
	metered.costUSD = 0.00198
	stats3, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Run 3 failed: %v", err)
	}
	if stats3.SummariesReused != 0 || metered.calls != 2 {
		t.Fatalf("expected cache miss on Run 3, got stats=%+v calls=%d", stats3, metered.calls)
	}
	ed3, err := st.GetEdition(ctx, "2026-12-06")
	if err != nil || ed3 == nil || len(ed3.Stories) != 1 {
		t.Fatalf("GetEdition after Run 3: (%+v, %v)", ed3, err)
	}
	if ed3.Stories[0].PromptTokens != 2100 || ed3.Stories[0].CompletionTokens != 540 || ed3.Stories[0].CostUSD != 0.00198 {
		t.Errorf("Run 3 story expected updated token/cost fields, got %+v", ed3.Stories[0])
	}
	usage3, err := st.ListAIUsage(ctx, store.AIUsageListOptions{})
	if err != nil || len(usage3) != 2 {
		t.Fatalf("expected 2 append-only ai_usage rows after Run 3, got %d (err=%v)", len(usage3), err)
	}

	// Run 4: FallbackSummarizer falls back to extractive on primary error -> no new ai_usage row recorded.
	now = now.Add(30 * time.Minute)
	failingPrimary := &meteredSummarizer{
		provider:    "openai:gpt-4o-mini",
		detailLevel: config.DetailLevelStandard,
		fail:        true,
	}
	pipe.Summarizer = &summarize.FallbackSummarizer{
		Primary:  failingPrimary,
		Fallback: &summarize.ExtractiveSummarizer{DetailLevel: config.DetailLevelStandard},
	}
	if _, err := pipe.RunOnce(ctx); err != nil {
		t.Fatalf("Run 4 (fallback) failed: %v", err)
	}
	ed4, err := st.GetEdition(ctx, "2026-12-06")
	if err != nil || ed4 == nil || len(ed4.Stories) != 1 || ed4.Stories[0].Provider != "extractive" {
		t.Fatalf("expected extractive fallback story on Run 4, got (%+v, %v)", ed4, err)
	}
	usage4, err := st.ListAIUsage(ctx, store.AIUsageListOptions{})
	if err != nil || len(usage4) != 2 {
		t.Fatalf("expected extractive fallback not to append ai_usage row (still 2), got %d (err=%v)", len(usage4), err)
	}

	// Run 5: primary LLM returns billable usage before failing JSON parse and falling back to extractive ->
	// story uses extractive, while ai_usage still records the billed primary call.
	now = now.Add(30 * time.Minute)
	badJSONSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"not-json"}}],"usage":{"prompt_tokens":900,"completion_tokens":150}}`)
	}))
	defer badJSONSrv.Close()
	pipe.Summarizer = &summarize.FallbackSummarizer{
		Primary: &summarize.OpenAISummarizer{
			Endpoint:    badJSONSrv.URL,
			Model:       "gpt-4o-mini",
			APIKey:      "test-key",
			DetailLevel: config.DetailLevelStandard,
			Client:      badJSONSrv.Client(),
		},
		Fallback: &summarize.ExtractiveSummarizer{DetailLevel: config.DetailLevelStandard},
	}
	if _, err := pipe.RunOnce(ctx); err != nil {
		t.Fatalf("Run 5 (billed parse failure + fallback) failed: %v", err)
	}
	ed5, err := st.GetEdition(ctx, "2026-12-06")
	if err != nil || ed5 == nil || len(ed5.Stories) != 1 || ed5.Stories[0].Provider != "extractive" {
		t.Fatalf("expected extractive fallback story on Run 5, got (%+v, %v)", ed5, err)
	}
	usage5, err := st.ListAIUsage(ctx, store.AIUsageListOptions{})
	if err != nil || len(usage5) != 3 {
		t.Fatalf("expected 3 ai_usage rows (recording billed failed primary call), got %d (err=%v)", len(usage5), err)
	}
	if usage5[0].Provider != "openai" || usage5[0].Model != "gpt-4o-mini" || usage5[0].PromptTokens != 900 || usage5[0].CompletionTokens != 150 || !usage5[0].CostKnown {
		t.Errorf("unexpected billed failed-attempt ai_usage row: %+v", usage5[0])
	}
	if usage5[0].StoryID == nil || *usage5[0].StoryID != ed5.Stories[0].ID {
		t.Errorf("expected failed-attempt ai_usage linked to story %d, got %v", ed5.Stories[0].ID, usage5[0].StoryID)
	}
	sumFinal, err := st.GetAIUsageSummary(ctx, decStart, decEnd)
	if err != nil {
		t.Fatalf("GetAIUsageSummary after Run 5: %v", err)
	}
	if sumFinal.CallCount != 3 || sumFinal.PromptTokens != 4400 || sumFinal.CompletionTokens != 1010 || !sumFinal.CostKnown() || len(sumFinal.Breakdown) != 2 {
		t.Errorf("unexpected multi-provider monthly AIUsageSummary after Run 5: %+v", sumFinal)
	}
}

func TestPipelineBalancedEditionLimitsAndPreSummarizationTrimming(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)

	type feedItem struct {
		title string
		path  string
		desc  string
		pub   time.Time
	}

	// Create 12 distinct articles across 4 topics with clearly separated unique words so they do not cluster together:
	// - Technology (5 high-scoring stories; inherits global cap 3)
	// - Finance (4 stories; explicit per-interest cap 1)
	// - Sports > Rugby > NZ All Blacks (2 stories; inherits parent Rugby cap 2)
	// - World & Science (1 lower-scoring story; inherits global cap 3)
	items := []feedItem{
		{title: "Linux kernel scheduler milestone alpha", path: "/t1", desc: "Linux kernel alpha benchmark report.", pub: now.Add(-10 * time.Minute)},
		{title: "Linux kernel networking milestone beta", path: "/t2", desc: "Linux kernel beta throughput study.", pub: now.Add(-20 * time.Minute)},
		{title: "Linux kernel filesystem milestone gamma", path: "/t3", desc: "Linux kernel gamma storage analysis.", pub: now.Add(-30 * time.Minute)},
		{title: "Linux kernel memory milestone delta", path: "/t4", desc: "Linux kernel delta allocator details.", pub: now.Add(-40 * time.Minute)},
		{title: "Linux kernel security milestone epsilon", path: "/t5", desc: "Linux kernel epsilon hardening patch.", pub: now.Add(-50 * time.Minute)},

		{title: "Treasury bonds rally on inflation surprise zeta", path: "/f1", desc: "Treasury bonds inflation zeta update.", pub: now.Add(-15 * time.Minute)},
		{title: "Treasury bonds dip on payroll data eta", path: "/f2", desc: "Treasury bonds inflation eta update.", pub: now.Add(-25 * time.Minute)},
		{title: "Treasury bonds hold steady before auction theta", path: "/f3", desc: "Treasury bonds inflation theta update.", pub: now.Add(-35 * time.Minute)},
		{title: "Treasury bonds climb after central bank iota", path: "/f4", desc: "Treasury bonds inflation iota update.", pub: now.Add(-45 * time.Minute)},

		{title: "All Blacks name squad for Eden Park test kappa", path: "/ab1", desc: "New Zealand All Blacks kappa preview.", pub: now.Add(-12 * time.Minute)},
		{title: "All Blacks captain discusses scrum tactics lambda", path: "/ab2", desc: "New Zealand All Blacks lambda briefing.", pub: now.Add(-22 * time.Minute)},

		{title: "Astronomy observatory detects distant exoplanet mu", path: "/s1", desc: "Astronomy space telescope mu discovery.", pub: now.Add(-18 * time.Minute)},
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/feed.xml" {
			w.Header().Set("Content-Type", "application/rss+xml")
			var b strings.Builder
			b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>Multi-Topic Wire</title><link>`)
			b.WriteString(srv.URL)
			b.WriteString(`</link>`)
			for _, it := range items {
				fmt.Fprintf(&b, `<item><title>%s</title><link>%s%s</link><description>%s</description><pubDate>%s</pubDate></item>`,
					it.title, srv.URL, it.path, it.desc, it.pub.Format(time.RFC1123Z))
			}
			b.WriteString(`</channel></rss>`)
			fmt.Fprint(w, b.String())
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	buildCfg := func() *config.Config {
		cfg := config.Default()
		cfg.Storage.SQLitePath = ":memory:"
		cfg.Ingest.FetchArticlePages = false
		cfg.Edition.MaxStoriesPerDay = 6
		cfg.Edition.MaxStoriesPerInterest = 3
		cfg.Sources = []config.SourceConfig{{Name: "Multi-Topic Wire", URL: srv.URL + "/feed.xml"}}
		cfg.Interests = []config.InterestConfig{
			{
				Name:     "Technology",
				Keywords: []string{"linux", "kernel"},
				Weight:   3.0, // highest score so naive global truncation would take all 5 Tech stories
			},
			{
				Name:       "Finance",
				Keywords:   []string{"treasury", "inflation"},
				Weight:     2.5,
				MaxStories: 1, // explicit per-interest cap tighter than global 3
			},
			{
				Name:     "Sports",
				Keywords: []string{"championship"},
				Weight:   1.0,
				Children: []config.InterestConfig{
					{
						Name:       "Rugby",
						Keywords:   []string{"rugby"},
						Weight:     1.2,
						MaxStories: 2, // inherited by NZ All Blacks
						Children: []config.InterestConfig{
							{
								Name:     "NZ All Blacks",
								Keywords: []string{"all blacks"},
								Weight:   1.5,
							},
						},
					},
				},
			},
			{
				Name:     "World & Science",
				Keywords: []string{"astronomy", "exoplanet"},
				Weight:   1.0, // lowest score, must still appear in balanced edition
			},
		}
		return cfg
	}

	// Part 1: Verify pre-summarization trimming with countingSummarizer.
	// 12 candidate clusters -> after per-topic caps: Tech(3), Finance(1), NZ All Blacks(2), Science(1) = 7 surviving.
	// Balanced selection up to MaxStoriesPerDay=6:
	//   Round 0: Tech(1), Finance(1), NZ All Blacks(1), Science(1) -> 4 (Finance & Science exhausted)
	//   Round 1: Tech(2), NZ All Blacks(2) -> 6!
	// Summarizer must be called EXACTLY 6 times (never 12, never 7).
	cfg := buildCfg()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SeedFromConfig(ctx, cfg); err != nil {
		t.Fatalf("SeedFromConfig: %v", err)
	}

	counter := &countingSummarizer{provider: "openai:gpt-4o-mini"}
	pipe := pipeline.New(cfg, st)
	pipe.Fetcher.AllowPrivateNetworks = true
	pipe.Now = func() time.Time { return now }
	pipe.Summarizer = counter

	stats, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce (counting summarizer) failed: %v", err)
	}
	if stats.StoriesBuilt != 6 {
		t.Fatalf("expected 6 stories built, got %d", stats.StoriesBuilt)
	}
	if stats.RecentArticlesEvaluated != 12 || stats.EligibleArticles != 12 || stats.ClustersBeforeSelection != 12 || stats.DroppedByCaps != 6 {
		t.Fatalf("unexpected funnel stats: evaluated=%d eligible=%d clusters=%d dropped_by_caps=%d",
			stats.RecentArticlesEvaluated, stats.EligibleArticles, stats.ClustersBeforeSelection, stats.DroppedByCaps)
	}
	if lr, err := st.GetLastRunStats(ctx); err != nil || lr == nil || lr.DroppedByCaps != 6 || lr.ClustersBeforeSelection != 12 {
		t.Fatalf("expected persisted LastRunStats funnel metrics, got (%+v, %v)", lr, err)
	}
	if counter.calls != 6 {
		t.Fatalf("expected pre-summarization trimming to invoke Summarize exactly 6 times (not for trimmed clusters), got %d", counter.calls)
	}

	ed, err := st.GetEdition(ctx, "2026-12-07")
	if err != nil || ed == nil || len(ed.Stories) != 6 {
		t.Fatalf("GetEdition: (%+v, %v)", ed, err)
	}
	counts := make(map[string]int)
	for _, s := range ed.Stories {
		counts[s.PrimaryTopic]++
	}
	if counts["Technology"] != 2 || counts["Finance"] != 1 || counts["Sports > Rugby > NZ All Blacks"] != 2 || counts["World & Science"] != 1 {
		t.Errorf("unexpected balanced topic distribution: %+v", counts)
	}

	// Part 2: Verify offline zero-LLM (extractive) mode produces identical deterministic edition across separate runs.
	runExtractive := func() []string {
		t.Helper()
		ecfg := buildCfg()
		est, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer est.Close()
		if err := est.SeedFromConfig(ctx, ecfg); err != nil {
			t.Fatal(err)
		}
		epipe := pipeline.New(ecfg, est)
		epipe.Fetcher.AllowPrivateNetworks = true
		epipe.Now = func() time.Time { return now }
		if _, err := epipe.RunOnce(ctx); err != nil {
			t.Fatalf("extractive RunOnce: %v", err)
		}
		eed, err := est.GetEdition(ctx, "2026-12-07")
		if err != nil || eed == nil {
			t.Fatalf("extractive GetEdition: (%+v, %v)", eed, err)
		}
		out := make([]string, len(eed.Stories))
		for i, s := range eed.Stories {
			if s.Provider != "extractive" {
				t.Errorf("expected extractive provider, got %q", s.Provider)
			}
			out[i] = s.PrimaryTopic + "|" + s.Title
		}
		return out
	}

	run1 := runExtractive()
	run2 := runExtractive()
	if len(run1) != 6 {
		t.Fatalf("expected 6 extractive stories, got %d (%v)", len(run1), run1)
	}
	for i := range run1 {
		if run1[i] != run2[i] {
			t.Errorf("extractive ordering mismatch at %d: run1=%q run2=%q", i, run1[i], run2[i])
		}
	}
}

type recordingRanker struct {
	provider string
	calls    int
	fn       func(ctx context.Context, topic string, candidates []rank.Candidate) (rank.Result, error)
}

func (r *recordingRanker) Name() string { return r.provider }
func (r *recordingRanker) Rank(ctx context.Context, topic string, candidates []rank.Candidate) (rank.Result, error) {
	r.calls++
	return r.fn(ctx, topic, candidates)
}

type billingCountingSummarizer struct {
	provider   string
	calls      int
	seenTitles []string
}

func (s *billingCountingSummarizer) Name() string { return s.provider }
func (s *billingCountingSummarizer) Summarize(_ context.Context, _ string, articles []store.Article) (summarize.Summary, error) {
	s.calls++
	title := ""
	if len(articles) > 0 {
		title = articles[0].Title
	}
	s.seenTitles = append(s.seenTitles, title)
	return summarize.Summary{
		Title:            title,
		Brief:            "Brief for " + title,
		Detailed:         "Detailed for " + title,
		Provider:         s.provider,
		PromptTokens:     1000,
		CompletionTokens: 250,
		CostUSD:          0.0003,
		CostKnown:        true,
	}, nil
}

func TestPipelineAIRankingPreSummarizationTrimmingAndUsageLedger(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)

	// Feed has 4 distinct Technology stories (cap=2) and 1 Sports story (cap=2, should NOT trigger ranking).
	// The two "fluff" Tech stories repeat multiple Tech keywords so deterministic keyword scoring ranks
	// them #1 and #2, while the two genuinely important Tech stories match only once (#3 and #4).
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/feed.xml" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		pub := func(mins int) string { return now.Add(-time.Duration(mins) * time.Minute).Format(time.RFC1123Z) }
		fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Mixed Feed</title>
<item><title>Top 10 linux kernel docker software listicle</title><link>%s/fluff-1</link><description>Linux kernel docker software shopping tips for beginners.</description><pubDate>%s</pubDate></item>
<item><title>Best linux docker cybersecurity software deals</title><link>%s/fluff-2</link><description>Discounted linux docker cybersecurity software bundles this week.</description><pubDate>%s</pubDate></item>
<item><title>Critical kernel memory bug discovered in production clusters</title><link>%s/important-1</link><description>Upstream maintainers issued an urgent advisory after widespread crashes.</description><pubDate>%s</pubDate></item>
<item><title>Independent audit uncovers widespread cybersecurity supply chain flaw</title><link>%s/important-2</link><description>Researchers documented a coordinated compromise affecting major build pipelines.</description><pubDate>%s</pubDate></item>
<item><title>All Blacks name squad for autumn rugby tour</title><link>%s/sport-1</link><description>New Zealand rugby selectors announced thirty-two players.</description><pubDate>%s</pubDate></item>
</channel></rss>`,
			srv.URL, pub(5),
			srv.URL, pub(10),
			srv.URL, pub(15),
			srv.URL, pub(20),
			srv.URL, pub(25),
		)
	}))
	defer srv.Close()

	buildCfg := func(enableRank bool) *config.Config {
		cfg := config.Default()
		cfg.Storage.SQLitePath = ":memory:"
		cfg.Ingest.FetchArticlePages = false
		cfg.Edition.MaxStoriesPerDay = 10
		cfg.Edition.MaxStoriesPerInterest = 2
		cfg.Edition.AIRanking.Enabled = enableRank
		cfg.Sources = []config.SourceConfig{{Name: "Mixed Feed", URL: srv.URL + "/feed.xml"}}
		cfg.Interests = []config.InterestConfig{
			{Name: "Technology", Keywords: []string{"linux", "kernel", "docker", "software", "cybersecurity"}, Weight: 1.5, MaxStories: 2},
			{Name: "Sports", Keywords: []string{"rugby", "all blacks"}, Weight: 1.5, MaxStories: 2},
		}
		return cfg
	}

	// --- Case 1: Disabled by default -> Pipeline.Ranker is nil and zero impact on deterministic mode ---
	disabledCfg := buildCfg(false)
	stDisabled, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer stDisabled.Close()
	if err := stDisabled.SeedFromConfig(ctx, disabledCfg); err != nil {
		t.Fatal(err)
	}
	pipeDisabled := pipeline.New(disabledCfg, stDisabled)
	if pipeDisabled.Ranker != nil {
		t.Fatalf("expected nil Ranker when edition.ai_ranking.enabled=false, got %T", pipeDisabled.Ranker)
	}

	// --- Case 2: AI Ranking enabled -> promotes important stories, trims BEFORE summarization, records op="rank" ---
	cfg := buildCfg(true)
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SeedFromConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}

	sum := &billingCountingSummarizer{provider: "openai:gpt-4o-mini"}
	rk := &recordingRanker{
		provider: "openai:gpt-4o-mini",
		fn: func(_ context.Context, topic string, cands []rank.Candidate) (rank.Result, error) {
			if topic != "Technology" {
				t.Errorf("unexpected rank call for non-competing topic %q", topic)
			}
			grades := make(map[string]rank.Grade, len(cands))
			for _, c := range cands {
				score := 2.0
				if strings.Contains(c.Title, "Critical kernel memory bug") {
					score = 9.5
				} else if strings.Contains(c.Title, "Independent audit uncovers") {
					score = 8.8
				}
				grades[c.ClusterID] = rank.Grade{
					ClusterID:  c.ClusterID,
					Importance: score,
					Novelty:    score,
					TopicFit:   9.0,
					Score:      score,
					Rationale:  "Editorial test grade",
				}
			}
			return rank.Result{
				Grades:           grades,
				Provider:         "openai:gpt-4o-mini",
				PromptTokens:     600,
				CompletionTokens: 180,
				CostUSD:          0.000198,
				CostKnown:        true,
			}, nil
		},
	}

	pipe := pipeline.New(cfg, st)
	pipe.Fetcher.AllowPrivateNetworks = true
	pipe.Now = func() time.Time { return now }
	pipe.Summarizer = sum
	pipe.Ranker = rk

	stats, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce with AI ranking failed: %v", err)
	}
	if stats.StoriesBuilt != 3 || stats.TopicsRanked != 1 {
		t.Fatalf("expected 3 stories built and 1 topic ranked, got %+v", stats)
	}
	if rk.calls != 1 {
		t.Errorf("expected exactly 1 batch rank call (Technology only), got %d", rk.calls)
	}
	// Crucial: Summarizer must only be called for the 3 surviving stories (2 important Tech + 1 Sports), NOT the 2 trimmed fluff stories!
	if sum.calls != 3 {
		t.Fatalf("expected pre-summarization trimming to call Summarize 3 times, got %d (titles=%v)", sum.calls, sum.seenTitles)
	}
	for _, title := range sum.seenTitles {
		if strings.Contains(title, "listicle") || strings.Contains(title, "deals") {
			t.Errorf("fluff story %q should have been trimmed before summarization", title)
		}
	}

	ed, err := st.GetEdition(ctx, "2026-12-07")
	if err != nil || ed == nil || len(ed.Stories) != 3 {
		t.Fatalf("GetEdition: (%+v, %v)", ed, err)
	}
	if !strings.Contains(ed.Stories[0].Title, "Critical kernel memory bug") {
		t.Errorf("expected top AI-graded story first in edition, got %q", ed.Stories[0].Title)
	}

	// Verify ai_usage ledger records both operation="rank" and operation="summarize" combined in monthly summary.
	rankRows, err := st.ListAIUsage(ctx, store.AIUsageListOptions{Operation: store.AIUsageOpRank})
	if err != nil {
		t.Fatalf("ListAIUsage(rank): %v", err)
	}
	if len(rankRows) != 1 {
		t.Fatalf("expected 1 ai_usage row with operation=rank, got %d (%+v)", len(rankRows), rankRows)
	}
	if rankRows[0].Provider != "openai" || rankRows[0].Model != "gpt-4o-mini" ||
		rankRows[0].PromptTokens != 600 || rankRows[0].CompletionTokens != 180 ||
		rankRows[0].StoryID != nil || !rankRows[0].CostKnown {
		t.Errorf("unexpected rank ai_usage row: %+v", rankRows[0])
	}

	summary, err := st.GetAIUsageSummary(ctx, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatalf("GetAIUsageSummary: %v", err)
	}
	// 1 rank call (600/180) + 3 summarize calls (3000/750) = 4 calls, 3600 prompt, 930 completion.
	if summary.CallCount != 4 || summary.PromptTokens != 3600 || summary.CompletionTokens != 930 {
		t.Errorf("unexpected combined AIUsageSummary: %+v", summary)
	}
	ops := make(map[string]int)
	for _, b := range summary.Breakdown {
		ops[b.Operation] = b.CallCount
	}
	if ops[store.AIUsageOpRank] != 1 || ops[store.AIUsageOpSummarize] != 3 {
		t.Errorf("expected breakdown with rank=1 and summarize=3, got %+v", ops)
	}

	// --- Case 3: Ranker fails with partial JSON after billing tokens -> graceful deterministic fallback + usage still recorded ---
	stFallback, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer stFallback.Close()
	if err := stFallback.SeedFromConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}

	sumFallback := &billingCountingSummarizer{provider: "openai:gpt-4o-mini"}
	failRanker := &recordingRanker{
		provider: "openai:gpt-4o-mini",
		fn: func(_ context.Context, _ string, _ []rank.Candidate) (rank.Result, error) {
			return rank.Result{
				Provider:         "openai:gpt-4o-mini",
				PromptTokens:     550,
				CompletionTokens: 95,
				CostUSD:          0.0001395,
				CostKnown:        true,
			}, errors.New("partial ranking response: graded 1 of 4 candidates")
		},
	}
	pipeFallback := pipeline.New(cfg, stFallback)
	pipeFallback.Fetcher.AllowPrivateNetworks = true
	pipeFallback.Now = func() time.Time { return now }
	pipeFallback.Summarizer = sumFallback
	pipeFallback.Ranker = failRanker

	fbStats, err := pipeFallback.RunOnce(ctx)
	if err != nil {
		t.Fatalf("expected RunOnce to succeed via deterministic fallback on ranker error, got %v", err)
	}
	if fbStats.StoriesBuilt != 3 || fbStats.TopicsRanked != 0 {
		t.Errorf("unexpected fallback stats: %+v", fbStats)
	}
	// Deterministic fallback picks the 2 high-keyword fluff Tech stories + 1 Sports story.
	fbEd, err := stFallback.GetEdition(ctx, "2026-12-07")
	if err != nil || fbEd == nil || len(fbEd.Stories) != 3 {
		t.Fatalf("fallback GetEdition: (%+v, %v)", fbEd, err)
	}
	if !strings.Contains(fbEd.Stories[0].Title, "listicle") && !strings.Contains(fbEd.Stories[0].Title, "deals") {
		t.Errorf("expected deterministic fallback top story to be high-keyword article, got %q", fbEd.Stories[0].Title)
	}
	// Even on fallback, the billed rank attempt must be recorded under operation="rank".
	fbRankRows, err := stFallback.ListAIUsage(ctx, store.AIUsageListOptions{Operation: store.AIUsageOpRank})
	if err != nil || len(fbRankRows) != 1 || fbRankRows[0].PromptTokens != 550 {
		t.Fatalf("expected billed failed rank call recorded in ai_usage, got rows=%+v err=%v", fbRankRows, err)
	}
	if fbStats.AIFallbacks != 1 || fbStats.AIStatus.FallbackCount != 1 {
		t.Errorf("expected 1 AI fallback recorded for failed ranker, got stats=%+v", fbStats)
	}
	lr, err := stFallback.GetLastRunStats(ctx)
	if err != nil || lr == nil || lr.AI == nil || lr.AI.FallbackCount != 1 || len(lr.AI.Fallbacks) != 1 || lr.AI.Fallbacks[0].Operation != store.AIUsageOpRank {
		t.Fatalf("expected persisted LastRunStats.AI rank fallback diagnostic, got (%+v, %v)", lr, err)
	}
}

type failingEmbedderStub struct {
	name string
	err  error
}

func (f *failingEmbedderStub) Name() string { return f.name }
func (f *failingEmbedderStub) Embed(_ context.Context, _ []string) ([][]float32, error) {
	return nil, f.err
}

func TestPipelinePersistsAIFallbackDiagnosticsAndRedactsSecrets(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)

	const secretKey = "custom-pipeline-secret-token-778899"
	t.Setenv("OPENLEDE_AI_API_KEY", secretKey)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Wire</title>
<item>
  <title>Linux kernel improves SQLite concurrency</title>
  <link>%s/a1</link>
  <description>Detailed Linux kernel and SQLite benchmark findings published today.</description>
  <pubDate>%s</pubDate>
</item>
<item>
  <title>Linux Wayland compositor reduces frame latency</title>
  <link>%s/a2</link>
  <description>Open source Linux Wayland compositor update cuts display latency.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, srv.URL, now.Add(-30*time.Minute).Format(time.RFC1123Z), srv.URL, now.Add(-20*time.Minute).Format(time.RFC1123Z))
		case "/a1", "/a2":
			fmt.Fprint(w, `<html><body><article><p>Linux engineering teams published benchmarks showing faster SQLite and Wayland performance across self-hosted deployments.</p></article></body></html>`)
		case "/v1/chat/completions":
			http.Error(w, fmt.Sprintf(`{"error":{"message":"Invalid key %s at https://api.openai.com/v1?api_key=%s"}}`, secretKey, secretKey), http.StatusUnauthorized)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Storage.SQLitePath = ":memory:"
	cfg.Edition.MaxStoriesPerInterest = 1
	cfg.Summarizer = config.SummarizerConfig{
		Provider:        "openai",
		Endpoint:        srv.URL + "/v1",
		Model:           "gpt-4o-mini",
		APIKeyEnv:       "OPENLEDE_AI_API_KEY",
		FallbackToLocal: true,
		DetailLevel:     config.DetailLevelStandard,
	}
	cfg.Edition.AIRanking = config.AIRankingConfig{
		Enabled: true,
	}
	cfg.Sources = []config.SourceConfig{{Name: "Wire", URL: srv.URL + "/feed.xml"}}
	cfg.Interests = []config.InterestConfig{{Name: "Technology", Keywords: []string{"linux", "sqlite", "wayland"}, Weight: 1.5}}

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
	pipe.Embedder = &failingEmbedderStub{
		name: "openai:text-embedding-3-small",
		err:  fmt.Errorf("http 401: invalid bearer %s", secretKey),
	}

	stats, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce should succeed via fallbacks, got err=%v", err)
	}
	if stats.StoriesBuilt != 1 {
		t.Fatalf("expected 1 story built via extractive fallback, got %d", stats.StoriesBuilt)
	}
	// Expect 3 fallback diagnostics: embed (1), rank (1), summarize (1).
	if stats.AIFallbacks != 3 || stats.AIStatus.FallbackCount != 3 {
		t.Fatalf("expected 3 AI fallbacks (embed+rank+summarize), got %+v", stats.AIStatus)
	}

	lr, err := st.GetLastRunStats(ctx)
	if err != nil || lr == nil || lr.AI == nil {
		t.Fatalf("GetLastRunStats missing AI diagnostics: (%+v, %v)", lr, err)
	}
	if lr.AI.Summarizer != "openai:gpt-4o-mini" || lr.AI.Ranker != "openai:gpt-4o-mini" || lr.AI.Embedder != "openai:text-embedding-3-small" {
		t.Errorf("unexpected configured AI providers in LastRunStats: %+v", lr.AI)
	}
	if lr.AI.FallbackCount != 3 || len(lr.AI.Fallbacks) != 3 {
		t.Fatalf("expected 3 per-operation fallback entries, got %+v", lr.AI.Fallbacks)
	}
	rawJSON, _ := json.Marshal(lr.AI)
	if strings.Contains(string(rawJSON), secretKey) {
		t.Fatalf("persisted LastRunStats.AI leaked secret key: %s", string(rawJSON))
	}
	if !strings.Contains(string(rawJSON), "[REDACTED]") {
		t.Errorf("expected redacted marker in persisted AI diagnostics: %s", string(rawJSON))
	}
}

func TestPipelineRescorePreservesBodyMatchAndReplacesBoilerplateExcerpts(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 11, 30, 0, 0, time.UTC)

	const feedETag = `"feed-body-match-v1"`
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed.xml":
			if r.Header.Get("If-None-Match") == feedETag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/rss+xml")
			w.Header().Set("ETag", feedETag)
			fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Aggregator Feed</title>
<item>
  <title>PgBouncer 1.26.2 released with security fixes</title>
  <link>%s/pgbouncer</link>
  <description>Comments</description>
  <pubDate>%s</pubDate>
</item>
<item>
  <title>Weekend recap from Cincinnati</title>
  <link>%s/bengals-recap</link>
  <description>Article URL: %s/bengals-recap Comments URL: https://news.ycombinator.com/item?id=999 Points: 50 # Comments: 12</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, srv.URL, now.Add(-2*time.Hour).Format(time.RFC1123Z), srv.URL, srv.URL, now.Add(-1*time.Hour).Format(time.RFC1123Z))
		case "/pgbouncer":
			// Keyword "database" appears only after the first 400 characters so it is NOT in the stored excerpt!
			padding := strings.Repeat("The maintenance release includes numerous connection pooler stability improvements and authentication updates. ", 6)
			fmt.Fprintf(w, `<html><body><article><p>%s</p><p>Administrators running production database clusters should upgrade promptly.</p></article></body></html>`, padding)
		case "/bengals-recap":
			padding := strings.Repeat("Sunday afternoon weather brought heavy winds across the riverfront stadium during the late quarter drive. ", 6)
			fmt.Fprintf(w, `<html><body><article><p>%s</p><p>The Cincinnati Bengals secured a dramatic victory in the final minute.</p></article></body></html>`, padding)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Storage.SQLitePath = ":memory:"
	cfg.Sources = []config.SourceConfig{{Name: "Aggregator Feed", URL: srv.URL + "/feed.xml"}} // AllowFullCopy=false
	cfg.Interests = []config.InterestConfig{
		{Name: "Technology", Keywords: []string{"database"}, Weight: 1.5},
		{
			Name:     "Sports",
			Keywords: []string{"championship"},
			Weight:   1.0,
			Children: []config.InterestConfig{
				{Name: "Cincinnati Bengals", Keywords: []string{"cincinnati bengals"}, Weight: 1.9},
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
	pipe.Now = func() time.Time { return now }

	// Pass 1: Step 4 must use transient full text so body-only matches are NOT wiped to 0,
	// boilerplate excerpts ("Comments", "Article URL: ...") are replaced with real lead snippets,
	// and FullText remains empty in SQLite for non-CC sources.
	stats1, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Pass 1 RunOnce failed: %v", err)
	}
	if stats1.StoriesBuilt != 2 {
		t.Fatalf("Pass 1 expected 2 stories (body-only matches must survive Step 4), got %+v", stats1)
	}

	ed1, err := st.GetEdition(ctx, "2026-12-14")
	if err != nil || ed1 == nil || len(ed1.Stories) != 2 {
		t.Fatalf("GetEdition after Pass 1 unexpected: ed=%+v err=%v", ed1, err)
	}
	for _, stry := range ed1.Stories {
		art := stry.Articles[0]
		if art.FullText != "" {
			t.Errorf("non-CC article %q leaked FullText into SQLite", art.Title)
		}
		if art.Excerpt == "Comments" || strings.HasPrefix(art.Excerpt, "Article URL:") || len(art.Excerpt) < 50 {
			t.Errorf("expected boilerplate excerpt replaced for %q, got %q", art.Title, art.Excerpt)
		}
		if art.RelevanceScore < 1.0 {
			t.Errorf("expected preserved relevance score >= 1.0 for %q, got %v", art.Title, art.RelevanceScore)
		}
	}

	// Pass 2: Feed returns 304 Not Modified (no transient full text in memory).
	// Previously matched body-only articles must still survive Step 4 rescore!
	now = now.Add(2 * time.Hour)
	stats2, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Pass 2 RunOnce failed: %v", err)
	}
	if stats2.SourcesNotModified != 1 || stats2.StoriesBuilt != 2 {
		t.Fatalf("Pass 2 (304) expected 2 stories preserved, got %+v", stats2)
	}

	// Pass 3: Pausing Technology must immediately drop the PgBouncer body-matched article
	// while keeping the active Cincinnati Bengals story.
	flat, err := st.ListInterestsFlat(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	var techID int64
	for _, it := range flat {
		if it.Path == "Technology" {
			techID = it.ID
			break
		}
	}
	if techID == 0 {
		t.Fatalf("Technology interest not found")
	}
	if found, err := st.SetInterestEnabled(ctx, techID, false); err != nil || !found {
		t.Fatalf("SetInterestEnabled(false): found=%v err=%v", found, err)
	}
	now = now.Add(1 * time.Hour)
	stats3, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("Pass 3 RunOnce failed: %v", err)
	}
	if stats3.StoriesBuilt != 1 {
		t.Fatalf("Pass 3 expected 1 story after pausing Technology, got %+v", stats3)
	}
	ed3, err := st.GetEdition(ctx, "2026-12-14")
	if err != nil || ed3 == nil || len(ed3.Stories) != 1 || ed3.Stories[0].PrimaryTopic != "Sports > Cincinnati Bengals" {
		t.Fatalf("Pass 3 expected only Cincinnati Bengals story, got %+v (err=%v)", ed3, err)
	}
}

func TestPipelineRescoreHonorsExcerptExclusionAndGeneralMatchFallback(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 11, 30, 0, 0, time.UTC)

	const feedETag = `"feed-excl-general-v1"`
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed.xml":
			if r.Header.Get("If-None-Match") == feedETag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/rss+xml")
			w.Header().Set("ETag", feedETag)
			fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Open Wire</title>
<item>
  <title>Weekend stadium notebook</title>
  <link>%s/notebook</link>
  <description>Coverage of Sunday stadium attendance and exhibition soccer friendlies across town.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, srv.URL, now.Add(-1*time.Hour).Format(time.RFC1123Z))
		case "/notebook":
			padding := strings.Repeat("Fans gathered early outside the gates ahead of kickoff with crisp winter air. ", 6)
			fmt.Fprintf(w, `<html><body><article><p>%s</p><p>The Cincinnati Bengals wrapped up their final home stand.</p></article></body></html>`, padding)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Storage.SQLitePath = ":memory:"
	cfg.Edition.IncludeGeneralMatch = true
	cfg.Edition.MinRelevanceScore = 1.0
	cfg.Sources = []config.SourceConfig{{Name: "Open Wire", URL: srv.URL + "/feed.xml"}}
	cfg.Interests = []config.InterestConfig{
		{Name: "Cincinnati Bengals", Keywords: []string{"cincinnati bengals"}, Weight: 1.0}, // body match = 1.0 == MinRelevanceScore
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

	// Pass 1: body match scores 1.0 under "Cincinnati Bengals".
	if _, err := pipe.RunOnce(ctx); err != nil {
		t.Fatalf("Pass 1 RunOnce: %v", err)
	}
	ed1, err := st.GetEdition(ctx, "2026-12-14")
	if err != nil || ed1 == nil || len(ed1.Stories) != 1 || ed1.Stories[0].PrimaryTopic != "Cincinnati Bengals" {
		t.Fatalf("Pass 1 expected Cincinnati Bengals story, got %+v (err=%v)", ed1, err)
	}

	// Pass 2 (304): IncludeGeneralMatch=true must NOT replace "Cincinnati Bengals" (score 1.0)
	// with "General" (score 1.0) or append "General" into MatchedTopics.
	now = now.Add(1 * time.Hour)
	if _, err := pipe.RunOnce(ctx); err != nil {
		t.Fatalf("Pass 2 RunOnce: %v", err)
	}
	ed2, err := st.GetEdition(ctx, "2026-12-14")
	if err != nil || ed2 == nil || len(ed2.Stories) != 1 || ed2.Stories[0].PrimaryTopic != "Cincinnati Bengals" {
		t.Fatalf("Pass 2 (304) expected preserved Cincinnati Bengals topic, got %+v (err=%v)", ed2, err)
	}
	for _, topic := range ed2.Stories[0].Articles[0].MatchedTopics {
		if topic == "General" {
			t.Fatalf("Pass 2 must not merge General fallback into real MatchedTopics: %+v", ed2.Stories[0].Articles[0].MatchedTopics)
		}
	}

	// Pass 3 (304): Adding an exclude keyword ("soccer") that appears in the stored excerpt
	// must veto "Cincinnati Bengals" (falling back to "General" only because IncludeGeneralMatch=true).
	flat, err := st.ListInterestsFlat(ctx, false)
	if err != nil || len(flat) != 1 {
		t.Fatalf("ListInterestsFlat: (%+v, %v)", flat, err)
	}
	if err := st.UpdateInterest(ctx, flat[0].ID, flat[0].Name, flat[0].Keywords, []string{"soccer"}, flat[0].Weight, 0); err != nil {
		t.Fatalf("UpdateInterest add exclude: %v", err)
	}
	now = now.Add(1 * time.Hour)
	if _, err := pipe.RunOnce(ctx); err != nil {
		t.Fatalf("Pass 3 RunOnce: %v", err)
	}
	ed3, err := st.GetEdition(ctx, "2026-12-14")
	if err != nil || ed3 == nil || len(ed3.Stories) != 1 || ed3.Stories[0].PrimaryTopic != "General" {
		t.Fatalf("Pass 3 expected excerpt exclusion to veto Cincinnati Bengals (falling back to General), got %+v (err=%v)", ed3, err)
	}
}
