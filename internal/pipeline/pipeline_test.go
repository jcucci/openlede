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
