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

		if has, err := repo.HasInterests(ctx); err != nil || has {
			t.Fatalf("expected HasInterests=false on empty repo, got (%v, %v)", has, err)
		}

		parentID, err := repo.AddInterest(ctx, nil, "Technology", []string{"software"}, nil, 1.0, 4)
		if err != nil {
			t.Fatalf("AddInterest parent: %v", err)
		}
		if has, err := repo.HasInterests(ctx); err != nil || !has {
			t.Fatalf("expected HasInterests=true after insert, got (%v, %v)", has, err)
		}
		childID, err := repo.AddInterest(ctx, &parentID, "Go", []string{"golang"}, []string{"go kart"}, 1.8, 0)
		if err != nil {
			t.Fatalf("AddInterest child: %v", err)
		}

		tree, err := repo.ListInterestTree(ctx, false)
		if err != nil || len(tree) != 1 || len(tree[0].Children) != 1 {
			t.Fatalf("unexpected interest tree: (%+v, %v)", tree, err)
		}
		if tree[0].MaxStories != 4 || tree[0].Children[0].MaxStories != 0 {
			t.Errorf("unexpected MaxStories in tree: parent=%d child=%d", tree[0].MaxStories, tree[0].Children[0].MaxStories)
		}

		if err := repo.UpdateInterest(ctx, parentID, "Tech", []string{"software", "systems"}, nil, 1.2, 6); err != nil {
			t.Fatalf("UpdateInterest: %v", err)
		}
		if err := repo.UpdateInterest(ctx, childID, "Go", []string{"golang"}, []string{"go kart"}, 1.8, 3); err != nil {
			t.Fatalf("UpdateInterest child maxStories: %v", err)
		}
		flat, err := repo.ListInterestsFlat(ctx, false)
		if err != nil || len(flat) != 2 {
			t.Fatalf("ListInterestsFlat: (%+v, %v)", flat, err)
		}
		var childPath string
		var parentMax, childMax int
		for _, it := range flat {
			if it.ID == parentID {
				parentMax = it.MaxStories
			}
			if it.ID == childID {
				childPath = it.Path
				childMax = it.MaxStories
			}
		}
		if childPath != "Tech > Go" {
			t.Errorf("expected descendant path cascaded to %q, got %q", "Tech > Go", childPath)
		}
		if parentMax != 6 || childMax != 3 {
			t.Errorf("expected updated MaxStories parent=6 child=3, got parent=%d child=%d", parentMax, childMax)
		}

		if err := repo.UpdateInterest(ctx, childID, "Go", []string{"golang"}, []string{"go kart"}, 1.8, 0); err != nil {
			t.Fatalf("UpdateInterest reset child maxStories to 0: %v", err)
		}
		if _, err := repo.AddInterest(ctx, nil, "BadCap", []string{"x"}, nil, 1.0, -1); err == nil {
			t.Errorf("expected error for negative maxStories on AddInterest")
		}
		if err := repo.UpdateInterest(ctx, parentID, "Tech", []string{"software"}, nil, 1.2, -2); err == nil {
			t.Errorf("expected error for negative maxStories on UpdateInterest")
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
					Provider:         "gemini:gemini-2.5-flash",
					PromptTokens:     1200,
					CompletionTokens: 320,
					CostUSD:          0.00116,
					CostKnown:        true,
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
		if st.PromptTokens != 1200 || st.CompletionTokens != 320 || !st.CostKnown || st.CostUSD < 0.00115 || st.CostUSD > 0.00117 {
			t.Errorf("GetStory expected token/cost metadata preserved, got prompt=%d completion=%d cost=%f known=%v",
				st.PromptTokens, st.CompletionTokens, st.CostUSD, st.CostKnown)
		}

		results, err := repo.SearchStories(ctx, store.SearchOptions{Query: "Postgres", SavedOnly: true, Limit: 10})
		if err != nil || len(results) != 1 || results[0].Story.ID != storyID {
			t.Fatalf("SearchStories: (%+v, %v)", results, err)
		}
		if results[0].Story.PromptTokens != 1200 || results[0].Story.CompletionTokens != 320 || !results[0].Story.CostKnown {
			t.Errorf("SearchStories expected token/cost metadata preserved, got %+v", results[0].Story)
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

	t.Run("ai_usage_ledger", func(t *testing.T) {
		repo := newRepo(t)
		t1 := time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC)
		t2 := time.Date(2026, 6, 16, 10, 0, 0, 0, time.UTC)

		srcID, err := repo.AddSource(ctx, store.Source{
			Name:    "Usage Wire",
			URL:     "https://usagewire.example/rss.xml",
			Enabled: true,
		})
		if err != nil {
			t.Fatalf("AddSource: %v", err)
		}
		artID, err := repo.UpsertArticle(ctx, store.Article{
			SourceID:       srcID,
			CanonicalURL:   "https://usagewire.example/1",
			OriginalURL:    "https://usagewire.example/1",
			Title:          "Ledger Story",
			PublishedAt:    t1,
			PaywallStatus:  "free",
			ContentHash:    "hash-usage-1",
			RelevanceScore: 2.0,
		})
		if err != nil {
			t.Fatalf("UpsertArticle: %v", err)
		}
		if err := repo.SaveEdition(ctx, store.Edition{
			Date: "2026-06-15", GeneratedAt: t1, StoryCount: 1, ArticleCount: 1,
			Stories: []store.Story{{
				EditionDate:      "2026-06-15",
				ClusterKey:       "usage-ck-1",
				SummaryInputHash: "usage-sh-1",
				PrimaryTopic:     "Tech",
				Title:            "Ledger Story",
				BriefSummary:     "Brief",
				DetailedSummary:  "Detailed",
				Score:            2.0,
				Provider:         "openai:gpt-4o-mini",
				PromptTokens:     1000,
				CompletionTokens: 250,
				CostUSD:          0.0003,
				CostKnown:        true,
				Articles:         []store.Article{{ID: artID}},
			}},
		}); err != nil {
			t.Fatalf("SaveEdition: %v", err)
		}
		ed, err := repo.GetEdition(ctx, "2026-06-15")
		if err != nil || ed == nil || len(ed.Stories) != 1 {
			t.Fatalf("GetEdition: (%+v, %v)", ed, err)
		}
		storyID := ed.Stories[0].ID

		idByKey, err := repo.GetEditionStoryIDs(ctx, "2026-06-15")
		if err != nil || idByKey["usage-ck-1"] != storyID {
			t.Fatalf("GetEditionStoryIDs: got (%+v, %v), want usage-ck-1=%d", idByKey, err, storyID)
		}

		id1, err := repo.RecordAIUsage(ctx, store.AIUsage{
			CreatedAt:        t1,
			Operation:        store.AIUsageOpSummarize,
			Provider:         "openai",
			Model:            "gpt-4o-mini",
			StoryID:          &storyID,
			PromptTokens:     1000,
			CompletionTokens: 250,
			CostUSD:          0.0003,
			CostKnown:        true,
		})
		if err != nil || id1 <= 0 {
			t.Fatalf("RecordAIUsage #1: id=%d err=%v", id1, err)
		}
		id2, err := repo.RecordAIUsage(ctx, store.AIUsage{
			CreatedAt:        t2,
			Operation:        "grade",
			Provider:         "gemini",
			Model:            "gemini-2.5-flash",
			PromptTokens:     500,
			CompletionTokens: 100,
			CostUSD:          0.0004,
			CostKnown:        true,
		})
		if err != nil || id2 <= id1 {
			t.Fatalf("RecordAIUsage #2: id=%d err=%v", id2, err)
		}

		all, err := repo.ListAIUsage(ctx, store.AIUsageListOptions{})
		if err != nil || len(all) != 2 {
			t.Fatalf("ListAIUsage(all): (%+v, %v)", all, err)
		}
		if all[0].ID != id2 || all[1].ID != id1 {
			t.Errorf("expected newest-first order [%d, %d], got [%d, %d]", id2, id1, all[0].ID, all[1].ID)
		}
		if all[1].StoryID == nil || *all[1].StoryID != storyID || !all[1].CostKnown {
			t.Errorf("unexpected first usage row: %+v", all[1])
		}

		byStory, err := repo.ListAIUsage(ctx, store.AIUsageListOptions{StoryID: &storyID})
		if err != nil || len(byStory) != 1 || byStory[0].ID != id1 {
			t.Fatalf("ListAIUsage(StoryID): (%+v, %v)", byStory, err)
		}

		byRangeAndOp, err := repo.ListAIUsage(ctx, store.AIUsageListOptions{
			Since:     t1,
			Until:     t2,
			Operation: store.AIUsageOpSummarize,
			Provider:  "openai",
		})
		if err != nil || len(byRangeAndOp) != 1 || byRangeAndOp[0].ID != id1 {
			t.Fatalf("ListAIUsage(range+op+provider): (%+v, %v)", byRangeAndOp, err)
		}

		// Displacing the story must keep the append-only ai_usage row with StoryID cleared (ON DELETE SET NULL).
		if err := repo.SaveEdition(ctx, store.Edition{
			Date: "2026-06-15", GeneratedAt: t2, StoryCount: 0, ArticleCount: 0,
		}); err != nil {
			t.Fatalf("SaveEdition empty replacement: %v", err)
		}
		afterDelete, err := repo.ListAIUsage(ctx, store.AIUsageListOptions{Operation: store.AIUsageOpSummarize})
		if err != nil || len(afterDelete) != 1 {
			t.Fatalf("expected append-only ai_usage preserved after story deletion, got (%+v, %v)", afterDelete, err)
		}
		if afterDelete[0].StoryID != nil {
			t.Errorf("expected StoryID to become nil after story deletion, got %v", *afterDelete[0].StoryID)
		}

		// Record additional calls across operations, models, unknown-cost models, and another month
		// to exercise GetAIUsageSummary totals, breakdown ordering, and half-open [start, end) filtering.
		t3 := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
		tNextMonth := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
		if _, err := repo.RecordAIUsage(ctx, store.AIUsage{
			CreatedAt:        t3,
			Operation:        store.AIUsageOpSummarize,
			Provider:         "openai",
			Model:            "gpt-4o-mini",
			PromptTokens:     2000,
			CompletionTokens: 500,
			CostUSD:          0.0006,
			CostKnown:        true,
		}); err != nil {
			t.Fatalf("RecordAIUsage #3: %v", err)
		}
		if _, err := repo.RecordAIUsage(ctx, store.AIUsage{
			CreatedAt:        t3.Add(time.Minute),
			Operation:        "embed",
			Provider:         "openai",
			Model:            "custom-embed",
			PromptTokens:     800,
			CompletionTokens: 0,
			CostUSD:          0,
			CostKnown:        false,
		}); err != nil {
			t.Fatalf("RecordAIUsage #4 (unpriced): %v", err)
		}
		if _, err := repo.RecordAIUsage(ctx, store.AIUsage{
			CreatedAt:        tNextMonth,
			Operation:        store.AIUsageOpSummarize,
			Provider:         "openai",
			Model:            "gpt-4o-mini",
			PromptTokens:     9999,
			CompletionTokens: 999,
			CostUSD:          0.99,
			CostKnown:        true,
		}); err != nil {
			t.Fatalf("RecordAIUsage #5 (next month): %v", err)
		}

		juneStart := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		juneEnd := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
		summary, err := repo.GetAIUsageSummary(ctx, juneStart, juneEnd)
		if err != nil {
			t.Fatalf("GetAIUsageSummary(June): %v", err)
		}
		if summary.CallCount != 4 || summary.PromptTokens != 4300 || summary.CompletionTokens != 850 || summary.UnknownCostCalls != 1 || summary.CostKnown() {
			t.Fatalf("unexpected June AIUsageSummary totals: %+v", summary)
		}
		if summary.CostUSD < 0.00129 || summary.CostUSD > 0.00131 {
			t.Errorf("expected June CostUSD ~= 0.0013, got %.6f", summary.CostUSD)
		}
		if len(summary.Breakdown) != 3 {
			t.Fatalf("expected 3 breakdown groups for June, got %+v", summary.Breakdown)
		}
		// Ordered by cost_usd DESC: summarize/openai:gpt-4o-mini (0.0009), grade/gemini:gemini-2.5-flash (0.0004), embed/openai:custom-embed (0, unknown=1).
		if summary.Breakdown[0].Operation != store.AIUsageOpSummarize || summary.Breakdown[0].ProviderModel() != "openai:gpt-4o-mini" || summary.Breakdown[0].CallCount != 2 || !summary.Breakdown[0].CostKnown() {
			t.Errorf("unexpected breakdown[0]: %+v", summary.Breakdown[0])
		}
		if summary.Breakdown[1].Operation != "grade" || summary.Breakdown[1].ProviderModel() != "gemini:gemini-2.5-flash" || summary.Breakdown[1].CallCount != 1 {
			t.Errorf("unexpected breakdown[1]: %+v", summary.Breakdown[1])
		}
		if summary.Breakdown[2].Operation != "embed" || summary.Breakdown[2].ProviderModel() != "openai:custom-embed" || summary.Breakdown[2].UnknownCostCalls != 1 || summary.Breakdown[2].CostKnown() {
			t.Errorf("unexpected breakdown[2]: %+v", summary.Breakdown[2])
		}

		// Empty range returns zero summary cleanly.
		emptySum, err := repo.GetAIUsageSummary(ctx, juneEnd, juneEnd)
		if err != nil || emptySum.CallCount != 0 || len(emptySum.Breakdown) != 0 || !emptySum.CostKnown() {
			t.Fatalf("expected empty summary for [juneEnd, juneEnd), got (%+v, %v)", emptySum, err)
		}
	})
}
