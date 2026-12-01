package store

import (
	"context"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/config"
)

func TestStoreIsolationAndSeeding(t *testing.T) {
	ctx := context.Background()

	st1, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open st1: %v", err)
	}
	defer st1.Close()

	st2, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open st2: %v", err)
	}
	defer st2.Close()

	cfg := config.Default()
	cfg.Sources = []config.SourceConfig{
		{Name: "RNZ", URL: "https://www.rnz.co.nz/rss/sport.xml"},
	}
	cfg.Interests = []config.InterestConfig{
		{
			Name:     "Sports",
			Keywords: []string{"test"},
			Children: []config.InterestConfig{
				{
					Name:     "Rugby",
					Keywords: []string{"rugby"},
					Children: []config.InterestConfig{
						{Name: "NZ All Blacks", Keywords: []string{"all blacks"}},
					},
				},
			},
		},
	}

	if err := st1.SeedFromConfig(ctx, cfg); err != nil {
		t.Fatalf("seed st1: %v", err)
	}
	// Verify st2 is isolated (no cache=shared contamination).
	s2, _ := st2.ListSources(ctx, false)
	if len(s2) != 0 {
		t.Fatalf("expected isolated :memory: DB, got %d sources in st2", len(s2))
	}

	// Verify 3-level interest tree.
	tree, err := st1.ListInterestTree(ctx, true)
	if err != nil || len(tree) != 1 || len(tree[0].Children) != 1 || len(tree[0].Children[0].Children) != 1 {
		t.Fatalf("expected 3-level tree, got %+v err=%v", tree, err)
	}

	// Delete source and re-run SeedFromConfig: deleted source must NOT be resurrected.
	srcs, _ := st1.ListSources(ctx, false)
	if err := st1.DeleteSource(ctx, srcs[0].ID); err != nil {
		t.Fatalf("delete source: %v", err)
	}
	if err := st1.SeedFromConfig(ctx, cfg); err != nil {
		t.Fatalf("re-seed: %v", err)
	}
	srcsAfter, _ := st1.ListSources(ctx, false)
	if len(srcsAfter) != 0 {
		t.Errorf("expected deleted source to stay deleted after re-seed, got %d", len(srcsAfter))
	}
}

func TestUpsertPreservesOpenCopyAndDeleteCleansOrphans(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Reject non-HTTP source URLs.
	if _, err := st.AddSource(ctx, Source{Name: "Bad", URL: "file:///etc/passwd", Enabled: true}); err == nil {
		t.Error("expected AddSource to reject file:// URL")
	}

	srcID, err := st.AddSource(ctx, Source{Name: "Open News", URL: "https://example.org/rss.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	artID, err := st.UpsertArticle(ctx, Article{
		SourceID:       srcID,
		CanonicalURL:   "https://example.org/story",
		OriginalURL:    "https://www.example.org/story",
		Title:          "Open Story",
		PublishedAt:    now,
		Excerpt:        "Short excerpt",
		FullText:       "Full open-licensed article text.",
		License:        "CC-BY-4.0",
		AllowCopy:      true,
		PaywallStatus:  "free",
		ContentHash:    "abc123",
		MatchedTopics:  []string{"Sports"},
		RelevanceScore: 3.0,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Second upsert without AllowCopy must NOT clobber cached FullText or AllowCopy.
	_, err = st.UpsertArticle(ctx, Article{
		SourceID:       srcID,
		CanonicalURL:   "https://example.org/story",
		OriginalURL:    "https://www.example.org/story",
		Title:          "Open Story Updated",
		Excerpt:        "Short",
		FullText:       "",
		AllowCopy:      false,
		PaywallStatus:  "free",
		ContentHash:    "abc123",
		MatchedTopics:  []string{"Sports"},
		RelevanceScore: 3.5,
	})
	if err != nil {
		t.Fatal(err)
	}

	arts, err := st.ListRecentFreeArticles(ctx, now.Add(-time.Hour), 0)
	if err != nil || len(arts) != 1 {
		t.Fatalf("expected 1 article, got %d err=%v", len(arts), err)
	}
	if !arts[0].AllowCopy || arts[0].FullText != "Full open-licensed article text." {
		t.Errorf("expected AllowCopy & FullText preserved, got allow=%v full=%q", arts[0].AllowCopy, arts[0].FullText)
	}

	// Save edition with story, then delete source -> orphaned story must be cleaned up.
	if err := st.SaveEdition(ctx, Edition{
		Date:         "2026-11-29",
		GeneratedAt:  now,
		StoryCount:   1,
		ArticleCount: 1,
		Stories: []Story{{
			PrimaryTopic:    "Sports",
			Title:           "Open Story",
			BriefSummary:    "Brief",
			DetailedSummary: "Detail",
			Score:           3.5,
			Provider:        "extractive",
			Articles:        []Article{{ID: artID}},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	if err := st.DeleteSource(ctx, srcID); err != nil {
		t.Fatal(err)
	}
	ed, err := st.GetEdition(ctx, "2026-11-29")
	if err != nil || ed == nil {
		t.Fatalf("GetEdition failed: %v", err)
	}
	if len(ed.Stories) != 0 || ed.StoryCount != 0 {
		t.Errorf("expected orphaned stories removed on source delete, got %d stories (count=%d)", len(ed.Stories), ed.StoryCount)
	}
}

func TestSchedulerStateRoundTrip(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Empty initially.
	got, err := st.GetSchedulerState(ctx)
	if err != nil || got != nil {
		t.Fatalf("expected (nil, nil) initially, got (%+v, %v)", got, err)
	}

	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	nextRun := time.Date(2026, 3, 8, 6, 30, 0, 0, loc)
	want := SchedulerState{
		Mode:      "daily",
		Spec:      "06:30, 18:00",
		Timezone:  "America/New_York",
		NextRunAt: nextRun,
	}
	if err := st.SetSchedulerState(ctx, want); err != nil {
		t.Fatalf("SetSchedulerState failed: %v", err)
	}

	got, err = st.GetSchedulerState(ctx)
	if err != nil || got == nil {
		t.Fatalf("GetSchedulerState failed: state=%+v err=%v", got, err)
	}
	if got.Mode != want.Mode || got.Spec != want.Spec || got.Timezone != want.Timezone {
		t.Errorf("unexpected state metadata: %+v", got)
	}
	if !got.NextRunAt.Equal(nextRun) {
		t.Errorf("NextRunAt = %v, want %v", got.NextRunAt, nextRun)
	}
	if got.NextRunAt.Location().String() != "America/New_York" {
		t.Errorf("expected NextRunAt location America/New_York, got %q", got.NextRunAt.Location().String())
	}

	// Clearing removes persisted scheduler state cleanly.
	if err := st.ClearSchedulerState(ctx); err != nil {
		t.Fatalf("ClearSchedulerState failed: %v", err)
	}
	got, err = st.GetSchedulerState(ctx)
	if err != nil || got != nil {
		t.Fatalf("expected (nil, nil) after ClearSchedulerState, got (%+v, %v)", got, err)
	}
}
