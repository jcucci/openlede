package dedup

import (
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/store"
)

func TestClusterArticlesAndShouldPrefer(t *testing.T) {
	now := time.Now().UTC()

	// Exact duplicate hash: open-licensed copy MUST win over longer non-copy excerpt.
	openCopy := store.Article{
		ID:             1,
		SourceName:     "Wikinews",
		CanonicalURL:   "https://en.wikinews.org/wiki/ab",
		Title:          "All Blacks defeat Ireland at Eden Park in rugby test",
		Excerpt:        "Short excerpt",
		FullText:       "Full CC-BY article body.",
		AllowCopy:      true,
		ContentHash:    "samehash",
		MatchedTopics:  []string{"Sports > Rugby > NZ All Blacks"},
		RelevanceScore: 8.5,
		PublishedAt:    now,
	}
	nonCopyLongerExcerpt := store.Article{
		ID:             2,
		SourceName:     "Mirror",
		CanonicalURL:   "https://mirror.example/ab",
		Title:          "All Blacks defeat Ireland at Eden Park in rugby test",
		Excerpt:        "Much longer excerpt without full copy permission that must not replace the open copy",
		AllowCopy:      false,
		ContentHash:    "samehash",
		MatchedTopics:  []string{"Sports"},
		RelevanceScore: 8.5,
		PublishedAt:    now.Add(-5 * time.Minute),
	}
	corroborating := store.Article{
		ID:             3,
		SourceName:     "BBC Sport",
		CanonicalURL:   "https://bbc.co.uk/sport/rugby/2",
		Title:          "All Blacks beat Ireland at Eden Park in dramatic rugby test",
		Excerpt:        "The All Blacks edged Ireland 24-21 at Eden Park with a late penalty.",
		ContentHash:    "hash2",
		MatchedTopics:  []string{"Sports"}, // tied score should NOT overwrite leader's PrimaryTopic
		RelevanceScore: 8.5,
		PublishedAt:    now.Add(-10 * time.Minute),
	}
	distinct := store.Article{
		ID:             4,
		SourceName:     "Lobste.rs",
		CanonicalURL:   "https://lobste.rs/linux-wayland",
		Title:          "Linux 6.19 kernel improves Wayland frame pacing",
		Excerpt:        "New DRM scheduling patches cut display latency on desktop Linux.",
		ContentHash:    "hash3",
		MatchedTopics:  []string{"Technology > Linux & Self-Hosting"},
		RelevanceScore: 5.0,
		PublishedAt:    now.Add(-20 * time.Minute),
	}

	clusters := ClusterArticles([]store.Article{openCopy, nonCopyLongerExcerpt, corroborating, distinct}, 0.38)
	if len(clusters) != 2 {
		t.Fatalf("expected 2 clusters, got %d", len(clusters))
	}
	if clusters[0].PrimaryTopic != "Sports > Rugby > NZ All Blacks" {
		t.Errorf("expected leader PrimaryTopic preserved on tie, got %q", clusters[0].PrimaryTopic)
	}
	if len(clusters[0].Articles) != 2 {
		t.Fatalf("expected 2 unique articles in first cluster, got %d", len(clusters[0].Articles))
	}
	if !clusters[0].Articles[0].AllowCopy {
		t.Error("expected open-copy article to win exact-hash dedup over longer non-copy excerpt")
	}
}
