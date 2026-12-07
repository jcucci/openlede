//go:build verify_catalog

package catalog_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/catalog"
	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/ingest"
	"github.com/jcucci/openlede/internal/paywall"
)

// TestVerifyCatalogLive is an opt-in network verification check (`make verify-catalog`)
// that fetches every curated source in internal/catalog/sources.yaml, confirms clean
// feed parsing, and checks sampled article pages against OpenLede's paywall detector.
//
// Optional environment variable:
//   - OPENLEDE_VERIFY_SOURCE: comma-separated case-insensitive filter matching source ID, name, or URL.
func TestVerifyCatalogLive(t *testing.T) {
	cat, err := catalog.LoadSources()
	if err != nil {
		t.Fatalf("LoadSources() failed: %v", err)
	}

	sources := filterCatalogSources(cat.All(), os.Getenv("OPENLEDE_VERIFY_SOURCE"))
	if len(sources) == 0 {
		t.Fatalf("no catalog sources matched OPENLEDE_VERIFY_SOURCE=%q", os.Getenv("OPENLEDE_VERIFY_SOURCE"))
	}

	cfg := config.Default()
	fetcher := ingest.NewFetcher(cfg.Ingest.UserAgent, 20*time.Second)
	detector := paywall.NewDetector(cfg.Paywall.EffectiveBlockedDomains(), cfg.Paywall.AllowedCopyLicenses)

	for _, src := range sources {
		src := src
		t.Run(src.ID, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
			defer cancel()

			if detector.IsBlockedURL(src.URL) {
				t.Fatalf("catalog source URL %q matches blocked paywall domain", src.URL)
			}

			fetchRes, err := fetcher.FetchSourceConditional(ctx, ingest.SourceSpec{
				Name:     src.Name,
				URL:      src.URL,
				Kind:     src.Kind,
				MaxItems: 5,
			})
			if err != nil {
				t.Fatalf("fetch/parse failed for %s (%s): %v", src.Name, src.URL, err)
			}
			if len(fetchRes.Items) == 0 {
				t.Fatalf("source %s (%s) parsed 0 items", src.Name, src.URL)
			}

			// Sample up to 2 article pages to verify they pass paywall detection.
			sampled := 0
			freeCount := 0
			for _, item := range fetchRes.Items {
				if sampled >= 2 {
					break
				}
				articleURL := strings.TrimSpace(item.URL)
				if articleURL == "" {
					continue
				}
				if detector.IsBlockedURL(articleURL) {
					// Aggregators (Lobste.rs / HN) can link to third-party domains; skip blocked external links for aggregators.
					if isLinkAggregator(src.ID) {
						continue
					}
					t.Errorf("article URL %q from %s matches blocked paywall domain", articleURL, src.Name)
					sampled++
					continue
				}
				body, statusCode, _, fetchErr := fetcher.Get(ctx, articleURL)
				if fetchErr != nil {
					t.Logf("warning: unable to fetch sample article %s: %v", articleURL, fetchErr)
					continue
				}
				sampled++
				verdict := detector.Analyze(articleURL, statusCode, string(body), src.License, src.AllowFullCopy)
				if verdict.Status == paywall.StatusPaywalled {
					if isLinkAggregator(src.ID) {
						t.Logf("aggregator %s linked to paywalled external article %s (%s)", src.Name, articleURL, verdict.Reason)
						continue
					}
					t.Errorf("article %s flagged as paywalled (%s)", articleURL, verdict.Reason)
					continue
				}
				if verdict.Status == paywall.StatusFree {
					freeCount++
				}
			}

			t.Logf("OK %-24s items=%d sampled=%d free=%d license=%q allow_full_copy=%v",
				src.ID, len(fetchRes.Items), sampled, freeCount, src.License, src.AllowFullCopy)
		})
	}
}

func isLinkAggregator(id string) bool {
	return id == "lobsters" || id == "hacker-news"
}

func filterCatalogSources(all []catalog.SourceEntry, rawFilter string) []catalog.SourceEntry {
	rawFilter = strings.TrimSpace(rawFilter)
	if rawFilter == "" {
		return all
	}
	var terms []string
	for _, part := range strings.Split(rawFilter, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p != "" {
			terms = append(terms, p)
		}
	}
	if len(terms) == 0 {
		return all
	}
	var out []catalog.SourceEntry
	for _, s := range all {
		haystack := strings.ToLower(s.ID + " " + s.Name + " " + s.URL)
		for _, term := range terms {
			if strings.Contains(haystack, term) {
				out = append(out, s)
				break
			}
		}
	}
	return out
}
