package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"sync"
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

func TestPriorPublishedRefsAndStoriesQueries(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srcID, err := st.AddSource(ctx, Source{Name: "Wire", URL: "https://wire.example/rss.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}

	baseTime := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	artOld, err := st.UpsertArticle(ctx, Article{
		SourceID: srcID, CanonicalURL: "https://wire.example/old", OriginalURL: "https://wire.example/old",
		Title: "Old Story", PublishedAt: baseTime, PaywallStatus: "free", ContentHash: "hash-old", RelevanceScore: 3.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	artYesterday, err := st.UpsertArticle(ctx, Article{
		SourceID: srcID, CanonicalURL: "https://wire.example/yest", OriginalURL: "https://wire.example/yest",
		Title: "Yesterday Story", PublishedAt: baseTime.AddDate(0, 0, 9), PaywallStatus: "free", ContentHash: "hash-yest", RelevanceScore: 4.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	artToday, err := st.UpsertArticle(ctx, Article{
		SourceID: srcID, CanonicalURL: "https://wire.example/today", OriginalURL: "https://wire.example/today",
		Title: "Today Story", PublishedAt: baseTime.AddDate(0, 0, 10), PaywallStatus: "free", ContentHash: "hash-today", RelevanceScore: 5.0,
	})
	if err != nil {
		t.Fatal(err)
	}

	saveOne := func(date string, artID int64, title string, isUpdate bool, prevDate, sig string) {
		t.Helper()
		if err := st.SaveEdition(ctx, Edition{
			Date: date, GeneratedAt: baseTime, StoryCount: 1, ArticleCount: 1,
			Stories: []Story{{
				PrimaryTopic:        "Sports",
				Title:               title,
				BriefSummary:        title + " brief",
				DetailedSummary:     title + " detail",
				Score:               4.0,
				Provider:            "extractive",
				IsUpdate:            isUpdate,
				PreviousEditionDate: prevDate,
				ClusterSignature:    sig,
				Articles:            []Article{{ID: artID}},
			}},
		}); err != nil {
			t.Fatalf("SaveEdition %s: %v", date, err)
		}
	}

	saveOne("2026-11-20", artOld, "Old Story", false, "", `{"articles":[{"t":["old"],"b":["old"]}]}`)
	saveOne("2026-11-29", artYesterday, "Yesterday Story", false, "", `{"articles":[{"t":["yesterday"],"b":["yesterday"]}]}`)
	saveOne("2026-11-30", artToday, "Today Update", true, "2026-11-29", `{"articles":[{"t":["today"],"b":["today"]}]}`)

	// Verify round-trip of update metadata on GetEdition and GetStory.
	edToday, err := st.GetEdition(ctx, "2026-11-30")
	if err != nil || edToday == nil || len(edToday.Stories) != 1 {
		t.Fatalf("GetEdition(2026-11-30) failed: ed=%+v err=%v", edToday, err)
	}
	gotStory := edToday.Stories[0]
	if !gotStory.IsUpdate || gotStory.PreviousEditionDate != "2026-11-29" || gotStory.ClusterSignature == "" {
		t.Errorf("expected update metadata preserved, got %+v", gotStory)
	}
	singleStory, err := st.GetStory(ctx, gotStory.ID)
	if err != nil || singleStory == nil || !singleStory.IsUpdate || singleStory.PreviousEditionDate != "2026-11-29" {
		t.Errorf("GetStory did not preserve update metadata: %+v err=%v", singleStory, err)
	}

	// Unbounded query strictly before 2026-11-30: includes old & yesterday, NOT today.
	ids, hashes, err := st.ListPriorPublishedArticleRefs(ctx, "", time.Time{}, "2026-11-30")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ids[artOld]; !ok {
		t.Error("expected artOld in unbounded prior article IDs")
	}
	if _, ok := ids[artYesterday]; !ok {
		t.Error("expected artYesterday in unbounded prior article IDs")
	}
	if _, ok := ids[artToday]; ok {
		t.Error("expected artToday NOT in prior article IDs for same edition date")
	}
	if _, ok := hashes["hash-yest"]; !ok {
		t.Error("expected hash-yest in prior hashes")
	}
	if _, ok := hashes["hash-today"]; ok {
		t.Error("expected hash-today NOT in prior hashes")
	}

	// Bounded query since 2026-11-23 / cutoff 2026-11-28: excludes ancient 2026-11-20 article.
	boundedCutoff := baseTime.AddDate(0, 0, 8)
	boundedIDs, boundedHashes, err := st.ListPriorPublishedArticleRefs(ctx, "2026-11-23", boundedCutoff, "2026-11-30")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := boundedIDs[artOld]; ok {
		t.Error("expected ancient artOld excluded by bounded window")
	}
	if _, ok := boundedIDs[artYesterday]; !ok {
		t.Error("expected artYesterday included in bounded window")
	}
	if _, ok := boundedHashes["hash-old"]; ok {
		t.Error("expected hash-old excluded by bounded window")
	}
	if _, ok := boundedHashes["hash-yest"]; !ok {
		t.Error("expected hash-yest included in bounded window")
	}

	// Query prior stories with lookback since 2026-11-23 before 2026-11-30: only 2026-11-29 qualifies.
	priors, err := st.ListPriorStories(ctx, "2026-11-23", "2026-11-30")
	if err != nil {
		t.Fatal(err)
	}
	if len(priors) != 1 || priors[0].EditionDate != "2026-11-29" {
		t.Fatalf("expected only 2026-11-29 prior story within lookback, got %+v", priors)
	}
}

func TestMigrateLegacyStoriesTable(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.db")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	legacySchema := `
CREATE TABLE editions (
	edition_date TEXT PRIMARY KEY,
	generated_at TEXT NOT NULL,
	story_count INTEGER NOT NULL DEFAULT 0,
	article_count INTEGER NOT NULL DEFAULT 0,
	intro_note TEXT NOT NULL DEFAULT ''
);
CREATE TABLE stories (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	edition_date TEXT NOT NULL REFERENCES editions(edition_date) ON DELETE CASCADE,
	primary_topic TEXT NOT NULL,
	title TEXT NOT NULL,
	brief_summary TEXT NOT NULL,
	detailed_summary TEXT NOT NULL,
	score REAL NOT NULL DEFAULT 0,
	provider TEXT NOT NULL DEFAULT 'extractive',
	created_at TEXT NOT NULL
);
INSERT INTO editions (edition_date, generated_at, story_count, article_count, intro_note)
VALUES ('2026-11-28', '2026-11-28T08:00:00Z', 1, 1, 'legacy');
INSERT INTO stories (edition_date, primary_topic, title, brief_summary, detailed_summary, score, provider, created_at)
VALUES ('2026-11-28', 'Sports', 'Legacy Story', 'Legacy brief', 'Legacy detail', 3.0, 'extractive', '2026-11-28T08:00:00Z');
`
	if _, err := rawDB.Exec(legacySchema); err != nil {
		rawDB.Close()
		t.Fatalf("seed legacy db: %v", err)
	}
	rawDB.Close()

	// Simulate concurrent container startups (aggregator + web) migrating the same legacy DB.
	const workers = 6
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			s, err := Open(dbPath)
			if err != nil {
				errCh <- err
				return
			}
			_ = s.Close()
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Open on legacy db failed: %v", err)
	}

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open legacy db failed: %v", err)
	}
	defer st.Close()

	ed, err := st.GetEdition(context.Background(), "2026-11-28")
	if err != nil || ed == nil || len(ed.Stories) != 1 {
		t.Fatalf("expected migrated legacy edition readable, got ed=%+v err=%v", ed, err)
	}
	if ed.Stories[0].IsUpdate || ed.Stories[0].ClusterSignature != "" {
		t.Errorf("expected default values on migrated legacy story, got %+v", ed.Stories[0])
	}
	// Verify legacy story was backfilled into published_stories for cross-day lookups.
	priors, err := st.ListPriorStories(context.Background(), "", "2026-11-29")
	if err != nil {
		t.Fatalf("ListPriorStories after legacy migration failed: %v", err)
	}
	if len(priors) != 1 || priors[0].Title != "Legacy Story" {
		t.Errorf("expected backfilled legacy story in published_stories, got %+v", priors)
	}
}

func TestDurablePublicationHistoryAcrossReplacementsAndEdits(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srcID, err := st.AddSource(ctx, Source{Name: "Wire", URL: "https://wire.example/rss.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}

	day1 := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	artA, err := st.UpsertArticle(ctx, Article{
		SourceID: srcID, CanonicalURL: "https://wire.example/a", OriginalURL: "https://wire.example/a",
		Title: "Story A", PublishedAt: day1, PaywallStatus: "free", ContentHash: "hash-a-pub", RelevanceScore: 3.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	artB, err := st.UpsertArticle(ctx, Article{
		SourceID: srcID, CanonicalURL: "https://wire.example/b", OriginalURL: "https://wire.example/b",
		Title: "Story B", PublishedAt: day1.Add(time.Hour), PaywallStatus: "free", ContentHash: "hash-b-pub", RelevanceScore: 6.0,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Morning refresh on Day 1 publishes Story A.
	if err := st.SaveEdition(ctx, Edition{
		Date: "2026-11-30", GeneratedAt: day1, StoryCount: 1, ArticleCount: 1,
		Stories: []Story{{
			PrimaryTopic:     "Sports",
			Title:            "Story A",
			BriefSummary:     "Story A brief",
			DetailedSummary:  "Story A detail",
			Score:            3.0,
			Provider:         "extractive",
			ClusterSignature: `{"articles":[{"t":["story","a"],"b":["story","a"]}]}`,
			Articles:         []Article{{ID: artA, ContentHash: "hash-a-pub"}},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Afternoon refresh on Day 1 displaces Story A with higher-scoring Story B.
	if err := st.SaveEdition(ctx, Edition{
		Date: "2026-11-30", GeneratedAt: day1.Add(6 * time.Hour), StoryCount: 1, ArticleCount: 1,
		Stories: []Story{{
			PrimaryTopic:     "Technology",
			Title:            "Story B",
			BriefSummary:     "Story B brief",
			DetailedSummary:  "Story B detail",
			Score:            6.0,
			Provider:         "extractive",
			ClusterSignature: `{"articles":[{"t":["story","b"],"b":["story","b"]}]}`,
			Articles:         []Article{{ID: artB, ContentHash: "hash-b-pub"}},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate Day 2 origin edit overwriting Article A's mutable content_hash before prior lookup.
	if _, err := st.UpsertArticle(ctx, Article{
		SourceID: srcID, CanonicalURL: "https://wire.example/a", OriginalURL: "https://wire.example/a",
		Title: "Story A (revised)", PublishedAt: day1, PaywallStatus: "free", ContentHash: "hash-a-edited", RelevanceScore: 3.0,
	}); err != nil {
		t.Fatal(err)
	}

	// On Day 2, durable history must still remember displaced Story A AND its publication-time hash.
	ids, hashes, err := st.ListPriorPublishedArticleRefs(ctx, "2026-11-23", day1.Add(-24*time.Hour), "2026-12-01")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ids[artA]; !ok {
		t.Error("expected displaced artA preserved in prior published article IDs")
	}
	if _, ok := ids[artB]; !ok {
		t.Error("expected artB in prior published article IDs")
	}
	if _, ok := hashes["hash-a-pub"]; !ok {
		t.Error("expected publication-time hash-a-pub preserved despite later UpsertArticle edit")
	}
	if _, ok := hashes["hash-b-pub"]; !ok {
		t.Error("expected hash-b-pub in prior published hashes")
	}

	priors, err := st.ListPriorStories(ctx, "2026-11-23", "2026-12-01")
	if err != nil {
		t.Fatal(err)
	}
	if len(priors) != 2 {
		t.Fatalf("expected both displaced Story A and Story B retained in published_stories, got %+v", priors)
	}
}

func TestPriorPublishedArticleRefsQueryPlanUsesBoundedIndexes(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cutoff := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	query, args := buildPriorPublishedArticleRefsQuery("2026-11-23", cutoff, "2026-12-01")

	rows, err := st.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN failed: %v", err)
	}
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	plan := strings.Join(details, "\n")
	if strings.Contains(plan, "SCAN ") {
		t.Errorf("expected bounded index SEARCH on all branches without full table SCAN, got:\n%s", plan)
	}
	for _, idx := range []string{"idx_published_articles_date", "idx_articles_published", "idx_published_articles_article"} {
		if !strings.Contains(plan, idx) {
			t.Errorf("expected query plan to use %s, got:\n%s", idx, plan)
		}
	}
}
