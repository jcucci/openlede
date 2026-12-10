package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/config"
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

	t.Run("users_lifecycle", func(t *testing.T) {
		repo := newRepo(t)
		now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

		// Sentinel default local user is seeded automatically with DefaultUserID = 1.
		localUser, err := repo.GetUser(ctx, store.DefaultUserID)
		if err != nil || localUser == nil {
			t.Fatalf("GetUser(DefaultUserID): (%+v, %v)", localUser, err)
		}
		if localUser.ExternalSubject != store.DefaultUserSubject || localUser.Role != store.UserRoleAdmin || !localUser.Enabled {
			t.Fatalf("unexpected sentinel local user: %+v", localUser)
		}
		bySubj, err := repo.GetUserBySubject(ctx, store.DefaultUserSubject)
		if err != nil || bySubj == nil || bySubj.ID != store.DefaultUserID {
			t.Fatalf("GetUserBySubject(local): (%+v, %v)", bySubj, err)
		}

		// Create a second family member.
		bobID, err := repo.CreateUser(ctx, store.User{
			ExternalSubject: "bob",
			Email:           "bob@family.example",
			DisplayName:     "Bob",
			Role:            store.UserRoleMember,
			Timezone:        "America/New_York",
			Enabled:         true,
			CreatedAt:       now,
		})
		if err != nil || bobID <= store.DefaultUserID {
			t.Fatalf("CreateUser(bob): id=%d err=%v", bobID, err)
		}

		// Duplicate subject returns ErrUserConflict.
		if _, err := repo.CreateUser(ctx, store.User{
			ExternalSubject: "bob",
			Enabled:         true,
		}); !errors.Is(err, store.ErrUserConflict) {
			t.Fatalf("expected ErrUserConflict for duplicate subject, got %v", err)
		}

		// Invalid role or timezone returns ErrInvalidUser.
		if _, err := repo.CreateUser(ctx, store.User{
			ExternalSubject: "bad-role",
			Role:            "superuser",
			Enabled:         true,
		}); !errors.Is(err, store.ErrInvalidUser) {
			t.Fatalf("expected ErrInvalidUser for bogus role, got %v", err)
		}
		if _, err := repo.CreateUser(ctx, store.User{
			ExternalSubject: "bad-tz",
			Timezone:        "Mars/Olympus_Mons",
			Enabled:         true,
		}); !errors.Is(err, store.ErrInvalidUser) {
			t.Fatalf("expected ErrInvalidUser for bogus timezone, got %v", err)
		}

		// UpdateUser + TouchUserLastSeen + SetUserEnabled.
		if err := repo.UpdateUser(ctx, store.User{
			ID:          bobID,
			Email:       "bob.updated@family.example",
			DisplayName: "Robert",
			Role:        store.UserRoleAdmin,
			Timezone:    "Europe/London",
			Enabled:     true,
		}); err != nil {
			t.Fatalf("UpdateUser(bob): %v", err)
		}
		seenAt := now.Add(2 * time.Hour)
		if err := repo.TouchUserLastSeen(ctx, bobID, seenAt); err != nil {
			t.Fatalf("TouchUserLastSeen: %v", err)
		}
		bob, err := repo.GetUser(ctx, bobID)
		if err != nil || bob == nil {
			t.Fatalf("GetUser(bob): (%+v, %v)", bob, err)
		}
		if bob.DisplayName != "Robert" || bob.Role != store.UserRoleAdmin || bob.Timezone != "Europe/London" || bob.LastSeenAt == nil || !bob.LastSeenAt.Equal(seenAt) {
			t.Fatalf("unexpected updated bob user: %+v", bob)
		}

		// Updating profile fields with empty Role preserves existing admin role rather than demoting.
		if err := repo.UpdateUser(ctx, store.User{
			ID:          bobID,
			Email:       "bob.updated@family.example",
			DisplayName: "Robert Jr.",
			Timezone:    "America/Chicago",
			Enabled:     true,
		}); err != nil {
			t.Fatalf("UpdateUser(bob preserve role): %v", err)
		}
		bobPreserved, err := repo.GetUser(ctx, bobID)
		if err != nil || bobPreserved == nil || bobPreserved.Role != store.UserRoleAdmin || bobPreserved.DisplayName != "Robert Jr." {
			t.Fatalf("expected UpdateUser with empty Role to preserve admin, got (%+v, %v)", bobPreserved, err)
		}

		allUsers, err := repo.ListUsers(ctx, false)
		if err != nil || len(allUsers) != 2 {
			t.Fatalf("ListUsers(all): (%+v, %v)", allUsers, err)
		}
		found, err := repo.SetUserEnabled(ctx, bobID, false)
		if err != nil || !found {
			t.Fatalf("SetUserEnabled(false): found=%v err=%v", found, err)
		}
		enabledUsers, err := repo.ListUsers(ctx, true)
		if err != nil || len(enabledUsers) != 1 || enabledUsers[0].ID != store.DefaultUserID {
			t.Fatalf("ListUsers(onlyEnabled): (%+v, %v)", enabledUsers, err)
		}
	})

	t.Run("multi_user_isolation", func(t *testing.T) {
		baseRepo := newRepo(t)
		now := time.Date(2026, 6, 20, 9, 0, 0, 0, time.UTC)

		userBID, err := baseRepo.CreateUser(ctx, store.User{
			ExternalSubject: "family-member-b",
			DisplayName:     "User B",
			Role:            store.UserRoleMember,
			Timezone:        "America/Los_Angeles",
			Enabled:         true,
		})
		if err != nil {
			t.Fatalf("CreateUser(B): %v", err)
		}

		repoA := baseRepo.ForUser(store.DefaultUserID)
		repoB := baseRepo.ForUser(userBID)
		if repoA.UserID() != store.DefaultUserID || repoB.UserID() != userBID {
			t.Fatalf("unexpected UserID bindings: A=%d B=%d", repoA.UserID(), repoB.UserID())
		}
		// Closing a derived ForUser handle must be a no-op and leave the shared DB usable.
		if err := repoB.Close(); err != nil {
			t.Fatalf("derived Close(): %v", err)
		}

		// 1. Sources: identical URL allowed per user; cross-user get/mutate/delete blocked.
		srcAID, err := repoA.AddSource(ctx, store.Source{
			Name:    "Shared Wire A",
			URL:     "https://sharedwire.example/rss.xml",
			Kind:    "rss",
			Enabled: true,
		})
		if err != nil {
			t.Fatalf("A AddSource: %v", err)
		}
		srcBID, err := repoB.AddSource(ctx, store.Source{
			Name:    "Shared Wire B",
			URL:     "https://sharedwire.example/rss.xml",
			Kind:    "rss",
			Enabled: true,
		})
		if err != nil {
			t.Fatalf("B AddSource same URL: %v", err)
		}
		if srcAID == srcBID {
			t.Fatalf("expected distinct source IDs for A and B, both got %d", srcAID)
		}
		if got, err := repoB.GetSource(ctx, srcAID); err != nil || got != nil {
			t.Fatalf("B must not see A's source via GetSource, got (%+v, %v)", got, err)
		}
		if listB, err := repoB.ListSources(ctx, false); err != nil || len(listB) != 1 || listB[0].ID != srcBID {
			t.Fatalf("B ListSources leaked A's source: (%+v, %v)", listB, err)
		}
		// B attempting to disable, fail, or delete A's source must leave A's source untouched.
		_ = repoB.SetSourceEnabled(ctx, srcAID, false)
		_, _, _ = repoB.RecordSourceFetchError(ctx, srcAID, now, "injected error")
		_ = repoB.DeleteSource(ctx, srcAID)
		srcA, err := repoA.GetSource(ctx, srcAID)
		if err != nil || srcA == nil || !srcA.Enabled || srcA.ConsecutiveFailures != 0 {
			t.Fatalf("B mutated A's source: (%+v, %v)", srcA, err)
		}

		// 2. Interests: identical path allowed per user; cross-user parent/update/toggle/delete blocked.
		intAID, err := repoA.AddInterest(ctx, nil, "Science", []string{"quantum"}, nil, 1.5, 4)
		if err != nil {
			t.Fatalf("A AddInterest: %v", err)
		}
		if hasB, err := repoB.HasInterests(ctx); err != nil || hasB {
			t.Fatalf("B HasInterests must be false before B adds interests, got (%v, %v)", hasB, err)
		}
		if _, err := repoB.AddInterest(ctx, &intAID, "CrossTenantChild", []string{"leak"}, nil, 1.0, 0); err == nil {
			t.Fatalf("B must not be allowed to parent an interest under A's interest ID")
		}
		intBID, err := repoB.AddInterest(ctx, nil, "Science", []string{"astronomy"}, nil, 1.2, 2)
		if err != nil {
			t.Fatalf("B AddInterest same path: %v", err)
		}
		if err := repoB.UpdateInterest(ctx, intAID, "Hijacked", []string{"bad"}, nil, 2.0, 0); !errors.Is(err, store.ErrInterestNotFound) {
			t.Fatalf("expected ErrInterestNotFound when B updates A's interest, got %v", err)
		}
		if found, err := repoB.SetInterestEnabled(ctx, intAID, false); err != nil || found {
			t.Fatalf("expected found=false when B toggles A's interest, got (%v, %v)", found, err)
		}
		_ = repoB.DeleteInterest(ctx, intAID)
		flatA, err := repoA.ListInterestsFlat(ctx, false)
		if err != nil || len(flatA) != 1 || flatA[0].ID != intAID || !flatA[0].Enabled || flatA[0].Name != "Science" {
			t.Fatalf("B mutated A's interest: (%+v, %v)", flatA, err)
		}

		// 3. Articles, blocked domains, and embeddings isolation.
		if _, err := repoB.UpsertArticle(ctx, store.Article{
			SourceID:      srcAID, // A's source!
			CanonicalURL:  "https://sharedwire.example/cross-source",
			OriginalURL:   "https://sharedwire.example/cross-source",
			Title:         "Cross Source Attempt",
			PublishedAt:   now,
			PaywallStatus: "free",
			ContentHash:   "cross-src",
		}); err == nil {
			t.Fatalf("expected error when B upserts an article referencing A's SourceID")
		}

		artAID, err := repoA.UpsertArticle(ctx, store.Article{
			SourceID:       srcAID,
			CanonicalURL:   "https://sharedwire.example/article-1",
			OriginalURL:    "https://sharedwire.example/article-1",
			Title:          "Alpha Quantum Breakthrough",
			PublishedAt:    now,
			Excerpt:        "Alpha exclusive details.",
			PaywallStatus:  "free",
			ContentHash:    "hash-shared-1",
			MatchedTopics:  []string{"Science"},
			RelevanceScore: 3.0,
		})
		if err != nil {
			t.Fatalf("A UpsertArticle: %v", err)
		}
		artBID, err := repoB.UpsertArticle(ctx, store.Article{
			SourceID:       srcBID,
			CanonicalURL:   "https://sharedwire.example/article-1",
			OriginalURL:    "https://sharedwire.example/article-1",
			Title:          "Beta Astronomy Discovery",
			PublishedAt:    now,
			Excerpt:        "Beta exclusive details.",
			PaywallStatus:  "free",
			ContentHash:    "hash-shared-1",
			MatchedTopics:  []string{"Science"},
			RelevanceScore: 2.5,
		})
		if err != nil {
			t.Fatalf("B UpsertArticle same canonical_url: %v", err)
		}

		// Embeddings isolation: A and B cannot read or overwrite each other's embeddings.
		if err := repoA.UpsertArticleEmbedding(ctx, store.ArticleEmbedding{
			ArticleID: artAID, Model: "test:emb", ContentHash: "hash-shared-1", Dimensions: 2, Vector: []byte{1, 2, 3, 4, 5, 6, 7, 8},
		}); err != nil {
			t.Fatalf("A UpsertArticleEmbedding: %v", err)
		}
		if err := repoB.UpsertArticleEmbedding(ctx, store.ArticleEmbedding{
			ArticleID: artAID, Model: "test:emb", ContentHash: "hack", Dimensions: 2, Vector: []byte{9, 9, 9, 9, 9, 9, 9, 9},
		}); err == nil {
			t.Fatalf("expected error when B upserts embedding for A's article")
		}
		if gotBEmb, err := repoB.GetArticleEmbeddings(ctx, []int64{artAID}, "test:emb"); err != nil || len(gotBEmb) != 0 {
			t.Fatalf("B must not read A's article embeddings by ID, got (%+v, %v)", gotBEmb, err)
		}
		if gotBURL, err := repoB.GetArticleEmbeddingsByCanonicalURL(ctx, []string{"https://sharedwire.example/article-1"}, "test:emb"); err != nil || len(gotBURL) != 0 {
			t.Fatalf("B must not read A's article embeddings by URL, got (%+v, %v)", gotBURL, err)
		}
		if err := repoA.UpsertInterestEmbedding(ctx, store.InterestEmbedding{
			InterestID: intAID, Model: "test:emb", TextHash: "th-a", Dimensions: 2, Vector: []byte{1, 2, 3, 4, 5, 6, 7, 8},
		}); err != nil {
			t.Fatalf("A UpsertInterestEmbedding: %v", err)
		}
		if err := repoB.UpsertInterestEmbedding(ctx, store.InterestEmbedding{
			InterestID: intAID, Model: "test:emb", TextHash: "th-hack", Dimensions: 2, Vector: []byte{9, 9, 9, 9, 9, 9, 9, 9},
		}); err == nil {
			t.Fatalf("expected error when B upserts embedding for A's interest")
		}
		if gotBIntEmb, err := repoB.ListInterestEmbeddings(ctx, "test:emb"); err != nil || len(gotBIntEmb) != 0 {
			t.Fatalf("B must not read A's interest embeddings, got (%+v, %v)", gotBIntEmb, err)
		}
		_ = intBID

		// 4. Editions, stories, FTS search, read/saved state, and cross-day history isolation.
		if err := repoA.SaveEdition(ctx, store.Edition{
			Date: "2026-06-20", GeneratedAt: now, StoryCount: 1, ArticleCount: 1, IntroNote: "Alice Edition",
			Stories: []store.Story{{
				ClusterKey:      "same-cluster-key",
				PrimaryTopic:    "Science",
				Title:           "AlphaOnlySecretToken Quantum Report",
				BriefSummary:    "AlphaOnlySecretToken brief.",
				DetailedSummary: "AlphaOnlySecretToken detail.",
				Score:           3.0,
				Provider:        "openai:gpt-4o-mini",
				Articles:        []store.Article{{ID: artAID}},
			}},
		}); err != nil {
			t.Fatalf("A SaveEdition: %v", err)
		}
		if err := repoB.SaveEdition(ctx, store.Edition{
			Date: "2026-06-20", GeneratedAt: now, StoryCount: 1, ArticleCount: 1, IntroNote: "Bob Edition",
			Stories: []store.Story{{
				ClusterKey:      "same-cluster-key",
				PrimaryTopic:    "Science",
				Title:           "BetaOnlySecretToken Telescope Report",
				BriefSummary:    "BetaOnlySecretToken brief.",
				DetailedSummary: "BetaOnlySecretToken detail.",
				Score:           2.5,
				Provider:        "gemini:gemini-2.5-flash",
				Articles:        []store.Article{{ID: artBID}},
			}},
		}); err != nil {
			t.Fatalf("B SaveEdition same date & cluster_key: %v", err)
		}

		edA, err := repoA.GetLatestEdition(ctx)
		if err != nil || edA == nil || len(edA.Stories) != 1 || edA.IntroNote != "Alice Edition" {
			t.Fatalf("A GetLatestEdition: (%+v, %v)", edA, err)
		}
		edB, err := repoB.GetLatestEdition(ctx)
		if err != nil || edB == nil || len(edB.Stories) != 1 || edB.IntroNote != "Bob Edition" {
			t.Fatalf("B GetLatestEdition: (%+v, %v)", edB, err)
		}
		storyAID := edA.Stories[0].ID
		storyBID := edB.Stories[0].ID

		// Cross-user story read/get/save must fail cleanly with not-found.
		if st, err := repoB.GetStory(ctx, storyAID); err != nil || st != nil {
			t.Fatalf("B must not read A's story, got (%+v, %v)", st, err)
		}
		if found, err := repoB.SetStoryRead(ctx, storyAID, true); err != nil || found {
			t.Fatalf("B must not mark A's story read, got (%v, %v)", found, err)
		}
		if found, err := repoB.SetStorySaved(ctx, storyAID, true); err != nil || found {
			t.Fatalf("B must not bookmark A's story, got (%v, %v)", found, err)
		}
		if found, err := repoA.SetStorySaved(ctx, storyAID, true); err != nil || !found {
			t.Fatalf("A SetStorySaved: (%v, %v)", found, err)
		}

		// FTS search and saved/topic filter isolation.
		hitsBForA, err := repoB.SearchStories(ctx, store.SearchOptions{Query: "AlphaOnlySecretToken"})
		if err != nil || len(hitsBForA) != 0 {
			t.Fatalf("B FTS search leaked A's story: (%+v, %v)", hitsBForA, err)
		}
		hitsAForB, err := repoA.SearchStories(ctx, store.SearchOptions{Query: "BetaOnlySecretToken"})
		if err != nil || len(hitsAForB) != 0 {
			t.Fatalf("A FTS search leaked B's story: (%+v, %v)", hitsAForB, err)
		}
		savedB, err := repoB.SearchStories(ctx, store.SearchOptions{SavedOnly: true})
		if err != nil || len(savedB) != 0 {
			t.Fatalf("B SavedOnly search leaked A's saved story: (%+v, %v)", savedB, err)
		}

		// Cross-day dedup history isolation.
		priorIDsB, _, err := repoB.ListPriorPublishedArticleRefs(ctx, "2026-06-01", now.Add(-24*time.Hour), "2026-06-21")
		if err != nil {
			t.Fatalf("B ListPriorPublishedArticleRefs: %v", err)
		}
		if _, leaked := priorIDsB[artAID]; leaked {
			t.Fatalf("B prior published article refs leaked A's article ID %d", artAID)
		}
		priorStoriesB, err := repoB.ListPriorStories(ctx, "2026-06-01", "2026-06-21")
		if err != nil || len(priorStoriesB) != 1 || priorStoriesB[0].Title != "BetaOnlySecretToken Telescope Report" {
			t.Fatalf("B ListPriorStories leaked A's story: (%+v, %v)", priorStoriesB, err)
		}

		// Blocked domain isolation: A blocking sharedwire.example must NOT mark B's article paywalled!
		_, addedA, markedA, err := repoA.BlockDomainAndMarkArticlesPaywalled(ctx, "sharedwire.example")
		if err != nil || !addedA || markedA != 1 {
			t.Fatalf("A BlockDomainAndMarkArticlesPaywalled: added=%v marked=%d err=%v", addedA, markedA, err)
		}
		if hasB, err := repoB.HasBlockedDomain(ctx, "sharedwire.example"); err != nil || hasB {
			t.Fatalf("B must not inherit A's blocked domain, got (%v, %v)", hasB, err)
		}
		freeB, err := repoB.ListRecentFreeArticles(ctx, now.Add(-time.Hour), 0)
		if err != nil || len(freeB) != 1 || freeB[0].ID != artBID {
			t.Fatalf("A's domain block must not mark B's article paywalled, got (%+v, %v)", freeB, err)
		}

		// 5. AI usage ledger isolation.
		if _, err := repoB.RecordAIUsage(ctx, store.AIUsage{
			CreatedAt: now, Operation: store.AIUsageOpSummarize, Provider: "openai", Model: "gpt-4o-mini",
			StoryID: &storyAID, PromptTokens: 100, CompletionTokens: 50, CostUSD: 0.01, CostKnown: true,
		}); err == nil {
			t.Fatalf("expected error when B records AI usage against A's StoryID")
		}
		if _, err := repoA.RecordAIUsage(ctx, store.AIUsage{
			CreatedAt: now, Operation: store.AIUsageOpSummarize, Provider: "openai", Model: "gpt-4o-mini",
			StoryID: &storyAID, PromptTokens: 1000, CompletionTokens: 200, CostUSD: 0.12, CostKnown: true,
		}); err != nil {
			t.Fatalf("A RecordAIUsage: %v", err)
		}
		if _, err := repoB.RecordAIUsage(ctx, store.AIUsage{
			CreatedAt: now, Operation: store.AIUsageOpSummarize, Provider: "gemini", Model: "gemini-2.5-flash",
			StoryID: &storyBID, PromptTokens: 500, CompletionTokens: 100, CostUSD: 0.03, CostKnown: true,
		}); err != nil {
			t.Fatalf("B RecordAIUsage: %v", err)
		}
		sumA, err := repoA.GetAIUsageSummary(ctx, now.Add(-time.Hour), now.Add(time.Hour))
		if err != nil || sumA.CallCount != 1 || sumA.CostUSD < 0.119 || sumA.CostUSD > 0.121 {
			t.Fatalf("A GetAIUsageSummary leaked B: (%+v, %v)", sumA, err)
		}
		sumB, err := repoB.GetAIUsageSummary(ctx, now.Add(-time.Hour), now.Add(time.Hour))
		if err != nil || sumB.CallCount != 1 || sumB.CostUSD < 0.029 || sumB.CostUSD > 0.031 {
			t.Fatalf("B GetAIUsageSummary leaked A: (%+v, %v)", sumB, err)
		}

		// 6. Runtime, refresh, scheduler, onboarding, and config seeding isolation.
		if err := repoA.SetSchedulerState(ctx, store.SchedulerState{Mode: "daily", Spec: "06:30", Timezone: "UTC", NextRunAt: now.Add(time.Hour)}); err != nil {
			t.Fatalf("A SetSchedulerState: %v", err)
		}
		if err := repoA.SetLastRunStats(ctx, store.LastRunStats{
			CompletedAt:  now,
			EditionDate:  "2026-06-20",
			StoriesBuilt: 5,
			AI: &store.AIRunStatus{
				Summarizer:        "openai:gpt-4o-mini",
				FallbackToLocal:   true,
				FallbackCount:     2,
				LastFallbackError: "HTTP 401: Unauthorized",
				Fallbacks: []store.AIFallbackDiagnostic{
					{Operation: store.AIUsageOpSummarize, Provider: "openai:gpt-4o-mini", Count: 2, LastError: "HTTP 401: Unauthorized"},
				},
			},
		}); err != nil {
			t.Fatalf("A SetLastRunStats: %v", err)
		}
		if err := repoA.SetAIConfig(ctx, store.AIRunStatus{
			Summarizer:            "openai:gpt-4o-mini",
			SummarizerDetailLevel: "standard",
			FallbackToLocal:       true,
			Ranker:                "openai:gpt-4o-mini",
			Embedder:              "ollama:nomic-embed-text",
			FallbackCount:         9,
			LastFallbackError:     "must be stripped by SetAIConfig",
		}); err != nil {
			t.Fatalf("SetAIConfig: %v", err)
		}
		if _, queued, err := repoA.RequestRefresh(ctx); err != nil || !queued {
			t.Fatalf("A RequestRefresh: (%v, %v)", queued, err)
		}
		if err := repoA.SetOnboardingSkipped(ctx, true); err != nil {
			t.Fatalf("A SetOnboardingSkipped: %v", err)
		}
		if err := repoA.SetHideRead(ctx, true); err != nil {
			t.Fatalf("A SetHideRead: %v", err)
		}

		rtA, err := repoA.GetRuntimeStatus(ctx)
		if err != nil || rtA.LastRun == nil || rtA.LastRun.AI == nil || rtA.LastRun.AI.FallbackCount != 2 || len(rtA.LastRun.AI.Fallbacks) != 1 {
			t.Fatalf("A GetRuntimeStatus missing AI fallback diagnostics: (%+v, %v)", rtA, err)
		}
		rtB, err := repoB.GetRuntimeStatus(ctx)
		if err != nil || rtB.Scheduler != nil || rtB.Refresh != nil || rtB.LastRun != nil {
			t.Fatalf("B GetRuntimeStatus leaked A's runtime state: (%+v, %v)", rtB, err)
		}
		if rtB.AIConfig == nil || rtB.AIConfig.Summarizer != "openai:gpt-4o-mini" || rtB.AIConfig.Embedder != "ollama:nomic-embed-text" {
			t.Fatalf("expected instance-wide AIConfig visible to B, got %+v", rtB.AIConfig)
		}
		if rtB.AIConfig.FallbackCount != 0 || rtB.AIConfig.LastFallbackError != "" || len(rtB.AIConfig.Fallbacks) != 0 {
			t.Fatalf("SetAIConfig must strip fallback diagnostics to avoid cross-user leaks: %+v", rtB.AIConfig)
		}
		if claimedB, err := repoB.ClaimRefreshRequest(ctx); err != nil || claimedB {
			t.Fatalf("B must not claim A's refresh request, got (%v, %v)", claimedB, err)
		}
		if skippedB, err := repoB.GetOnboardingSkipped(ctx); err != nil || skippedB {
			t.Fatalf("B must not inherit A's onboarding skipped state, got (%v, %v)", skippedB, err)
		}
		if hideA, err := repoA.GetHideRead(ctx); err != nil || !hideA {
			t.Fatalf("A GetHideRead expected true, got (%v, %v)", hideA, err)
		}
		if hideB, err := repoB.GetHideRead(ctx); err != nil || hideB {
			t.Fatalf("B must not inherit A's hide_read state, got (%v, %v)", hideB, err)
		}
		if err := repoA.SetHideRead(ctx, false); err != nil {
			t.Fatalf("A SetHideRead(false): %v", err)
		}
		if hideA, err := repoA.GetHideRead(ctx); err != nil || hideA {
			t.Fatalf("A GetHideRead expected false after clear, got (%v, %v)", hideA, err)
		}
		// SeedFromConfig on A must not mark B as seeded.
		cfg := config.Default()
		cfg.Sources = []config.SourceConfig{{Name: "Seed Feed", URL: "https://seed.example/rss.xml"}}
		if err := repoA.SeedFromConfig(ctx, cfg); err != nil {
			t.Fatalf("A SeedFromConfig: %v", err)
		}
		sourcesB, err := repoB.ListSources(ctx, false)
		if err != nil || len(sourcesB) != 1 {
			t.Fatalf("A SeedFromConfig leaked into B's sources: (%+v, %v)", sourcesB, err)
		}
	})

	t.Run("auth_credentials_bootstrap_and_last_admin", func(t *testing.T) {
		repo := newRepo(t)

		// Initially zero password users exist (sentinel local user has empty password_hash).
		pwCount, err := repo.CountPasswordUsers(ctx)
		if err != nil || pwCount != 0 {
			t.Fatalf("expected 0 password users initially, got (%d, %v)", pwCount, err)
		}
		localU, err := repo.GetUser(ctx, store.DefaultUserID)
		if err != nil || localU == nil || localU.HasPassword {
			t.Fatalf("expected sentinel user without password, got (%+v, %v)", localU, err)
		}

		// Cannot disable or demote the last enabled admin.
		if _, err := repo.SetUserEnabled(ctx, store.DefaultUserID, false); !errors.Is(err, store.ErrLastAdmin) {
			t.Fatalf("expected ErrLastAdmin disabling sole admin, got %v", err)
		}
		if err := repo.UpdateUser(ctx, store.User{
			ID:          store.DefaultUserID,
			DisplayName: "Local Reader",
			Role:        store.UserRoleMember,
			Enabled:     true,
		}); !errors.Is(err, store.ErrLastAdmin) {
			t.Fatalf("expected ErrLastAdmin demoting sole admin, got %v", err)
		}

		// Seed a source under DefaultUserID before bootstrap to verify single-user data is preserved.
		srcID, err := repo.AddSource(ctx, store.Source{
			Name:    "Pre-Auth Feed",
			URL:     "https://preauth.example/rss.xml",
			Enabled: true,
		})
		if err != nil || srcID <= 0 {
			t.Fatalf("AddSource before bootstrap: id=%d err=%v", srcID, err)
		}

		// First-run BootstrapLocalAdmin upgrades sentinel user 1 in place.
		const fakePHC1 = "$argon2id$v=19$m=65536,t=3,p=1$c2FsdDEyMzQ1Njc4OTA$aGFzaDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNA"
		adminID, err := repo.BootstrapLocalAdmin(ctx, store.User{
			ExternalSubject: "alice",
			DisplayName:     "Alice Admin",
			Email:           "alice@family.example",
			Timezone:        "America/New_York",
		}, fakePHC1)
		if err != nil || adminID != store.DefaultUserID {
			t.Fatalf("BootstrapLocalAdmin: id=%d err=%v (want id=%d)", adminID, err, store.DefaultUserID)
		}

		// Existing data on user 1 belongs to alice seamlessly.
		aliceSources, err := repo.ForUser(adminID).ListSources(ctx, false)
		if err != nil || len(aliceSources) != 1 || aliceSources[0].ID != srcID {
			t.Fatalf("expected pre-auth source preserved for bootstrapped admin, got (%+v, %v)", aliceSources, err)
		}

		// Second bootstrap must fail closed with ErrSetupAlreadyComplete.
		if _, err := repo.BootstrapLocalAdmin(ctx, store.User{
			ExternalSubject: "mallory",
			DisplayName:     "Mallory",
		}, fakePHC1); !errors.Is(err, store.ErrSetupAlreadyComplete) {
			t.Fatalf("expected ErrSetupAlreadyComplete on second bootstrap, got %v", err)
		}

		// GetUserAuthBySubject returns user + password hash.
		gotUser, gotHash, err := repo.GetUserAuthBySubject(ctx, "alice")
		if err != nil || gotUser == nil || !gotUser.HasPassword || gotHash != fakePHC1 {
			t.Fatalf("GetUserAuthBySubject(alice): user=%+v hash=%q err=%v", gotUser, gotHash, err)
		}
		if pwCount, err := repo.CountPasswordUsers(ctx); err != nil || pwCount != 1 {
			t.Fatalf("expected 1 password user, got (%d, %v)", pwCount, err)
		}

		// Update password hash.
		const fakePHC2 = "$argon2id$v=19$m=65536,t=3,p=1$bmV3c2FsdDEyMzQ1Njc$bmV3aGFzaDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTI"
		if err := repo.SetUserPasswordHash(ctx, adminID, fakePHC2); err != nil {
			t.Fatalf("SetUserPasswordHash: %v", err)
		}
		_, updatedHash, err := repo.GetUserAuthBySubject(ctx, "alice")
		if err != nil || updatedHash != fakePHC2 {
			t.Fatalf("expected updated password hash, got (%q, %v)", updatedHash, err)
		}

		// Creating a second admin without a password still protects alice (last enabled password admin).
		bobID, err := repo.CreateUser(ctx, store.User{
			ExternalSubject: "bob",
			DisplayName:     "Bob",
			Role:            store.UserRoleAdmin,
			Enabled:         true,
		})
		if err != nil {
			t.Fatalf("CreateUser(bob): %v", err)
		}
		if _, err := repo.SetUserEnabled(ctx, adminID, false); !errors.Is(err, store.ErrLastAdmin) {
			t.Fatalf("expected ErrLastAdmin disabling sole local-password admin, got %v", err)
		}

		// Once bob also has a password, alice can be demoted or disabled cleanly.
		if err := repo.SetUserPasswordHash(ctx, bobID, fakePHC1); err != nil {
			t.Fatalf("SetUserPasswordHash(bob): %v", err)
		}
		// CreateUserWithPassword inserts user + password atomically.
		carolID, err := repo.CreateUserWithPassword(ctx, store.User{
			ExternalSubject: "carol",
			DisplayName:     "Carol",
			Role:            store.UserRoleMember,
			Enabled:         true,
		}, fakePHC2)
		if err != nil || carolID <= bobID {
			t.Fatalf("CreateUserWithPassword(carol): id=%d err=%v", carolID, err)
		}
		carol, carolHash, err := repo.GetUserAuthBySubject(ctx, "carol")
		if err != nil || carol == nil || !carol.HasPassword || carolHash != fakePHC2 {
			t.Fatalf("expected atomic password hash for carol, got user=%+v hash=%q err=%v", carol, carolHash, err)
		}
		if err := repo.UpdateUser(ctx, store.User{
			ID:          adminID,
			DisplayName: "Alice Member",
			Role:        store.UserRoleMember,
			Enabled:     true,
		}); err != nil {
			t.Fatalf("expected demoting alice allowed when bob is enabled password admin: %v", err)
		}
	})

	t.Run("sessions_lifecycle", func(t *testing.T) {
		repo := newRepo(t)
		now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

		bobID, err := repo.CreateUser(ctx, store.User{
			ExternalSubject: "session-bob",
			DisplayName:     "Session Bob",
			Role:            store.UserRoleMember,
			Enabled:         true,
		})
		if err != nil {
			t.Fatalf("CreateUser: %v", err)
		}

		// Create active and expired sessions.
		if _, err := repo.CreateSession(ctx, store.Session{
			UserID:     store.DefaultUserID,
			TokenHash:  "hash-active-1",
			CreatedAt:  now,
			ExpiresAt:  now.Add(24 * time.Hour),
			LastSeenAt: now,
		}); err != nil {
			t.Fatalf("CreateSession active-1: %v", err)
		}
		if _, err := repo.CreateSession(ctx, store.Session{
			UserID:     store.DefaultUserID,
			TokenHash:  "hash-expired-1",
			CreatedAt:  now.Add(-48 * time.Hour),
			ExpiresAt:  now.Add(-1 * time.Hour),
			LastSeenAt: now.Add(-48 * time.Hour),
		}); err != nil {
			t.Fatalf("CreateSession expired-1: %v", err)
		}
		if _, err := repo.CreateSession(ctx, store.Session{
			UserID:     bobID,
			TokenHash:  "hash-bob-1",
			CreatedAt:  now,
			ExpiresAt:  now.Add(24 * time.Hour),
			LastSeenAt: now,
		}); err != nil {
			t.Fatalf("CreateSession bob-1: %v", err)
		}

		sess, err := repo.GetSessionByTokenHash(ctx, "hash-active-1")
		if err != nil || sess == nil || sess.UserID != store.DefaultUserID || !sess.ExpiresAt.Equal(now.Add(24*time.Hour)) {
			t.Fatalf("GetSessionByTokenHash: (%+v, %v)", sess, err)
		}

		// TouchSession updates last_seen_at.
		later := now.Add(2 * time.Hour)
		if err := repo.TouchSession(ctx, "hash-active-1", later); err != nil {
			t.Fatalf("TouchSession: %v", err)
		}
		sess, err = repo.GetSessionByTokenHash(ctx, "hash-active-1")
		if err != nil || sess == nil || !sess.LastSeenAt.Equal(later) {
			t.Fatalf("expected TouchSession last_seen_at=%v, got (%+v, %v)", later, sess, err)
		}

		// DeleteExpiredSessions deletes only expired rows.
		pruned, err := repo.DeleteExpiredSessions(ctx, now)
		if err != nil || pruned != 1 {
			t.Fatalf("DeleteExpiredSessions: pruned=%d err=%v", pruned, err)
		}
		if got, err := repo.GetSessionByTokenHash(ctx, "hash-expired-1"); err != nil || got != nil {
			t.Fatalf("expected expired session removed, got (%+v, %v)", got, err)
		}

		// DeleteSession revokes a single token without affecting others.
		if err := repo.DeleteSession(ctx, "hash-active-1"); err != nil {
			t.Fatalf("DeleteSession: %v", err)
		}
		if got, err := repo.GetSessionByTokenHash(ctx, "hash-active-1"); err != nil || got != nil {
			t.Fatalf("expected revoked session gone, got (%+v, %v)", got, err)
		}
		if got, err := repo.GetSessionByTokenHash(ctx, "hash-bob-1"); err != nil || got == nil {
			t.Fatalf("expected bob's session still present, got (%+v, %v)", got, err)
		}

		// DeleteUserSessions revokes all sessions for a user.
		if err := repo.DeleteUserSessions(ctx, bobID); err != nil {
			t.Fatalf("DeleteUserSessions: %v", err)
		}
		if got, err := repo.GetSessionByTokenHash(ctx, "hash-bob-1"); err != nil || got != nil {
			t.Fatalf("expected bob's session deleted, got (%+v, %v)", got, err)
		}
	})
}
