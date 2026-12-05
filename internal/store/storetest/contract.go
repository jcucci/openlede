package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/store"
)

// RunRepositoryContract exercises the core store.Repository contract purely through
// the public store.Repository interface so SQLite and future backends (such as Postgres)
// can share behavioral parity tests.
func RunRepositoryContract(t *testing.T, newRepo func(t *testing.T) store.Repository) {
	t.Helper()
	ctx := context.Background()

	t.Run("sources_and_health", func(t *testing.T) {
		repo := newRepo(t)
		now := time.Date(2026, 6, 15, 8, 0, 0, 0, time.UTC)

		id, err := repo.AddSource(ctx, store.Source{
			Name:    "Open Wire",
			URL:     "https://openwire.example/rss.xml",
			Kind:    "rss",
			Enabled: true,
		})
		if err != nil {
			t.Fatalf("AddSource: %v", err)
		}

		src, err := repo.GetSource(ctx, id)
		if err != nil || src == nil || src.Name != "Open Wire" {
			t.Fatalf("GetSource: got (%+v, %v)", src, err)
		}

		failures, nextRetry, err := repo.RecordSourceFetchError(ctx, id, now, "timeout")
		if err != nil || failures != 1 || !nextRetry.After(now) {
			t.Fatalf("RecordSourceFetchError: failures=%d nextRetry=%v err=%v", failures, nextRetry, err)
		}

		if err := repo.RecordSourceFetchSuccess(ctx, id, now.Add(time.Hour), `"etag-1"`, "Mon, 15 Jun 2026 09:00:00 GMT"); err != nil {
			t.Fatalf("RecordSourceFetchSuccess: %v", err)
		}
		src, err = repo.GetSource(ctx, id)
		if err != nil || src == nil || src.ConsecutiveFailures != 0 || src.ETag != `"etag-1"` {
			t.Fatalf("expected healthy source with etag, got (%+v, %v)", src, err)
		}

		if err := repo.SetSourceEnabled(ctx, id, false); err != nil {
			t.Fatalf("SetSourceEnabled: %v", err)
		}
		enabled, err := repo.ListSources(ctx, true)
		if err != nil || len(enabled) != 0 {
			t.Fatalf("expected 0 enabled sources, got (%+v, %v)", enabled, err)
		}

		if err := repo.DeleteSource(ctx, id); err != nil {
			t.Fatalf("DeleteSource: %v", err)
		}
		all, err := repo.ListSources(ctx, false)
		if err != nil || len(all) != 0 {
			t.Fatalf("expected 0 sources after delete, got (%+v, %v)", all, err)
		}
	})

	t.Run("interests_tree_and_updates", func(t *testing.T) {
		repo := newRepo(t)

		parentID, err := repo.AddInterest(ctx, nil, "Technology", []string{"software"}, nil, 1.0)
		if err != nil {
			t.Fatalf("AddInterest parent: %v", err)
		}
		childID, err := repo.AddInterest(ctx, &parentID, "Go", []string{"golang"}, []string{"go kart"}, 1.8)
		if err != nil {
			t.Fatalf("AddInterest child: %v", err)
		}

		tree, err := repo.ListInterestTree(ctx, false)
		if err != nil || len(tree) != 1 || len(tree[0].Children) != 1 {
			t.Fatalf("unexpected interest tree: (%+v, %v)", tree, err)
		}

		if err := repo.UpdateInterest(ctx, parentID, "Tech", []string{"software", "systems"}, nil, 1.2); err != nil {
			t.Fatalf("UpdateInterest: %v", err)
		}
		flat, err := repo.ListInterestsFlat(ctx, false)
		if err != nil || len(flat) != 2 {
			t.Fatalf("ListInterestsFlat: (%+v, %v)", flat, err)
		}
		var childPath string
		for _, it := range flat {
			if it.ID == childID {
				childPath = it.Path
			}
		}
		if childPath != "Tech > Go" {
			t.Errorf("expected descendant path cascaded to %q, got %q", "Tech > Go", childPath)
		}

		found, err := repo.SetInterestEnabled(ctx, childID, false)
		if err != nil || !found {
			t.Fatalf("SetInterestEnabled: found=%v err=%v", found, err)
		}
		if err := repo.DeleteInterest(ctx, parentID); err != nil {
			t.Fatalf("DeleteInterest: %v", err)
		}
	})

	t.Run("articles_editions_search_and_embeddings", func(t *testing.T) {
		repo := newRepo(t)
		now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)

		srcID, err := repo.AddSource(ctx, store.Source{
			Name:    "Tech Daily",
			URL:     "https://techdaily.example/feed.xml",
			Enabled: true,
		})
		if err != nil {
			t.Fatalf("AddSource: %v", err)
		}

		artID, err := repo.UpsertArticle(ctx, store.Article{
			SourceID:       srcID,
			CanonicalURL:   "https://techdaily.example/posts/go-repo",
			OriginalURL:    "https://techdaily.example/posts/go-repo",
			Title:          "Go Repository Interfaces Simplify Migrations",
			PublishedAt:    now,
			Excerpt:        "Decoupling storage behind a repository interface prepares apps for Postgres.",
			PaywallStatus:  "free",
			ContentHash:    "hash-go-repo",
			MatchedTopics:  []string{"Technology > Go"},
			RelevanceScore: 2.0,
		})
		if err != nil {
			t.Fatalf("UpsertArticle: %v", err)
		}

		if err := repo.UpsertArticleEmbedding(ctx, store.ArticleEmbedding{
			ArticleID:   artID,
			Model:       "test:embed",
			ContentHash: "hash-go-repo",
			Dimensions:  2,
			Vector:      []byte{0, 0, 128, 63, 0, 0, 0, 0},
		}); err != nil {
			t.Fatalf("UpsertArticleEmbedding: %v", err)
		}
		embs, err := repo.GetArticleEmbeddings(ctx, []int64{artID}, "test:embed")
		if err != nil || len(embs) != 1 {
			t.Fatalf("GetArticleEmbeddings: (%+v, %v)", embs, err)
		}

		ed := store.Edition{
			Date:         "2026-06-15",
			GeneratedAt:  now,
			StoryCount:   1,
			ArticleCount: 1,
			IntroNote:    "Curated 1 story.",
			Stories: []store.Story{
				{
					EditionDate:      "2026-06-15",
					ClusterKey:       "ck-1",
					SummaryInputHash: "sh-1",
					PrimaryTopic:     "Technology > Go",
					Title:            "Go Repository Interfaces Simplify Migrations",
					BriefSummary:     "Decoupling storage behind a repository interface prepares apps for Postgres.",
					DetailedSummary:  "Decoupling storage behind a repository interface prepares apps for Postgres without complicating single-user SQLite.",
					Score:            2.0,
					Provider:         "extractive",
					Articles:         []store.Article{{ID: artID}},
				},
			},
		}
		if err := repo.SaveEdition(ctx, ed); err != nil {
			t.Fatalf("SaveEdition: %v", err)
		}

		latest, err := repo.GetLatestEdition(ctx)
		if err != nil || latest == nil || len(latest.Stories) != 1 {
			t.Fatalf("GetLatestEdition: (%+v, %v)", latest, err)
		}
		storyID := latest.Stories[0].ID

		if found, err := repo.SetStoryRead(ctx, storyID, true); err != nil || !found {
			t.Fatalf("SetStoryRead: found=%v err=%v", found, err)
		}
		if found, err := repo.SetStorySaved(ctx, storyID, true); err != nil || !found {
			t.Fatalf("SetStorySaved: found=%v err=%v", found, err)
		}

		st, err := repo.GetStory(ctx, storyID)
		if err != nil || st == nil || st.ReadAt == nil || !st.Saved {
			t.Fatalf("GetStory expected read+saved: (%+v, %v)", st, err)
		}

		results, err := repo.SearchStories(ctx, store.SearchOptions{Query: "Postgres", SavedOnly: true, Limit: 10})
		if err != nil || len(results) != 1 || results[0].Story.ID != storyID {
			t.Fatalf("SearchStories: (%+v, %v)", results, err)
		}

		domain, added, marked, err := repo.BlockDomainAndMarkArticlesPaywalled(ctx, "techdaily.example")
		if err != nil || domain != "techdaily.example" || !added || marked != 1 {
			t.Fatalf("BlockDomainAndMarkArticlesPaywalled: domain=%q added=%v marked=%d err=%v", domain, added, marked, err)
		}
		removed, err := repo.RemoveBlockedDomain(ctx, "techdaily.example")
		if err != nil || !removed {
			t.Fatalf("RemoveBlockedDomain: removed=%v err=%v", removed, err)
		}
	})

	t.Run("runtime_coordination", func(t *testing.T) {
		repo := newRepo(t)
		now := time.Now().UTC().Truncate(time.Second)

		if err := repo.SetSchedulerState(ctx, store.SchedulerState{
			Mode:      "interval",
			Spec:      "6h",
			Timezone:  "UTC",
			NextRunAt: now.Add(6 * time.Hour),
		}); err != nil {
			t.Fatalf("SetSchedulerState: %v", err)
		}
		if err := repo.SetLastRunStats(ctx, store.LastRunStats{
			CompletedAt:  now,
			EditionDate:  "2026-06-15",
			StoriesBuilt: 3,
			SourcesOK:    2,
		}); err != nil {
			t.Fatalf("SetLastRunStats: %v", err)
		}
		if _, queued, err := repo.RequestRefresh(ctx); err != nil || !queued {
			t.Fatalf("RequestRefresh: queued=%v err=%v", queued, err)
		}

		rt, err := repo.GetRuntimeStatus(ctx)
		if err != nil || rt.Scheduler == nil || rt.LastRun == nil || rt.Refresh == nil {
			t.Fatalf("GetRuntimeStatus expected all fields populated: (%+v, %v)", rt, err)
		}

		claimed, err := repo.ClaimRefreshRequest(ctx)
		if err != nil || !claimed {
			t.Fatalf("ClaimRefreshRequest: claimed=%v err=%v", claimed, err)
		}
		if err := repo.ClearRunningRefresh(ctx); err != nil {
			t.Fatalf("ClearRunningRefresh: %v", err)
		}
		if err := repo.ClearSchedulerState(ctx); err != nil {
			t.Fatalf("ClearSchedulerState: %v", err)
		}
	})
}
