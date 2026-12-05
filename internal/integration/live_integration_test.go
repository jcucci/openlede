//go:build integration

package integration_test

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/embed"
	"github.com/jcucci/openlede/internal/ingest"
	"github.com/jcucci/openlede/internal/paywall"
	"github.com/jcucci/openlede/internal/pipeline"
	"github.com/jcucci/openlede/internal/store"
	"github.com/jcucci/openlede/internal/summarize"
)

// TestIntegrationStarterFeeds fetches the live starter feeds configured in config.example.yaml,
// verifies RSS/Atom parsing, and samples article pages to validate readable text extraction,
// paywall detection, configured open-license handling, and HTML/JSON-LD open-license auto-detection.
//
// Optional environment variables:
//   - OPENLEDE_INTEGRATION_CONFIG: path to an alternate config YAML (defaults to config.example.yaml)
//   - OPENLEDE_INTEGRATION_SOURCE: comma-separated case-insensitive filter of source names/URLs
func TestIntegrationStarterFeeds(t *testing.T) {
	cfg, cfgPath := loadIntegrationConfig(t, os.Getenv)
	sources := filterSources(cfg.Sources, os.Getenv("OPENLEDE_INTEGRATION_SOURCE"))
	if len(sources) == 0 {
		t.Fatalf("no sources matched in %s (OPENLEDE_INTEGRATION_SOURCE=%q)", cfgPath, os.Getenv("OPENLEDE_INTEGRATION_SOURCE"))
	}

	fetcher := ingest.NewFetcher(cfg.Ingest.UserAgent, 20*time.Second)
	detector := paywall.NewDetector(cfg.Paywall.EffectiveBlockedDomains(), cfg.Paywall.AllowedCopyLicenses)

	var (
		openPublishersTested atomic.Int32
		pageAutoOpenDetected atomic.Int32
	)

	for _, src := range sources {
		src := src
		t.Run(src.Name, func(t *testing.T) {
			expect := classifySource(src)
			if expect == expectOpenPublisher {
				openPublishersTested.Add(1)
			}

			feedCtx, feedCancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer feedCancel()

			res, err := fetcher.FetchSourceConditional(feedCtx, ingest.SourceSpec{
				Name:     src.Name,
				URL:      src.URL,
				Kind:     src.Kind,
				MaxItems: 10,
			})
			if err != nil {
				t.Fatalf("fetch feed %q (%s): %v", src.Name, src.URL, err)
			}
			if res.StatusCode < 200 || res.StatusCode >= 300 {
				t.Fatalf("feed %q returned HTTP %d", src.Name, res.StatusCode)
			}
			if len(res.Items) == 0 {
				t.Fatalf("feed %q (%s) returned 0 items", src.Name, src.URL)
			}

			for i, item := range res.Items {
				if strings.TrimSpace(item.Title) == "" {
					t.Errorf("item[%d] has empty title", i)
				}
				if _, err := ingest.ValidateHTTPURL(item.URL); err != nil {
					t.Errorf("item[%d] has invalid URL %q: %v", i, item.URL, err)
				}
				if canonical := ingest.CanonicalizeURL(item.URL); canonical == "" {
					t.Errorf("item[%d] canonicalized to empty string for %q", i, item.URL)
				}
			}

			t.Logf("feed=%q class=%s status=%d items=%d etag=%t last_modified=%t sample_title=%q",
				src.Name, expect, res.StatusCode, len(res.Items),
				res.ETag != "", res.LastModified != "", res.Items[0].Title)

			maxSamples := 3
			if expect == expectLinkAggregator {
				maxSamples = 5
			}
			if len(res.Items) < maxSamples {
				maxSamples = len(res.Items)
			}

			var (
				freeCount         int
				readableFreeCount int
				allowCopyCount    int
				paywalledCount    int
				blockedCount      int
				unknownCount      int
				fetchErrCount     int
			)

			for i := 0; i < maxSamples; i++ {
				item := res.Items[i]
				if detector.IsBlockedURL(item.URL) {
					blockedCount++
					t.Logf("  sample[%d] blocked-domain url=%s title=%q", i, item.URL, ingest.Truncate(item.Title, 80))
					continue
				}

				pageCtx, pageCancel := context.WithTimeout(context.Background(), 20*time.Second)
				body, code, finalURL, err := fetcher.Get(pageCtx, item.URL)
				pageCancel()

				if finalURL == "" {
					finalURL = item.URL
				}
				if detector.IsBlockedURL(finalURL) {
					blockedCount++
					t.Logf("  sample[%d] blocked-redirect final=%s title=%q", i, finalURL, ingest.Truncate(item.Title, 80))
					continue
				}
				if err != nil {
					if code == 402 {
						paywalledCount++
					} else {
						fetchErrCount++
					}
					t.Logf("  sample[%d] fetch-error code=%d err=%v url=%s", i, code, err, item.URL)
					continue
				}

				htmlBody := string(body)
				verdict := detector.Analyze(finalURL, code, htmlBody, src.License, src.AllowFullCopy)
				pageOnly := detector.Analyze(finalURL, code, htmlBody, "", false)

				analysisText := item.Content
				if len(verdict.ExtractedText) > len(analysisText) {
					analysisText = verdict.ExtractedText
				}

				t.Logf("  sample[%d] status=%s reason=%q cfg_license=%q cfg_allow_copy=%t page_license=%q page_allow_copy=%t extracted_chars=%d feed_chars=%d url=%s",
					i, verdict.Status, verdict.Reason, verdict.License, verdict.AllowCopy,
					pageOnly.License, pageOnly.AllowCopy, len(verdict.ExtractedText), len(item.Content), finalURL)

				if pageOnly.Status == paywall.StatusFree && pageOnly.AllowCopy && pageOnly.License != "" {
					pageAutoOpenDetected.Add(1)
				}

				switch verdict.Status {
				case paywall.StatusFree:
					freeCount++
					if len(analysisText) >= 100 {
						readableFreeCount++
					}
					if verdict.AllowCopy {
						allowCopyCount++
					}
					if expect == expectOpenPublisher {
						if !verdict.AllowCopy {
							t.Errorf("open publisher %q sample[%d] (%s): expected AllowCopy=true", src.Name, i, finalURL)
						}
						if !detector.IsCopyAllowed(verdict.License) {
							t.Errorf("open publisher %q sample[%d] (%s): license %q not in allowed copy licenses", src.Name, i, finalURL, verdict.License)
						}
					}
					if expect == expectStandardPublisher && verdict.AllowCopy {
						t.Errorf("standard publisher %q sample[%d] (%s): unexpected false-positive AllowCopy=true (detected license=%q)", src.Name, i, finalURL, verdict.License)
					}
				case paywall.StatusPaywalled:
					paywalledCount++
				default:
					unknownCount++
				}
			}

			t.Logf("summary feed=%q free=%d readable_free=%d allow_copy=%d paywalled=%d blocked=%d unknown=%d fetch_err=%d",
				src.Name, freeCount, readableFreeCount, allowCopyCount, paywalledCount, blockedCount, unknownCount, fetchErrCount)

			switch expect {
			case expectOpenPublisher:
				if readableFreeCount == 0 {
					t.Errorf("open publisher %q: expected at least 1 readable free article (>=100 chars), got 0 (free=%d, fetch_err=%d)", src.Name, freeCount, fetchErrCount)
				}
				if allowCopyCount == 0 {
					t.Errorf("open publisher %q: expected at least 1 AllowCopy=true article, got 0", src.Name)
				}
			case expectStandardPublisher:
				if readableFreeCount == 0 {
					t.Errorf("standard publisher %q: expected at least 1 readable free article (>=100 chars), got 0 (free=%d, paywalled=%d, fetch_err=%d)", src.Name, freeCount, paywalledCount, fetchErrCount)
				}
			case expectLinkAggregator:
				classified := freeCount + paywalledCount + blockedCount + unknownCount
				if classified == 0 {
					t.Errorf("link aggregator %q: expected at least 1 sampled link to be fetched or classified (fetch_err=%d)", src.Name, fetchErrCount)
				}
			}
		})
	}

	if openPublishersTested.Load() > 0 && pageAutoOpenDetected.Load() == 0 {
		t.Errorf("expected HTML/JSON-LD open-license auto-detection (without source config override) to detect a permitted CC license on at least 1 sampled open-publisher page")
	}
}

// TestIntegrationPaywallBlocklist validates config.example.yaml paywall rules against
// known paywalled domains and the open starter publishers.
func TestIntegrationPaywallBlocklist(t *testing.T) {
	cfg, _ := loadIntegrationConfig(t, os.Getenv)
	detector := paywall.NewDetector(cfg.Paywall.EffectiveBlockedDomains(), cfg.Paywall.AllowedCopyLicenses)

	blockedURLs := []string{
		"https://www.nytimes.com/2026/01/01/world/example.html",
		"https://www.wsj.com/articles/example-story",
		"https://www.ft.com/content/example",
		"https://www.economist.com/science-and-technology/example",
		"https://www.bloomberg.com/news/articles/example",
	}
	for _, u := range blockedURLs {
		if !detector.IsBlockedURL(u) {
			t.Errorf("expected %s to be blocked by default paywall blocklist", u)
		}
		verdict := detector.Analyze(u, 200, "<html><body><p>Preview</p></body></html>", "", false)
		if verdict.Status != paywall.StatusPaywalled {
			t.Errorf("Analyze(%s) status = %q, want %q", u, verdict.Status, paywall.StatusPaywalled)
		}
	}

	allowedURLs := []string{
		"https://en.wikinews.org/wiki/Main_Page",
		"https://www.rnz.co.nz/news/sport",
		"https://www.bbc.co.uk/sport/rugby-union",
		"https://www.npr.org/sections/news/",
		"https://theconversation.com/global",
	}
	for _, u := range allowedURLs {
		if detector.IsBlockedURL(u) {
			t.Errorf("expected starter publisher %s not to be blocked", u)
		}
	}
}

// TestIntegrationPipelineEndToEnd runs a bounded live ingestion pass through SQLite,
// verifying story clustering, edition persistence, and the AllowCopy full-text storage invariant.
func TestIntegrationPipelineEndToEnd(t *testing.T) {
	cfg, _ := loadIntegrationConfig(t, os.Getenv)
	selected := selectPipelineStarterSources(cfg.Sources, os.Getenv("OPENLEDE_INTEGRATION_SOURCE"))
	if len(selected) == 0 {
		t.Fatal("no starter sources available for pipeline integration test")
	}

	cfg.Storage.SQLitePath = ":memory:"
	cfg.Sources = selected
	cfg.Ingest.MaxItemsPerFeed = 3
	cfg.Ingest.MaxArticleAgeHours = 24 * 30
	cfg.Ingest.TimeoutSeconds = 20
	cfg.Ingest.Concurrency = 3
	cfg.Edition.IncludeGeneralMatch = true
	cfg.Summarizer.Provider = "extractive"
	cfg.Embeddings.Enabled = false

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open in-memory store: %v", err)
	}
	defer st.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if err := st.SeedFromConfig(ctx, cfg); err != nil {
		t.Fatalf("seed store from config: %v", err)
	}

	pipe := pipeline.New(cfg, st)
	stats, err := pipe.RunOnce(ctx)
	if err != nil {
		t.Fatalf("pipeline RunOnce failed: %v", err)
	}

	t.Logf("pipeline stats: date=%s fetched=%d failed=%d ingested=%d paywalled=%d fetch_err=%d stories=%d duration=%s",
		stats.EditionDate, stats.SourcesFetched, stats.SourcesFailed, stats.ArticlesIngest,
		stats.PaywalledSkip, stats.FetchErrorSkip, stats.StoriesBuilt, stats.Duration.Round(time.Millisecond))

	if stats.SourcesFetched == 0 {
		t.Fatalf("expected at least 1 source fetched, got 0 (failed=%d)", stats.SourcesFailed)
	}
	if stats.ArticlesIngest == 0 {
		t.Fatalf("expected at least 1 article ingested, got 0")
	}
	if stats.StoriesBuilt == 0 {
		t.Fatalf("expected at least 1 story built, got 0")
	}

	ed, err := st.GetEdition(ctx, stats.EditionDate)
	if err != nil || ed == nil {
		t.Fatalf("load persisted edition %s: ed=%v err=%v", stats.EditionDate, ed, err)
	}
	if len(ed.Stories) == 0 {
		t.Fatalf("expected persisted stories in edition %s", stats.EditionDate)
	}

	var openStored, restrictedStored int
	for _, story := range ed.Stories {
		if strings.TrimSpace(story.Title) == "" || strings.TrimSpace(story.BriefSummary) == "" {
			t.Errorf("story %d missing title or brief summary: %+v", story.ID, story)
		}
		for _, art := range story.Articles {
			if art.AllowCopy {
				openStored++
				if strings.TrimSpace(art.License) == "" {
					t.Errorf("AllowCopy article %q missing license metadata", art.CanonicalURL)
				}
			} else {
				restrictedStored++
				if art.FullText != "" {
					t.Errorf("copyrighted article %q (AllowCopy=false) unexpectedly persisted %d chars of FullText", art.CanonicalURL, len(art.FullText))
				}
			}
		}
	}
	t.Logf("persisted edition stories=%d open_copy_articles=%d metadata_only_articles=%d",
		len(ed.Stories), openStored, restrictedStored)
}

// TestIntegrationOllamaSummarization exercises Ollama's /api/chat JSON summarization pipeline
// with FallbackToLocal disabled so prompt quality and strict JSON output are verified directly.
//
// Configure via:
//   - OPENLEDE_AI_ENDPOINT or OPENLEDE_OLLAMA_ENDPOINT (default probe: http://127.0.0.1:11434)
//   - OPENLEDE_AI_MODEL or OPENLEDE_OLLAMA_MODEL (default: llama3.2 or first installed chat model)
//   - OPENLEDE_OLLAMA_TIMEOUT (default: 120s)
//   - OPENLEDE_INTEGRATION_REQUIRE_OLLAMA=1 to fail instead of skip if Ollama is unavailable
func TestIntegrationOllamaSummarization(t *testing.T) {
	target, err := resolveOllamaSummarizerTarget(context.Background(), os.Getenv, nil)
	if err != nil {
		t.Fatalf("%v", err)
	}
	if target.SkipReason != "" {
		t.Skip(target.SkipReason)
	}

	topic, articles := loadArticlesForOllamaTest(t)

	sum := summarize.New(config.SummarizerConfig{
		Provider:        "ollama",
		FallbackToLocal: false,
		Endpoint:        target.Endpoint,
		Model:           target.Model,
		TimeoutSeconds:  timeoutSecondsCeil(target.Timeout),
	})

	ctx, cancel := context.WithTimeout(context.Background(), target.Timeout)
	defer cancel()

	start := time.Now()
	res, err := sum.Summarize(ctx, topic, articles)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Ollama Summarize(%s, model=%s) failed after %s: %v", target.Endpoint, target.Model, elapsed.Round(time.Millisecond), err)
	}

	expectedProvider := "ollama:" + target.Model
	if err := validateSummaryQuality(res, expectedProvider); err != nil {
		t.Fatalf("Ollama summary failed quality check: %v\nsummary=%+v", err, res)
	}

	t.Logf("Ollama summarization OK (endpoint=%s model=%s latency=%s articles=%d)",
		target.Endpoint, target.Model, elapsed.Round(time.Millisecond), len(articles))
	t.Logf("  Title:    %s", res.Title)
	t.Logf("  Brief:    %s", res.Brief)
	t.Logf("  Detailed: %s", res.Detailed)
}

// TestIntegrationOllamaEmbeddings optionally exercises Ollama's /api/embed endpoint
// when an embedding model (e.g. nomic-embed-text) is configured or installed locally.
func TestIntegrationOllamaEmbeddings(t *testing.T) {
	target, err := resolveOllamaEmbedTarget(context.Background(), os.Getenv, nil)
	if err != nil {
		t.Fatalf("%v", err)
	}
	if target.SkipReason != "" {
		t.Skip(target.SkipReason)
	}

	emb := embed.New(config.EmbeddingsConfig{
		Enabled:        true,
		Provider:       "ollama",
		Endpoint:       target.Endpoint,
		Model:          target.Model,
		TimeoutSeconds: timeoutSecondsCeil(target.Timeout),
	})
	if emb == nil {
		t.Fatal("embed.New returned nil for enabled ollama provider")
	}

	inputs := []string{
		"All Blacks defeat Ireland 24-21 in Eden Park rugby union test match",
		"New Zealand rugby team beats Ireland by three points in Auckland test",
		"Linux kernel 6.19 improves Wayland desktop frame pacing and SQLite IO",
	}

	ctx, cancel := context.WithTimeout(context.Background(), target.Timeout)
	defer cancel()

	start := time.Now()
	vecs, err := emb.Embed(ctx, inputs)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Ollama Embed(%s, model=%s) failed after %s: %v", target.Endpoint, target.Model, elapsed.Round(time.Millisecond), err)
	}
	if len(vecs) != len(inputs) {
		t.Fatalf("got %d vectors, want %d", len(vecs), len(inputs))
	}
	dim := len(vecs[0])
	if dim == 0 {
		t.Fatal("received zero-dimension embedding vector")
	}
	for i, v := range vecs {
		if len(v) != dim {
			t.Fatalf("vector[%d] dim=%d, want %d", i, len(v), dim)
		}
	}

	simRelated := embed.CosineSimilarity(vecs[0], vecs[1])
	simUnrelated := embed.CosineSimilarity(vecs[0], vecs[2])
	t.Logf("Ollama embeddings OK (endpoint=%s model=%s dim=%d latency=%s sim_related=%.4f sim_unrelated=%.4f)",
		target.Endpoint, target.Model, dim, elapsed.Round(time.Millisecond), simRelated, simUnrelated)

	if simRelated <= simUnrelated {
		t.Errorf("expected related headlines similarity (%.4f) > unrelated similarity (%.4f)", simRelated, simUnrelated)
	}
}

func selectPipelineStarterSources(sources []config.SourceConfig, rawFilter string) []config.SourceConfig {
	filtered := filterSources(sources, rawFilter)
	if strings.TrimSpace(rawFilter) != "" {
		return filtered
	}
	var openSrc, stdSrc *config.SourceConfig
	for i := range filtered {
		src := filtered[i]
		switch classifySource(src) {
		case expectOpenPublisher:
			if openSrc == nil {
				copySrc := src
				openSrc = &copySrc
			}
		case expectStandardPublisher:
			if stdSrc == nil {
				copySrc := src
				stdSrc = &copySrc
			}
		}
	}
	var out []config.SourceConfig
	if openSrc != nil {
		out = append(out, *openSrc)
	}
	if stdSrc != nil {
		out = append(out, *stdSrc)
	}
	if len(out) == 0 && len(filtered) > 0 {
		return filtered[:1]
	}
	return out
}

func loadArticlesForOllamaTest(t *testing.T) (string, []store.Article) {
	t.Helper()
	if !parseEnvBool(os.Getenv("OPENLEDE_INTEGRATION_OFFLINE_OLLAMA")) {
		cfg, _ := loadIntegrationConfig(t, os.Getenv)
		fetcher := ingest.NewFetcher(cfg.Ingest.UserAgent, 15*time.Second)
		detector := paywall.NewDetector(cfg.Paywall.EffectiveBlockedDomains(), cfg.Paywall.AllowedCopyLicenses)

		// Honor OPENLEDE_INTEGRATION_SOURCE when set; otherwise prefer an open-licensed publisher first.
		candidates := filterSources(cfg.Sources, os.Getenv("OPENLEDE_INTEGRATION_SOURCE"))
		if len(candidates) == 0 {
			candidates = filterSources(cfg.Sources, "")
		}
		for _, src := range candidates {
			if classifySource(src) == expectLinkAggregator {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			items, err := fetcher.FetchSource(ctx, ingest.SourceSpec{
				Name:     src.Name,
				URL:      src.URL,
				Kind:     src.Kind,
				MaxItems: 3,
			})
			cancel()
			if err != nil || len(items) == 0 {
				continue
			}
			for _, item := range items {
				if detector.IsBlockedURL(item.URL) {
					continue
				}
				pageCtx, pageCancel := context.WithTimeout(context.Background(), 15*time.Second)
				body, code, finalURL, pageErr := fetcher.Get(pageCtx, item.URL)
				pageCancel()
				if pageErr != nil {
					continue
				}
				if finalURL == "" {
					finalURL = item.URL
				}
				verdict := detector.Analyze(finalURL, code, string(body), src.License, src.AllowFullCopy)
				if verdict.Status != paywall.StatusFree {
					continue
				}
				text := item.Content
				if len(verdict.ExtractedText) > len(text) {
					text = verdict.ExtractedText
				}
				if len(text) < 120 {
					continue
				}
				excerpt := item.Excerpt
				if excerpt == "" {
					excerpt = ingest.Truncate(text, 400)
				}
				fullText := ""
				if verdict.AllowCopy {
					fullText = text
				}
				t.Logf("summarizing live article from %q: %q (%s)", src.Name, item.Title, finalURL)
				return "General News", []store.Article{{
					SourceName:   src.Name,
					CanonicalURL: ingest.CanonicalizeURL(finalURL),
					Title:        item.Title,
					Excerpt:      excerpt,
					FullText:     fullText,
				}}
			}
		}
		t.Log("could not fetch a live starter article for Ollama test; falling back to built-in multi-article fixture")
	}

	return "Sports > Rugby > NZ All Blacks", []store.Article{
		{
			SourceName:   "RNZ Sport",
			CanonicalURL: "https://rnz.co.nz/news/sport/all-blacks-eden-park",
			Title:        "All Blacks hold off Ireland 24-21 in tense Eden Park rugby test",
			Excerpt:      "New Zealand edged Ireland 24-21 at Eden Park after a late penalty goal sealed the match in Auckland.",
			FullText:     "New Zealand's All Blacks held off a fierce second-half comeback from Ireland to win 24-21 at Eden Park on Saturday night. A composed forward pack controlled territory in the final ten minutes before a 77th-minute penalty decided the contest in front of a sold-out Auckland crowd.",
		},
		{
			SourceName:   "BBC Sport Rugby Union",
			CanonicalURL: "https://bbc.co.uk/sport/rugby-union/all-blacks-ireland-reaction",
			Title:        "Ireland rue missed chances as All Blacks extend Eden Park unbeaten run",
			Excerpt:      "Ireland pushed New Zealand to the wire in Auckland, falling short by three points in a physical rugby union test.",
		},
	}
}
