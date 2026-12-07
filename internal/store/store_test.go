package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"path/filepath"
	"reflect"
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
CREATE TABLE sources (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL,
	url TEXT NOT NULL UNIQUE,
	kind TEXT NOT NULL DEFAULT 'auto',
	license TEXT NOT NULL DEFAULT '',
	allow_full_copy INTEGER NOT NULL DEFAULT 0,
	enabled INTEGER NOT NULL DEFAULT 1,
	last_fetched_at TEXT,
	created_at TEXT NOT NULL
);
CREATE TABLE articles (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	source_id INTEGER NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
	canonical_url TEXT NOT NULL UNIQUE,
	original_url TEXT NOT NULL,
	title TEXT NOT NULL,
	author TEXT NOT NULL DEFAULT '',
	published_at TEXT NOT NULL,
	excerpt TEXT NOT NULL DEFAULT '',
	full_text TEXT NOT NULL DEFAULT '',
	license TEXT NOT NULL DEFAULT '',
	allow_copy INTEGER NOT NULL DEFAULT 0,
	paywall_status TEXT NOT NULL DEFAULT 'free',
	content_hash TEXT NOT NULL,
	matched_topics_json TEXT NOT NULL DEFAULT '[]',
	relevance_score REAL NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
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
CREATE TABLE story_articles (
	story_id INTEGER NOT NULL REFERENCES stories(id) ON DELETE CASCADE,
	article_id INTEGER NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	PRIMARY KEY (story_id, article_id)
);
INSERT INTO sources (id, name, url, created_at)
VALUES (1, 'Legacy Wire', 'https://legacy.example/rss.xml', '2026-11-28T07:00:00Z');
INSERT INTO articles (id, source_id, canonical_url, original_url, title, published_at, content_hash, created_at)
VALUES (10, 1, 'https://legacy.example/linked-article', 'https://legacy.example/linked-article', 'Linked Legacy Article', '2026-11-28T07:30:00Z', 'legacyhash', '2026-11-28T07:30:00Z');
INSERT INTO editions (edition_date, generated_at, story_count, article_count, intro_note)
VALUES ('2026-11-28', '2026-11-28T08:00:00Z', 2, 1, 'legacy');
INSERT INTO stories (id, edition_date, primary_topic, title, brief_summary, detailed_summary, score, provider, created_at)
VALUES
	(1, '2026-11-28', 'Sports', 'Legacy Story', 'Legacy brief', 'Legacy detail', 4.0, 'extractive', '2026-11-28T08:00:00Z'),
	(2, '2026-11-28', 'Technology', 'Linked Legacy Story', 'Linked brief', 'Linked detail', 3.0, 'extractive', '2026-11-28T08:00:00Z');
INSERT INTO story_articles (story_id, article_id) VALUES (2, 10);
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
	if err != nil || ed == nil || len(ed.Stories) != 2 {
		t.Fatalf("expected 2 migrated legacy stories readable, got ed=%+v err=%v", ed, err)
	}
	if ed.Stories[0].IsUpdate || ed.Stories[0].ClusterSignature != "" {
		t.Errorf("expected default values on migrated legacy story, got %+v", ed.Stories[0])
	}
	if ed.Stories[0].ClusterKey != "legacy:1" {
		t.Errorf("expected unlinked legacy story cluster_key=legacy:1, got %q", ed.Stories[0].ClusterKey)
	}
	wantLinkedKey := ClusterKeyFromURLs([]string{"https://legacy.example/linked-article"})
	if ed.Stories[1].ClusterKey != wantLinkedKey {
		t.Errorf("expected linked legacy story cluster_key=%q, got %q", wantLinkedKey, ed.Stories[1].ClusterKey)
	}
	if ed.Stories[1].SummaryInputHash != "" {
		t.Errorf("expected empty summary_input_hash on legacy row, got %q", ed.Stories[1].SummaryInputHash)
	}
	// Verify legacy stories were backfilled into published_stories for cross-day lookups.
	priors, err := st.ListPriorStories(context.Background(), "", "2026-11-29")
	if err != nil {
		t.Fatalf("ListPriorStories after legacy migration failed: %v", err)
	}
	if len(priors) != 2 {
		t.Errorf("expected 2 backfilled legacy stories in published_stories, got %+v", priors)
	}

	// Verify legacy stories were backfilled into stories_fts (including linked source name).
	ftsHits, err := st.SearchStories(context.Background(), SearchOptions{Query: "Legacy Wire"})
	if err != nil {
		t.Fatalf("SearchStories after legacy migration failed: %v", err)
	}
	if len(ftsHits) != 1 || ftsHits[0].Story.ID != 2 {
		t.Errorf("expected backfilled story 2 matched by source 'Legacy Wire', got %+v", ftsHits)
	}
	if ftsHits[0].Story.ReadAt != nil || ftsHits[0].Story.Saved {
		t.Errorf("expected default unread/unsaved state on legacy row, got %+v", ftsHits[0].Story)
	}

	// Verify re-saving the migrated linked story preserves its original ID (2).
	if err := st.SaveEdition(context.Background(), Edition{
		Date: "2026-11-28", GeneratedAt: time.Now().UTC(), StoryCount: 1, ArticleCount: 1,
		Stories: []Story{{
			ClusterKey:       wantLinkedKey,
			SummaryInputHash: "hash-after-upgrade",
			PrimaryTopic:     "Technology",
			Title:            "Linked Legacy Story Refreshed",
			BriefSummary:     "Refreshed brief",
			DetailedSummary:  "Refreshed detail",
			Score:            4.5,
			Provider:         "extractive",
			Articles:         []Article{{ID: 10, CanonicalURL: "https://legacy.example/linked-article"}},
		}},
	}); err != nil {
		t.Fatalf("SaveEdition after migration failed: %v", err)
	}
	refreshed, err := st.GetEdition(context.Background(), "2026-11-28")
	if err != nil || refreshed == nil || len(refreshed.Stories) != 1 {
		t.Fatalf("expected 1 story after refresh, got %+v err=%v", refreshed, err)
	}
	if refreshed.Stories[0].ID != 2 {
		t.Errorf("expected migrated story ID 2 preserved on refresh, got %d", refreshed.Stories[0].ID)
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

func TestSaveEditionPreservesPermalinksAndUpdatesInPlace(t *testing.T) {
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

	now := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	insertArt := func(slug, title, hash string) Article {
		t.Helper()
		u := "https://wire.example/" + slug
		id, err := st.UpsertArticle(ctx, Article{
			SourceID:       srcID,
			CanonicalURL:   u,
			OriginalURL:    u,
			Title:          title,
			PublishedAt:    now,
			PaywallStatus:  "free",
			ContentHash:    hash,
			RelevanceScore: 4.0,
		})
		if err != nil {
			t.Fatal(err)
		}
		return Article{ID: id, CanonicalURL: u, OriginalURL: u, Title: title, ContentHash: hash}
	}

	artA1 := insertArt("a1", "Story A initial", "hash-a1")
	artA2 := insertArt("a2", "Story A corroboration", "hash-a2")
	artB1 := insertArt("b1", "Story B initial", "hash-b1")
	artC1 := insertArt("c1", "Story C new", "hash-c1")

	keyA1 := ClusterKeyFromArticles([]Article{artA1})
	keyA12 := ClusterKeyFromArticles([]Article{artA1, artA2})
	keyB1 := ClusterKeyFromArticles([]Article{artB1})
	keyC1 := ClusterKeyFromArticles([]Article{artC1})

	// Pass 1: initial edition with Story A and Story B.
	if err := st.SaveEdition(ctx, Edition{
		Date: "2026-12-02", GeneratedAt: now, StoryCount: 2, ArticleCount: 2,
		Stories: []Story{
			{
				ClusterKey:       keyA1,
				SummaryInputHash: "in-a1",
				PrimaryTopic:     "Sports",
				Title:            "Story A v1",
				BriefSummary:     "Brief A v1",
				DetailedSummary:  "Detail A v1",
				Score:            5.0,
				Provider:         "ollama:llama3.2",
				Articles:         []Article{artA1},
			},
			{
				ClusterKey:       keyB1,
				SummaryInputHash: "in-b1",
				PrimaryTopic:     "Tech",
				Title:            "Story B v1",
				BriefSummary:     "Brief B v1",
				DetailedSummary:  "Detail B v1",
				Score:            4.0,
				Provider:         "ollama:llama3.2",
				Articles:         []Article{artB1},
			},
		},
	}); err != nil {
		t.Fatalf("SaveEdition pass 1: %v", err)
	}

	ed1, err := st.GetEdition(ctx, "2026-12-02")
	if err != nil || ed1 == nil || len(ed1.Stories) != 2 {
		t.Fatalf("GetEdition pass 1 failed: ed=%+v err=%v", ed1, err)
	}
	idA := ed1.Stories[0].ID
	createdA := ed1.Stories[0].CreatedAt
	idB := ed1.Stories[1].ID

	// Pass 2: unchanged stories must keep exact IDs and CreatedAt.
	if err := st.SaveEdition(ctx, Edition{
		Date: "2026-12-02", GeneratedAt: now.Add(time.Hour), StoryCount: 2, ArticleCount: 2,
		Stories: []Story{
			{
				ClusterKey:       keyA1,
				SummaryInputHash: "in-a1",
				PrimaryTopic:     "Sports",
				Title:            "Story A v1",
				BriefSummary:     "Brief A v1",
				DetailedSummary:  "Detail A v1",
				Score:            5.0,
				Provider:         "ollama:llama3.2",
				Articles:         []Article{artA1},
			},
			{
				ClusterKey:       keyB1,
				SummaryInputHash: "in-b1",
				PrimaryTopic:     "Tech",
				Title:            "Story B v1",
				BriefSummary:     "Brief B v1",
				DetailedSummary:  "Detail B v1",
				Score:            4.0,
				Provider:         "ollama:llama3.2",
				Articles:         []Article{artB1},
			},
		},
	}); err != nil {
		t.Fatalf("SaveEdition pass 2: %v", err)
	}

	gotA, err := st.GetStory(ctx, idA)
	if err != nil || gotA == nil || gotA.ID != idA || !gotA.CreatedAt.Equal(createdA) {
		t.Fatalf("expected Story A ID=%d and CreatedAt preserved, got %+v err=%v", idA, gotA, err)
	}
	if gotA.ClusterKey != keyA1 || gotA.SummaryInputHash != "in-a1" {
		t.Errorf("expected cluster_key & summary_input_hash round-tripped, got key=%q hash=%q", gotA.ClusterKey, gotA.SummaryInputHash)
	}
	gotB, err := st.GetStory(ctx, idB)
	if err != nil || gotB == nil || gotB.ID != idB {
		t.Fatalf("expected Story B ID=%d preserved, got %+v err=%v", idB, gotB, err)
	}

	// Pass 3: Story A grows to [artA1, artA2], Story B is displaced, Story C is added.
	if err := st.SaveEdition(ctx, Edition{
		Date: "2026-12-02", GeneratedAt: now.Add(2 * time.Hour), StoryCount: 2, ArticleCount: 3,
		Stories: []Story{
			{
				ClusterKey:       keyA12,
				SummaryInputHash: "in-a12",
				PrimaryTopic:     "Sports",
				Title:            "Story A v2",
				BriefSummary:     "Brief A v2",
				DetailedSummary:  "Detail A v2",
				Score:            6.0,
				Provider:         "ollama:llama3.2",
				Articles:         []Article{artA1, artA2},
			},
			{
				ClusterKey:       keyC1,
				SummaryInputHash: "in-c1",
				PrimaryTopic:     "Science",
				Title:            "Story C v1",
				BriefSummary:     "Brief C v1",
				DetailedSummary:  "Detail C v1",
				Score:            4.5,
				Provider:         "ollama:llama3.2",
				Articles:         []Article{artC1},
			},
		},
	}); err != nil {
		t.Fatalf("SaveEdition pass 3: %v", err)
	}

	gotA3, err := st.GetStory(ctx, idA)
	if err != nil || gotA3 == nil {
		t.Fatalf("expected growing Story A to preserve permalink ID=%d, got err=%v", idA, err)
	}
	if gotA3.ClusterKey != keyA12 || gotA3.SummaryInputHash != "in-a12" || gotA3.Title != "Story A v2" || len(gotA3.Articles) != 2 {
		t.Errorf("expected growing Story A updated in place, got %+v", gotA3)
	}
	if goneB, err := st.GetStory(ctx, idB); err != nil || goneB != nil {
		t.Errorf("expected displaced Story B (id=%d) removed from stories, got %+v err=%v", idB, goneB, err)
	}

	ed3, err := st.GetEdition(ctx, "2026-12-02")
	if err != nil || ed3 == nil || len(ed3.Stories) != 2 {
		t.Fatalf("GetEdition pass 3 unexpected: %+v err=%v", ed3, err)
	}
	if ed3.Stories[1].ID == idA || ed3.Stories[1].ID == idB || ed3.Stories[1].ClusterKey != keyC1 {
		t.Errorf("expected Story C to receive a distinct new ID, got %+v", ed3.Stories[1])
	}

	// Durable cross-day history must still retain displaced Story B and its article.
	priorIDs, _, err := st.ListPriorPublishedArticleRefs(ctx, "2026-12-01", now.Add(-time.Hour), "2026-12-03")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := priorIDs[artB1.ID]; !ok {
		t.Errorf("expected displaced artB1 preserved in published_articles")
	}
}

func TestSaveEditionGlobalOverlapMatchingPreservesAllPermalinks(t *testing.T) {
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

	now := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	insertArt := func(slug string) Article {
		t.Helper()
		u := "https://wire.example/" + slug
		id, err := st.UpsertArticle(ctx, Article{
			SourceID:       srcID,
			CanonicalURL:   u,
			OriginalURL:    u,
			Title:          "Article " + slug,
			PublishedAt:    now,
			PaywallStatus:  "free",
			ContentHash:    "hash-" + slug,
			RelevanceScore: 4.0,
		})
		if err != nil {
			t.Fatal(err)
		}
		return Article{ID: id, CanonicalURL: u, OriginalURL: u, Title: "Article " + slug, ContentHash: "hash-" + slug}
	}

	a := insertArt("a")
	b := insertArt("b")
	c := insertArt("c")
	d := insertArt("d")

	// Initial edition: ID 1 has {a,b,c}, ID 2 has {d}.
	if err := st.SaveEdition(ctx, Edition{
		Date: "2026-12-02", GeneratedAt: now, StoryCount: 2, ArticleCount: 4,
		Stories: []Story{
			{
				ClusterKey:      ClusterKeyFromArticles([]Article{a, b, c}),
				PrimaryTopic:    "Sports",
				Title:           "Cluster ABC",
				BriefSummary:    "Brief ABC",
				DetailedSummary: "Detail ABC",
				Score:           5.0,
				Provider:        "extractive",
				Articles:        []Article{a, b, c},
			},
			{
				ClusterKey:      ClusterKeyFromArticles([]Article{d}),
				PrimaryTopic:    "Tech",
				Title:           "Cluster D",
				BriefSummary:    "Brief D",
				DetailedSummary: "Detail D",
				Score:           4.0,
				Provider:        "extractive",
				Articles:        []Article{d},
			},
		},
	}); err != nil {
		t.Fatalf("SaveEdition initial: %v", err)
	}

	ed1, err := st.GetEdition(ctx, "2026-12-02")
	if err != nil || ed1 == nil || len(ed1.Stories) != 2 {
		t.Fatalf("GetEdition initial unexpected: %+v err=%v", ed1, err)
	}
	idABC := ed1.Stories[0].ID
	idD := ed1.Stories[1].ID

	// Reshuffled incoming clusters: {a,d} first, then {b,c}.
	// Global matching must assign {a,d}->idD and {b,c}->idABC, preserving both IDs with total overlap 3.
	keyAD := ClusterKeyFromArticles([]Article{a, d})
	keyBC := ClusterKeyFromArticles([]Article{b, c})
	if err := st.SaveEdition(ctx, Edition{
		Date: "2026-12-02", GeneratedAt: now.Add(time.Hour), StoryCount: 2, ArticleCount: 4,
		Stories: []Story{
			{
				ClusterKey:      keyAD,
				PrimaryTopic:    "Tech",
				Title:           "Cluster AD",
				BriefSummary:    "Brief AD",
				DetailedSummary: "Detail AD",
				Score:           5.0,
				Provider:        "extractive",
				Articles:        []Article{a, d},
			},
			{
				ClusterKey:      keyBC,
				PrimaryTopic:    "Sports",
				Title:           "Cluster BC",
				BriefSummary:    "Brief BC",
				DetailedSummary: "Detail BC",
				Score:           4.0,
				Provider:        "extractive",
				Articles:        []Article{b, c},
			},
		},
	}); err != nil {
		t.Fatalf("SaveEdition reshuffled: %v", err)
	}

	gotABC, err := st.GetStory(ctx, idABC)
	if err != nil || gotABC == nil {
		t.Fatalf("expected idABC (%d) preserved, got err=%v", idABC, err)
	}
	if gotABC.ClusterKey != keyBC {
		t.Errorf("expected idABC (%d) matched to {b,c} (%q), got %q", idABC, keyBC, gotABC.ClusterKey)
	}

	gotD, err := st.GetStory(ctx, idD)
	if err != nil || gotD == nil {
		t.Fatalf("expected idD (%d) preserved, got err=%v", idD, err)
	}
	if gotD.ClusterKey != keyAD {
		t.Errorf("expected idD (%d) matched to {a,d} (%q), got %q", idD, keyAD, gotD.ClusterKey)
	}

	// Verify cardinality takes precedence over a single higher-weight greedy edge:
	// Existing: idABC={b,c}, idD={a,d}. Incoming: {a,b,c} (overlap 2 with idABC, 1 with idD) and {b} (overlap 1 with idABC only).
	// Augmenting path must assign {a,b,c}->idD and {b}->idABC so both surviving IDs are preserved.
	keyABC := ClusterKeyFromArticles([]Article{a, b, c})
	keyB := ClusterKeyFromArticles([]Article{b})
	if err := st.SaveEdition(ctx, Edition{
		Date: "2026-12-02", GeneratedAt: now.Add(2 * time.Hour), StoryCount: 2, ArticleCount: 3,
		Stories: []Story{
			{
				ClusterKey:      keyABC,
				PrimaryTopic:    "Tech",
				Title:           "Cluster ABC2",
				BriefSummary:    "Brief ABC2",
				DetailedSummary: "Detail ABC2",
				Score:           5.0,
				Provider:        "extractive",
				Articles:        []Article{a, b, c},
			},
			{
				ClusterKey:      keyB,
				PrimaryTopic:    "Sports",
				Title:           "Cluster B",
				BriefSummary:    "Brief B",
				DetailedSummary: "Detail B",
				Score:           4.0,
				Provider:        "extractive",
				Articles:        []Article{b},
			},
		},
	}); err != nil {
		t.Fatalf("SaveEdition cardinality precedence: %v", err)
	}

	gotB, err := st.GetStory(ctx, idABC)
	if err != nil || gotB == nil || gotB.ClusterKey != keyB {
		t.Errorf("expected idABC (%d) preserved for {b}, got %+v err=%v", idABC, gotB, err)
	}
	gotABC2, err := st.GetStory(ctx, idD)
	if err != nil || gotABC2 == nil || gotABC2.ClusterKey != keyABC {
		t.Errorf("expected idD (%d) preserved for {a,b,c}, got %+v err=%v", idD, gotABC2, err)
	}
}

func TestStoryReadSavedStateAndPreservationOnRefresh(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srcID, err := st.AddSource(ctx, Source{Name: "RNZ", URL: "https://rnz.example/rss.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	art1ID, err := st.UpsertArticle(ctx, Article{
		SourceID: srcID, CanonicalURL: "https://rnz.example/1", OriginalURL: "https://rnz.example/1",
		Title: "All Blacks squad named", PublishedAt: now, PaywallStatus: "free", ContentHash: "h1", RelevanceScore: 4.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	art2ID, err := st.UpsertArticle(ctx, Article{
		SourceID: srcID, CanonicalURL: "https://rnz.example/2", OriginalURL: "https://rnz.example/2",
		Title: "All Blacks training update", PublishedAt: now.Add(time.Hour), PaywallStatus: "free", ContentHash: "h2", RelevanceScore: 4.5,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := st.SaveEdition(ctx, Edition{
		Date: "2026-12-03", GeneratedAt: now, StoryCount: 1, ArticleCount: 1,
		Stories: []Story{{
			PrimaryTopic:    "Sports > Rugby > NZ All Blacks",
			Title:           "All Blacks squad named",
			BriefSummary:    "Squad announced for autumn series.",
			DetailedSummary: "Full squad details for the autumn series.",
			Score:           4.0,
			Provider:        "extractive",
			Articles:        []Article{{ID: art1ID, CanonicalURL: "https://rnz.example/1"}},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	ed, err := st.GetEdition(ctx, "2026-12-03")
	if err != nil || ed == nil || len(ed.Stories) != 1 {
		t.Fatalf("GetEdition failed: ed=%+v err=%v", ed, err)
	}
	storyID := ed.Stories[0].ID
	if ed.Stories[0].ReadAt != nil || ed.Stories[0].Saved {
		t.Fatalf("expected new story unread and unsaved, got %+v", ed.Stories[0])
	}

	// Non-existent story returns found=false.
	if found, err := st.SetStoryRead(ctx, 999999, true); err != nil || found {
		t.Fatalf("expected SetStoryRead(missing) -> (false, nil), got (%v, %v)", found, err)
	}
	if found, err := st.SetStorySaved(ctx, 999999, true); err != nil || found {
		t.Fatalf("expected SetStorySaved(missing) -> (false, nil), got (%v, %v)", found, err)
	}

	// Mark read & saved.
	if found, err := st.SetStoryRead(ctx, storyID, true); err != nil || !found {
		t.Fatalf("SetStoryRead(true) failed: found=%v err=%v", found, err)
	}
	if found, err := st.SetStorySaved(ctx, storyID, true); err != nil || !found {
		t.Fatalf("SetStorySaved(true) failed: found=%v err=%v", found, err)
	}
	got, err := st.GetStory(ctx, storyID)
	if err != nil || got == nil || got.ReadAt == nil || !got.Saved {
		t.Fatalf("expected story read and saved, got %+v err=%v", got, err)
	}
	firstReadAt := *got.ReadAt

	// Refreshing same-day edition with a growing cluster must preserve read_at and saved.
	if err := st.SaveEdition(ctx, Edition{
		Date: "2026-12-03", GeneratedAt: now.Add(2 * time.Hour), StoryCount: 1, ArticleCount: 2,
		Stories: []Story{{
			PrimaryTopic:    "Sports > Rugby > NZ All Blacks",
			Title:           "All Blacks squad named and training begins",
			BriefSummary:    "Updated brief after afternoon session.",
			DetailedSummary: "Updated detailed summary.",
			Score:           5.0,
			Provider:        "extractive",
			Articles: []Article{
				{ID: art1ID, CanonicalURL: "https://rnz.example/1"},
				{ID: art2ID, CanonicalURL: "https://rnz.example/2"},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	refreshed, err := st.GetStory(ctx, storyID)
	if err != nil || refreshed == nil {
		t.Fatalf("GetStory after refresh failed: %v", err)
	}
	if refreshed.ReadAt == nil || !refreshed.ReadAt.Equal(firstReadAt) {
		t.Errorf("expected read_at %v preserved across SaveEdition, got %v", firstReadAt, refreshed.ReadAt)
	}
	if !refreshed.Saved {
		t.Error("expected saved=true preserved across SaveEdition")
	}

	// Mark unread and unsaved.
	if found, err := st.SetStoryRead(ctx, storyID, false); err != nil || !found {
		t.Fatalf("SetStoryRead(false) failed: found=%v err=%v", found, err)
	}
	if found, err := st.SetStorySaved(ctx, storyID, false); err != nil || !found {
		t.Fatalf("SetStorySaved(false) failed: found=%v err=%v", found, err)
	}
	cleared, err := st.GetStory(ctx, storyID)
	if err != nil || cleared == nil || cleared.ReadAt != nil || cleared.Saved {
		t.Fatalf("expected story unread and unsaved, got %+v err=%v", cleared, err)
	}
}

func TestSearchStoriesFTS5AcrossEditionsAndSync(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srcRNZ, err := st.AddSource(ctx, Source{Name: "RNZ Sport", URL: "https://rnz.example/sport.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	srcArs, err := st.AddSource(ctx, Source{Name: "Ars Technica", URL: "https://ars.example/rss.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	srcExtra, err := st.AddSource(ctx, Source{Name: "Wire Extra", URL: "https://wire.example/rss.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}

	day1 := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)

	insertArt := func(srcID int64, u, title string, pub time.Time) Article {
		t.Helper()
		id, err := st.UpsertArticle(ctx, Article{
			SourceID: srcID, CanonicalURL: u, OriginalURL: u, Title: title,
			PublishedAt: pub, PaywallStatus: "free", ContentHash: "hash:" + u, RelevanceScore: 4.0,
		})
		if err != nil {
			t.Fatal(err)
		}
		return Article{ID: id, CanonicalURL: u}
	}

	artRugby := insertArt(srcRNZ, "https://rnz.example/rugby", "All Blacks win thriller", day1)
	artRugbyCorrob := insertArt(srcExtra, "https://wire.example/rugby", "Rugby test recap", day1)
	artTech := insertArt(srcArs, "https://ars.example/sqlite", "SQLite FTS5 deep dive", day2)
	artCafe := insertArt(srcArs, "https://ars.example/cafe", "Robotics in a Parisian café", day2)
	artDisplaced := insertArt(srcExtra, "https://wire.example/ephemeral", "Ephemeral Quasar News", day2)

	// Archived edition (2026-12-01)
	if err := st.SaveEdition(ctx, Edition{
		Date: "2026-12-01", GeneratedAt: day1, StoryCount: 1, ArticleCount: 2,
		Stories: []Story{{
			PrimaryTopic:    "Sports > Rugby > NZ All Blacks",
			Title:           "All Blacks win Eden Park thriller",
			BriefSummary:    "New Zealand secured a late try against Ireland.",
			DetailedSummary: "In front of a packed Auckland stadium, the forwards dominated the scrum.",
			Score:           5.0,
			Provider:        "extractive",
			Articles:        []Article{artRugby, artRugbyCorrob},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Current edition (2026-12-02)
	if err := st.SaveEdition(ctx, Edition{
		Date: "2026-12-02", GeneratedAt: day2, StoryCount: 3, ArticleCount: 3,
		Stories: []Story{
			{
				PrimaryTopic:    "Technology > Databases",
				Title:           "SQLite FTS5 indexing benchmarks",
				BriefSummary:    "Full-text search scales smoothly on embedded storage.",
				DetailedSummary: "BM25 ranking and unicode61 tokenization handle millions of rows.",
				Score:           4.5,
				Provider:        "extractive",
				Articles:        []Article{artTech},
			},
			{
				PrimaryTopic:    "Sportsball",
				Title:           "Robotics in a Parisian café",
				BriefSummary:    "Automated espresso machines serve morning crowds.",
				DetailedSummary: "A lightweight robotic arm pours lattes without spilling.",
				Score:           3.5,
				Provider:        "extractive",
				Articles:        []Article{artCafe},
			},
			{
				PrimaryTopic:    "Science",
				Title:           "Ephemeral Quasar News",
				BriefSummary:    "This story will be displaced on refresh.",
				DetailedSummary: "Quasar observations from deep space.",
				Score:           2.0,
				Provider:        "extractive",
				Articles:        []Article{artDisplaced},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Search by title across archived edition.
	hits, err := st.SearchStories(ctx, SearchOptions{Query: "Eden Park"})
	if err != nil || len(hits) != 1 || hits[0].Story.EditionDate != "2026-12-01" {
		t.Fatalf("expected archived rugby story for 'Eden Park', got %+v err=%v", hits, err)
	}
	if !strings.Contains(hits[0].Snippet, FTSSnippetStart) || !strings.Contains(hits[0].Snippet, FTSSnippetEnd) {
		t.Errorf("expected highlight markers in snippet, got %q", hits[0].Snippet)
	}
	if len(hits[0].Story.Articles) != 2 {
		t.Errorf("expected 2 hydrated articles on search result, got %d", len(hits[0].Story.Articles))
	}

	// 2. Search by detailed_summary content (not present in title or brief).
	hits, err = st.SearchStories(ctx, SearchOptions{Query: "unicode61"})
	if err != nil || len(hits) != 1 || hits[0].Story.Title != "SQLite FTS5 indexing benchmarks" {
		t.Fatalf("expected detailed_summary match for 'unicode61', got %+v err=%v", hits, err)
	}

	// 3. Search by source name.
	hits, err = st.SearchStories(ctx, SearchOptions{Query: `"RNZ Sport"`})
	if err != nil || len(hits) != 1 || hits[0].Story.Title != "All Blacks win Eden Park thriller" {
		t.Fatalf("expected source_names match for '\"RNZ Sport\"', got %+v err=%v", hits, err)
	}

	// 4. Diacritic-insensitive matching ('cafe' matches 'café').
	hits, err = st.SearchStories(ctx, SearchOptions{Query: "cafe"})
	if err != nil || len(hits) != 1 || hits[0].Story.Title != "Robotics in a Parisian café" {
		t.Fatalf("expected diacritic match for 'cafe', got %+v err=%v", hits, err)
	}

	// 5. Topic prefix filtering: 'Sports' matches 'Sports > Rugby > NZ All Blacks' but NOT 'Sportsball'
	//    and stays case-sensitive ('sports' does not match 'Sports > ...').
	hits, err = st.SearchStories(ctx, SearchOptions{Topic: "Sports"})
	if err != nil || len(hits) != 1 || hits[0].Story.PrimaryTopic != "Sports > Rugby > NZ All Blacks" {
		t.Fatalf("expected only Sports branch match (not Sportsball), got %+v err=%v", hits, err)
	}
	wrongCaseHits, err := st.SearchStories(ctx, SearchOptions{Topic: "sports"})
	if err != nil || len(wrongCaseHits) != 0 {
		t.Fatalf("expected case-sensitive topic branch filter, got %+v err=%v", wrongCaseHits, err)
	}

	// 5b. Short 1-2 char tokens match exact words instead of overly broad prefix wildcards
	//     (e.g. 'Go' must not match 'good' or 'government', and 'ar' must not match 'arm').
	if got := buildFTS5Query(`Go "all blacks" rugb`); got != `"Go" "all blacks" "rugb"*` {
		t.Errorf("buildFTS5Query unexpected output: got %q", got)
	}
	shortMiss, err := st.SearchStories(ctx, SearchOptions{Query: "ar"})
	if err != nil || len(shortMiss) != 0 {
		t.Fatalf("expected 2-char token 'ar' not to prefix-match 'arm'/'Ars', got %+v err=%v", shortMiss, err)
	}

	// 6. SavedOnly filtering (both with empty query and combined with FTS query).
	edTech, _ := st.GetEdition(ctx, "2026-12-02")
	var techStoryID int64
	for _, s := range edTech.Stories {
		if s.Title == "SQLite FTS5 indexing benchmarks" {
			techStoryID = s.ID
		}
	}
	if _, err := st.SetStorySaved(ctx, techStoryID, true); err != nil {
		t.Fatal(err)
	}
	savedOnly, err := st.SearchStories(ctx, SearchOptions{SavedOnly: true})
	if err != nil || len(savedOnly) != 1 || savedOnly[0].Story.ID != techStoryID {
		t.Fatalf("expected 1 saved story, got %+v err=%v", savedOnly, err)
	}
	savedQuery, err := st.SearchStories(ctx, SearchOptions{Query: "SQLite", SavedOnly: true})
	if err != nil || len(savedQuery) != 1 || savedQuery[0].Story.ID != techStoryID {
		t.Fatalf("expected 1 saved SQLite story, got %+v err=%v", savedQuery, err)
	}
	savedMiss, err := st.SearchStories(ctx, SearchOptions{Query: "Eden Park", SavedOnly: true})
	if err != nil || len(savedMiss) != 0 {
		t.Fatalf("expected 0 saved stories for 'Eden Park', got %+v err=%v", savedMiss, err)
	}

	// 7. Malformed / FTS5-operator-heavy queries must NEVER fail with SQL syntax errors.
	trickyQueries := []string{
		`C++`,
		`"unclosed quote rugby`,
		`foo-bar`,
		`AND OR NOT NEAR`,
		`http://example.com/a:b`,
		`Sports > Rugby`,
		`??? --- *** ""`,
	}
	for _, q := range trickyQueries {
		if _, err := st.SearchStories(ctx, SearchOptions{Query: q}); err != nil {
			t.Errorf("SearchStories(%q) returned unexpected error: %v", q, err)
		}
	}

	// 8. Refreshing 2026-12-02 without 'Ephemeral Quasar News' must remove it from stories_fts.
	if err := st.SaveEdition(ctx, Edition{
		Date: "2026-12-02", GeneratedAt: day2.Add(time.Hour), StoryCount: 2, ArticleCount: 2,
		Stories: []Story{
			{
				PrimaryTopic:    "Technology > Databases",
				Title:           "SQLite FTS5 indexing benchmarks",
				BriefSummary:    "Full-text search scales smoothly on embedded storage.",
				DetailedSummary: "BM25 ranking and unicode61 tokenization handle millions of rows.",
				Score:           4.5,
				Provider:        "extractive",
				Articles:        []Article{artTech},
			},
			{
				PrimaryTopic:    "Sportsball",
				Title:           "Robotics in a Parisian café",
				BriefSummary:    "Automated espresso machines serve morning crowds.",
				DetailedSummary: "A lightweight robotic arm pours lattes without spilling.",
				Score:           3.5,
				Provider:        "extractive",
				Articles:        []Article{artCafe},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	staleHits, err := st.SearchStories(ctx, SearchOptions{Query: "Quasar"})
	if err != nil || len(staleHits) != 0 {
		t.Fatalf("expected displaced story removed from stories_fts, got %+v err=%v", staleHits, err)
	}

	// 9. Deleting 'Wire Extra' removes its source name from the surviving rugby story's FTS entry,
	//    while keeping 'RNZ Sport' searchable.
	if err := st.DeleteSource(ctx, srcExtra); err != nil {
		t.Fatal(err)
	}
	deletedSrcHits, err := st.SearchStories(ctx, SearchOptions{Query: `"Wire Extra"`})
	if err != nil || len(deletedSrcHits) != 0 {
		t.Fatalf("expected deleted source 'Wire Extra' removed from stories_fts, got %+v err=%v", deletedSrcHits, err)
	}
	keptSrcHits, err := st.SearchStories(ctx, SearchOptions{Query: `"RNZ Sport"`})
	if err != nil || len(keptSrcHits) != 1 {
		t.Fatalf("expected surviving source 'RNZ Sport' still searchable, got %+v err=%v", keptSrcHits, err)
	}

	// 10. Renaming a source via SyncFromConfig refreshes FTS source_names.
	cfg := config.Default()
	cfg.Sources = []config.SourceConfig{{Name: "Radio New Zealand", URL: "https://rnz.example/sport.xml"}}
	cfg.Interests = nil
	if err := st.SyncFromConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	renamedHits, err := st.SearchStories(ctx, SearchOptions{Query: `"Radio New Zealand"`})
	if err != nil || len(renamedHits) != 1 {
		t.Fatalf("expected renamed source searchable in stories_fts, got %+v err=%v", renamedHits, err)
	}
}

func TestLastRunStatsRoundTrip(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	got, err := st.GetLastRunStats(ctx)
	if err != nil || got != nil {
		t.Fatalf("expected (nil, nil) initially, got (%+v, %v)", got, err)
	}

	completed := time.Date(2026, 12, 3, 6, 30, 15, 0, time.UTC)
	want := LastRunStats{
		CompletedAt:     completed,
		EditionDate:     "2026-12-03",
		StoriesBuilt:    12,
		ArticlesIngest:  29,
		SourcesOK:       6,
		SourcesFailed:   1,
		PaywalledSkip:   4,
		FetchErrorSkip:  2,
		SummariesReused: 3,
		DurationMs:      4210,
	}
	if err := st.SetLastRunStats(ctx, want); err != nil {
		t.Fatalf("SetLastRunStats failed: %v", err)
	}

	got, err = st.GetLastRunStats(ctx)
	if err != nil || got == nil {
		t.Fatalf("GetLastRunStats failed: got=%+v err=%v", got, err)
	}
	if !got.CompletedAt.Equal(completed) || got.EditionDate != want.EditionDate ||
		got.StoriesBuilt != want.StoriesBuilt || got.ArticlesIngest != want.ArticlesIngest ||
		got.SourcesOK != want.SourcesOK || got.SourcesFailed != want.SourcesFailed ||
		got.PaywalledSkip != want.PaywalledSkip || got.FetchErrorSkip != want.FetchErrorSkip ||
		got.SummariesReused != want.SummariesReused || got.DurationMs != want.DurationMs || got.Error != "" {
		t.Errorf("unexpected LastRunStats round-trip: got=%+v want=%+v", got, want)
	}

	// Recording an error run overwrites cleanly.
	wantErr := LastRunStats{
		CompletedAt: completed.Add(time.Hour),
		EditionDate: "2026-12-03",
		Error:       "database disk full",
	}
	if err := st.SetLastRunStats(ctx, wantErr); err != nil {
		t.Fatalf("SetLastRunStats error record failed: %v", err)
	}
	got, err = st.GetLastRunStats(ctx)
	if err != nil || got == nil || got.Error != "database disk full" {
		t.Fatalf("expected persisted error, got %+v err=%v", got, err)
	}
}

func TestRefreshCoordinationLifecycleAndStaleness(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "coord.db")

	stWeb, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open stWeb: %v", err)
	}
	defer stWeb.Close()

	stAgg, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open stAgg: %v", err)
	}
	defer stAgg.Close()

	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	stWeb.nowFunc = func() time.Time { return now }
	stAgg.nowFunc = func() time.Time { return now }

	// Idle: ClaimRefreshRequest returns false.
	claimed, err := stAgg.ClaimRefreshRequest(ctx)
	if err != nil || claimed {
		t.Fatalf("expected idle claim=(false, nil), got (%v, %v)", claimed, err)
	}

	// Web enqueues pending refresh.
	req, queued, err := stWeb.RequestRefresh(ctx)
	if err != nil || !queued || req.State != RefreshStatePending {
		t.Fatalf("expected newly queued pending request, got req=%+v queued=%v err=%v", req, queued, err)
	}

	// Duplicate enqueue while fresh pending returns queued=false.
	req2, queued2, err := stWeb.RequestRefresh(ctx)
	if err != nil || queued2 || req2.State != RefreshStatePending {
		t.Fatalf("expected duplicate pending rejected, got req=%+v queued=%v err=%v", req2, queued2, err)
	}

	// ClearRunningRefresh must preserve a pending request.
	if err := stAgg.ClearRunningRefresh(ctx); err != nil {
		t.Fatalf("ClearRunningRefresh while pending: %v", err)
	}
	peek, err := stWeb.GetRefreshRequest(ctx)
	if err != nil || peek == nil || peek.State != RefreshStatePending {
		t.Fatalf("expected pending request preserved by ClearRunningRefresh, got %+v err=%v", peek, err)
	}

	// Aggregator claims pending request -> transitions to running.
	now = now.Add(2 * time.Second)
	claimed, err = stAgg.ClaimRefreshRequest(ctx)
	if err != nil || !claimed {
		t.Fatalf("expected claim=(true, nil), got (%v, %v)", claimed, err)
	}

	// Second claim while running returns false.
	claimedAgain, err := stAgg.ClaimRefreshRequest(ctx)
	if err != nil || claimedAgain {
		t.Fatalf("expected second claim=(false, nil), got (%v, %v)", claimedAgain, err)
	}

	// Web RequestRefresh while running returns busy (queued=false, state=running).
	reqBusy, queuedBusy, err := stWeb.RequestRefresh(ctx)
	if err != nil || queuedBusy || reqBusy.State != RefreshStateRunning {
		t.Fatalf("expected running busy state, got req=%+v queued=%v err=%v", reqBusy, queuedBusy, err)
	}

	// Stale running state (after RefreshStaleTimeout) can be superseded by a fresh RequestRefresh.
	now = now.Add(RefreshStaleTimeout + time.Minute)
	reqFresh, queuedFresh, err := stWeb.RequestRefresh(ctx)
	if err != nil || !queuedFresh || reqFresh.State != RefreshStatePending {
		t.Fatalf("expected stale running request superseded, got req=%+v queued=%v err=%v", reqFresh, queuedFresh, err)
	}

	// MarkRefreshRunning upgrades pending -> running while preserving RequestedAt, and ClearRunningRefresh clears it.
	if err := stAgg.MarkRefreshRunning(ctx); err != nil {
		t.Fatalf("MarkRefreshRunning: %v", err)
	}
	running, err := stWeb.GetRefreshRequest(ctx)
	if err != nil || running == nil || running.State != RefreshStateRunning || !running.RequestedAt.Equal(reqFresh.RequestedAt) {
		t.Fatalf("expected running state preserving RequestedAt, got %+v err=%v", running, err)
	}
	if err := stAgg.ClearRunningRefresh(ctx); err != nil {
		t.Fatalf("ClearRunningRefresh: %v", err)
	}
	afterClear, err := stWeb.GetRefreshRequest(ctx)
	if err != nil || afterClear != nil {
		t.Fatalf("expected nil after ClearRunningRefresh, got %+v err=%v", afterClear, err)
	}
}

func TestGetRuntimeStatusBatched(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Empty initially.
	rt, err := st.GetRuntimeStatus(ctx)
	if err != nil || rt.Scheduler != nil || rt.Refresh != nil || rt.LastRun != nil {
		t.Fatalf("expected empty RuntimeStatus, got (%+v, %v)", rt, err)
	}

	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	nextRun := time.Date(2026, 3, 8, 6, 30, 0, 0, loc)
	if err := st.SetSchedulerState(ctx, SchedulerState{
		Mode:      "daily",
		Spec:      "06:30",
		Timezone:  "America/New_York",
		NextRunAt: nextRun,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.RequestRefresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.SetLastRunStats(ctx, LastRunStats{
		CompletedAt:  time.Date(2026, 3, 8, 6, 0, 0, 0, time.UTC),
		EditionDate:  "2026-03-08",
		StoriesBuilt: 4,
		SourcesOK:    3,
	}); err != nil {
		t.Fatal(err)
	}

	rt, err = st.GetRuntimeStatus(ctx)
	if err != nil {
		t.Fatalf("GetRuntimeStatus: %v", err)
	}
	if rt.Scheduler == nil || rt.Scheduler.NextRunAt.Location().String() != "America/New_York" || !rt.Scheduler.NextRunAt.Equal(nextRun) {
		t.Errorf("unexpected batched scheduler state: %+v", rt.Scheduler)
	}
	if rt.Refresh == nil || rt.Refresh.State != RefreshStatePending {
		t.Errorf("unexpected batched refresh state: %+v", rt.Refresh)
	}
	if rt.LastRun == nil || rt.LastRun.StoriesBuilt != 4 || rt.LastRun.SourcesOK != 3 {
		t.Errorf("unexpected batched last run stats: %+v", rt.LastRun)
	}
}

func TestUpdateInterestAndAtomicParentRename(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sportsID, err := st.AddInterest(ctx, nil, "Sports", []string{"championship"}, nil, 1.0, 0)
	if err != nil {
		t.Fatal(err)
	}
	rugbyID, err := st.AddInterest(ctx, &sportsID, "Rugby", []string{"rugby"}, []string{"nrl"}, 1.4, 5)
	if err != nil {
		t.Fatal(err)
	}
	abID, err := st.AddInterest(ctx, &rugbyID, "NZ All Blacks", []string{"all blacks"}, nil, 2.0, 8)
	if err != nil {
		t.Fatal(err)
	}
	techID, err := st.AddInterest(ctx, nil, "Technology", []string{"software"}, nil, 1.0, 0)
	if err != nil {
		t.Fatal(err)
	}
	linuxID, err := st.AddInterest(ctx, &techID, "Linux", []string{"kernel"}, nil, 1.5, 0)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Edit keywords, exclusions, weight, and max_stories without renaming; children remain intact.
	if err := st.UpdateInterest(ctx, rugbyID, "Rugby", []string{"rugby union", "six nations"}, []string{"nrl", "rugby league"}, 1.8, 4); err != nil {
		t.Fatalf("UpdateInterest same-name edit failed: %v", err)
	}

	byID := func() map[int64]Interest {
		t.Helper()
		flat, err := st.ListInterestsFlat(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		m := make(map[int64]Interest, len(flat))
		for _, it := range flat {
			m[it.ID] = it
		}
		return m
	}

	got := byID()
	if !reflect.DeepEqual(got[rugbyID].Keywords, []string{"rugby union", "six nations"}) ||
		!reflect.DeepEqual(got[rugbyID].Exclude, []string{"nrl", "rugby league"}) ||
		got[rugbyID].Weight != 1.8 || got[rugbyID].MaxStories != 4 {
		t.Errorf("unexpected updated Rugby node: %+v", got[rugbyID])
	}
	if got[abID].ParentID == nil || *got[abID].ParentID != rugbyID || got[abID].Path != "Sports > Rugby > NZ All Blacks" || got[abID].MaxStories != 8 {
		t.Errorf("expected child NZ All Blacks preserved after parent edit, got %+v", got[abID])
	}

	// 2. Rename root parent -> cascades path updates atomically to children and grandchildren.
	if err := st.UpdateInterest(ctx, sportsID, "Athletics", []string{"world cup", "test match"}, []string{"esports"}, 1.2, 6); err != nil {
		t.Fatalf("UpdateInterest root rename failed: %v", err)
	}
	got = byID()
	if got[sportsID].Name != "Athletics" || got[sportsID].Slug != "athletics" || got[sportsID].Path != "Athletics" || got[sportsID].MaxStories != 6 {
		t.Errorf("unexpected renamed root: %+v", got[sportsID])
	}
	if got[rugbyID].Path != "Athletics > Rugby" {
		t.Errorf("expected child path %q, got %q", "Athletics > Rugby", got[rugbyID].Path)
	}
	if got[abID].Path != "Athletics > Rugby > NZ All Blacks" {
		t.Errorf("expected grandchild path %q, got %q", "Athletics > Rugby > NZ All Blacks", got[abID].Path)
	}
	if got[linuxID].Path != "Technology > Linux" {
		t.Errorf("unrelated branch path should be unchanged, got %q", got[linuxID].Path)
	}

	// 3. Rename middle node -> updates middle node and its grandchild while leaving root intact.
	if err := st.UpdateInterest(ctx, rugbyID, "Rugby Union", []string{"rugby union"}, nil, 1.9, 0); err != nil {
		t.Fatalf("UpdateInterest middle rename failed: %v", err)
	}
	got = byID()
	if got[rugbyID].Path != "Athletics > Rugby Union" || got[rugbyID].Slug != "rugby-union" || len(got[rugbyID].Exclude) != 0 || got[rugbyID].MaxStories != 0 {
		t.Errorf("unexpected renamed middle node: %+v", got[rugbyID])
	}
	if got[abID].Path != "Athletics > Rugby Union > NZ All Blacks" {
		t.Errorf("expected grandchild path updated after middle rename, got %q", got[abID].Path)
	}

	// 4. Conflicting rename rolls back atomically with ErrInterestConflict.
	if err := st.UpdateInterest(ctx, sportsID, "Technology", []string{"conflict"}, nil, 3.0, 2); !errors.Is(err, ErrInterestConflict) {
		t.Fatalf("expected ErrInterestConflict on duplicate path, got %v", err)
	}
	got = byID()
	if got[sportsID].Path != "Athletics" || got[rugbyID].Path != "Athletics > Rugby Union" || got[abID].Path != "Athletics > Rugby Union > NZ All Blacks" {
		t.Errorf("failed rename must roll back parent and descendants atomically: sports=%q rugby=%q ab=%q",
			got[sportsID].Path, got[rugbyID].Path, got[abID].Path)
	}

	// 5. Editing a paused interest preserves Enabled=false.
	if found, err := st.SetInterestEnabled(ctx, sportsID, false); err != nil || !found {
		t.Fatalf("SetInterestEnabled(false): found=%v err=%v", found, err)
	}
	if err := st.UpdateInterest(ctx, sportsID, "World Athletics", []string{"track"}, nil, 1.3, 6); err != nil {
		t.Fatalf("UpdateInterest on paused node failed: %v", err)
	}
	got = byID()
	if got[sportsID].Enabled {
		t.Error("expected UpdateInterest to preserve paused state (Enabled=false)")
	}
	if got[abID].Path != "World Athletics > Rugby Union > NZ All Blacks" {
		t.Errorf("expected grandchild path updated on paused parent rename, got %q", got[abID].Path)
	}

	// 6. Names containing SQL LIKE metacharacters (% and _) only update their actual parent_id descendants.
	pctID, err := st.AddInterest(ctx, nil, "100% C_Sharp", []string{"csharp"}, nil, 1.0, 0)
	if err != nil {
		t.Fatal(err)
	}
	pctChildID, err := st.AddInterest(ctx, &pctID, "ASP.NET", []string{"aspnet"}, nil, 1.2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateInterest(ctx, pctID, "C#", []string{"C#", ".NET"}, nil, 1.5, 0); err != nil {
		t.Fatalf("rename with LIKE metacharacters failed: %v", err)
	}
	got = byID()
	if got[pctChildID].Path != "C# > ASP.NET" {
		t.Errorf("expected child path %q, got %q", "C# > ASP.NET", got[pctChildID].Path)
	}

	// 7. Validation & not-found errors.
	if err := st.UpdateInterest(ctx, 999999, "Ghost", nil, nil, 1.0, 0); !errors.Is(err, ErrInterestNotFound) {
		t.Errorf("expected ErrInterestNotFound for missing ID, got %v", err)
	}
	for _, badName := range []string{"   ", "Sports > Rugby", "Bad\x00Name"} {
		if _, err := st.AddInterest(ctx, nil, badName, nil, nil, 1.0, 0); !errors.Is(err, ErrInvalidInterest) {
			t.Errorf("AddInterest(%q): expected ErrInvalidInterest, got %v", badName, err)
		}
		if err := st.UpdateInterest(ctx, techID, badName, nil, nil, 1.0, 0); !errors.Is(err, ErrInvalidInterest) {
			t.Errorf("UpdateInterest(%q): expected ErrInvalidInterest, got %v", badName, err)
		}
	}
	if _, err := st.AddInterest(ctx, nil, "NegCap", []string{"x"}, nil, 1.0, -1); !errors.Is(err, ErrInvalidInterest) {
		t.Errorf("AddInterest negative maxStories: expected ErrInvalidInterest, got %v", err)
	}
	if err := st.UpdateInterest(ctx, techID, "Technology", []string{"software"}, nil, 1.0, -3); !errors.Is(err, ErrInvalidInterest) {
		t.Errorf("UpdateInterest negative maxStories: expected ErrInvalidInterest, got %v", err)
	}
}

func TestSetInterestEnabledAndParentSuppression(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sportsID, err := st.AddInterest(ctx, nil, "Sports", []string{"championship"}, nil, 1.0, 0)
	if err != nil {
		t.Fatal(err)
	}
	rugbyID, err := st.AddInterest(ctx, &sportsID, "Rugby", []string{"rugby"}, nil, 1.4, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddInterest(ctx, &rugbyID, "NZ All Blacks", []string{"all blacks"}, nil, 2.0, 0); err != nil {
		t.Fatal(err)
	}
	techID, err := st.AddInterest(ctx, nil, "Technology", []string{"software"}, nil, 1.0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddInterest(ctx, &techID, "Go", []string{"golang"}, nil, 1.5, 0); err != nil {
		t.Fatal(err)
	}

	// Unknown ID returns found=false cleanly.
	if found, err := st.SetInterestEnabled(ctx, 999999, false); err != nil || found {
		t.Fatalf("expected (false, nil) for unknown ID, got (%v, %v)", found, err)
	}

	// Pausing root Sports must suppress Rugby and NZ All Blacks in enabled-only queries
	// (never promoting orphaned children to root nodes).
	if found, err := st.SetInterestEnabled(ctx, sportsID, false); err != nil || !found {
		t.Fatalf("SetInterestEnabled(sports, false): found=%v err=%v", found, err)
	}

	enabledFlat, err := st.ListInterestsFlat(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(enabledFlat) != 2 || enabledFlat[0].Path != "Technology" || enabledFlat[1].Path != "Technology > Go" {
		t.Fatalf("expected only Technology branch in enabled flat list, got %+v", enabledFlat)
	}

	enabledTree, err := st.ListInterestTree(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(enabledTree) != 1 || enabledTree[0].Path != "Technology" || len(enabledTree[0].Children) != 1 || enabledTree[0].Children[0].Path != "Technology > Go" {
		t.Fatalf("expected disabled parent to suppress descendants in ListInterestTree(true), got %+v", enabledTree)
	}

	// Full tree still retains the paused node and its enabled descendants for UI and matcher inspection.
	fullTree, err := st.ListInterestTree(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(fullTree) != 2 || fullTree[0].Enabled || len(fullTree[0].Children) != 1 || !fullTree[0].Children[0].Enabled {
		t.Fatalf("expected full tree to preserve disabled parent with intact children, got %+v", fullTree)
	}

	// Re-enable Sports and pause middle node Rugby -> Sports stays active, NZ All Blacks is suppressed.
	if found, err := st.SetInterestEnabled(ctx, sportsID, true); err != nil || !found {
		t.Fatalf("SetInterestEnabled(sports, true): found=%v err=%v", found, err)
	}
	if found, err := st.SetInterestEnabled(ctx, rugbyID, false); err != nil || !found {
		t.Fatalf("SetInterestEnabled(rugby, false): found=%v err=%v", found, err)
	}
	enabledTree, err = st.ListInterestTree(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(enabledTree) != 2 || enabledTree[0].Path != "Sports" || len(enabledTree[0].Children) != 0 {
		t.Fatalf("expected Sports active with paused Rugby branch suppressed, got %+v", enabledTree)
	}
}

func TestImportSourcesDeduplicationAndValidation(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.AddSource(ctx, Source{
		Name:    "Existing Feed",
		URL:     "https://existing.example/rss.xml",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	res, err := st.ImportSources(ctx, []Source{
		{Name: "Existing Duplicate", URL: "https://existing.example/rss.xml", Enabled: true},
		{Name: "New RSS", URL: "https://new1.example/rss.xml", Kind: "rss", Enabled: true},
		{Name: "In-Batch Duplicate", URL: "https://new1.example/rss.xml", Enabled: true},
		{Name: "", URL: "http://new2.example/atom.xml", Enabled: true},
		{Name: "Bad Scheme", URL: "file:///etc/passwd", Enabled: true},
		{Name: "Empty URL", URL: "   ", Enabled: true},
	})
	if err != nil {
		t.Fatalf("ImportSources: %v", err)
	}
	if res.Added != 2 || res.Duplicate != 2 || res.Invalid != 2 {
		t.Fatalf("unexpected ImportSourcesResult: %+v (want Added=2 Duplicate=2 Invalid=2)", res)
	}

	all, err := st.ListSources(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("expected 3 total sources after import, got %d: %+v", len(all), all)
	}

	// Verify existing source name was NOT overwritten by duplicate import entry.
	byURL := make(map[string]Source, len(all))
	for _, s := range all {
		byURL[s.URL] = s
	}
	if byURL["https://existing.example/rss.xml"].Name != "Existing Feed" {
		t.Errorf("existing source name should be preserved, got %q", byURL["https://existing.example/rss.xml"].Name)
	}
	if byURL["http://new2.example/atom.xml"].Name != "http://new2.example/atom.xml" {
		t.Errorf("blank name should fall back to URL, got %q", byURL["http://new2.example/atom.xml"].Name)
	}
}

func TestSourceHealthTrackingBackoffAndReset(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Verify exponential backoff schedule, cap, and overflow safety.
	backoffCases := []struct {
		failures int
		want     time.Duration
	}{
		{0, 0},
		{-1, 0},
		{1, 30 * time.Minute},
		{2, 1 * time.Hour},
		{3, 2 * time.Hour},
		{4, 4 * time.Hour},
		{5, 8 * time.Hour},
		{6, 16 * time.Hour},
		{7, 24 * time.Hour},
		{50, 24 * time.Hour},
		{1000, 24 * time.Hour},
	}
	for _, tc := range backoffCases {
		if got := SourceBackoffDuration(tc.failures); got != tc.want {
			t.Errorf("SourceBackoffDuration(%d) = %v, want %v", tc.failures, got, tc.want)
		}
	}

	id, err := st.AddSource(ctx, Source{
		Name:    "Health Test Feed",
		URL:     "https://health.example/rss.xml",
		Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Brand-new source starts as pending with no errors or backoff.
	src, err := st.GetSource(ctx, id)
	if err != nil || src == nil {
		t.Fatalf("GetSource(%d): src=%+v err=%v", id, src, err)
	}
	if src.HealthStatus() != SourceHealthPending {
		t.Errorf("new source HealthStatus = %q, want %q", src.HealthStatus(), SourceHealthPending)
	}

	t0 := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	if err := st.RecordSourceFetchSuccess(ctx, id, t0, `"etag-v1"`, "Fri, 04 Dec 2026 10:00:00 GMT"); err != nil {
		t.Fatalf("RecordSourceFetchSuccess: %v", err)
	}
	src, err = st.GetSource(ctx, id)
	if err != nil || src == nil {
		t.Fatal(err)
	}
	if src.HealthStatus() != SourceHealthHealthy {
		t.Errorf("expected healthy after success, got %q", src.HealthStatus())
	}
	if src.ETag != `"etag-v1"` || src.LastModified != "Fri, 04 Dec 2026 10:00:00 GMT" {
		t.Errorf("validators not persisted: etag=%q lm=%q", src.ETag, src.LastModified)
	}
	if src.LastFetchedAt == nil || !src.LastFetchedAt.Equal(t0) {
		t.Errorf("unexpected LastFetchedAt: %v", src.LastFetchedAt)
	}

	// Failure 1 -> warning, 30m backoff, whitespace-normalized error, validators preserved.
	t1 := t0.Add(10 * time.Minute)
	n, nextRetry, err := st.RecordSourceFetchError(ctx, id, t1, "http 404\n\tfetching feed")
	if err != nil {
		t.Fatalf("RecordSourceFetchError #1: %v", err)
	}
	if n != 1 || !nextRetry.Equal(t1.Add(30*time.Minute)) {
		t.Errorf("failure #1: count=%d nextRetry=%v want 1, %v", n, nextRetry, t1.Add(30*time.Minute))
	}
	src, _ = st.GetSource(ctx, id)
	if src.HealthStatus() != SourceHealthWarning {
		t.Errorf("expected warning after 1 failure, got %q", src.HealthStatus())
	}
	if src.LastError != "http 404 fetching feed" {
		t.Errorf("expected normalized LastError, got %q", src.LastError)
	}
	if !src.InBackoff(t1.Add(15 * time.Minute)) {
		t.Error("expected source to be in backoff 15m after failure #1")
	}
	if src.InBackoff(t1.Add(30 * time.Minute)) {
		t.Error("expected source backoff to expire at exact nextRetryAt")
	}
	if src.ETag != `"etag-v1"` {
		t.Errorf("expected ETag preserved on fetch error, got %q", src.ETag)
	}

	// Failure 2 -> still warning (1h backoff); failure 3 -> failing (2h backoff).
	t2 := t1.Add(35 * time.Minute)
	if n, _, err = st.RecordSourceFetchError(ctx, id, t2, "http 503"); err != nil || n != 2 {
		t.Fatalf("failure #2: n=%d err=%v", n, err)
	}
	src, _ = st.GetSource(ctx, id)
	if src.HealthStatus() != SourceHealthWarning {
		t.Errorf("expected warning after 2 failures, got %q", src.HealthStatus())
	}

	t3 := t2.Add(65 * time.Minute)
	longErr := strings.Repeat("x", maxSourceErrorRunes+100)
	if n, nextRetry, err = st.RecordSourceFetchError(ctx, id, t3, longErr); err != nil || n != 3 {
		t.Fatalf("failure #3: n=%d err=%v", n, err)
	}
	if !nextRetry.Equal(t3.Add(2 * time.Hour)) {
		t.Errorf("failure #3 nextRetry=%v want %v", nextRetry, t3.Add(2*time.Hour))
	}
	src, _ = st.GetSource(ctx, id)
	if src.HealthStatus() != SourceHealthFailing {
		t.Errorf("expected failing after 3 failures, got %q", src.HealthStatus())
	}
	if len([]rune(src.LastError)) != maxSourceErrorRunes {
		t.Errorf("expected LastError truncated to %d runes, got %d", maxSourceErrorRunes, len([]rune(src.LastError)))
	}

	// ResetSourceBackoff clears next_retry_at without wiping failure history.
	if err := st.ResetSourceBackoff(ctx, id); err != nil {
		t.Fatalf("ResetSourceBackoff: %v", err)
	}
	src, _ = st.GetSource(ctx, id)
	if src.NextRetryAt != nil || src.ConsecutiveFailures != 3 {
		t.Errorf("after ResetSourceBackoff: nextRetry=%v failures=%d", src.NextRetryAt, src.ConsecutiveFailures)
	}

	// Re-enabling a paused source clears backoff too.
	_, _, _ = st.RecordSourceFetchError(ctx, id, t3.Add(time.Minute), "timeout")
	if err := st.SetSourceEnabled(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSourceEnabled(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	src, _ = st.GetSource(ctx, id)
	if !src.Enabled || src.NextRetryAt != nil {
		t.Errorf("re-enabling should clear backoff: enabled=%v nextRetry=%v", src.Enabled, src.NextRetryAt)
	}

	// Control-character validator injection (CRLF, BEL, DEL) is rejected cleanly; recovery resets failures and errors.
	t4 := t3.Add(3 * time.Hour)
	if err := st.RecordSourceFetchSuccess(ctx, id, t4, "bad\x07header", "bad\x7flm"); err != nil {
		t.Fatal(err)
	}
	src, _ = st.GetSource(ctx, id)
	if src.ETag != "" || src.LastModified != "" {
		t.Errorf("expected BEL/DEL control chars rejected in validators: etag=%q lm=%q", src.ETag, src.LastModified)
	}
	if err := st.RecordSourceFetchSuccess(ctx, id, t4, "bad\r\nheader", "valid-lm"); err != nil {
		t.Fatal(err)
	}
	src, _ = st.GetSource(ctx, id)
	if src.HealthStatus() != SourceHealthHealthy || src.ConsecutiveFailures != 0 || src.LastError != "" || src.LastErrorAt != nil || src.NextRetryAt != nil {
		t.Errorf("expected clean recovery, got %+v", src)
	}
	if src.ETag != "" || src.LastModified != "valid-lm" {
		t.Errorf("expected CRLF ETag rejected and valid LastModified kept: etag=%q lm=%q", src.ETag, src.LastModified)
	}

	// Non-existent source returns (nil, nil).
	missing, err := st.GetSource(ctx, 999999)
	if err != nil || missing != nil {
		t.Errorf("GetSource(missing) = (%+v, %v), want (nil, nil)", missing, err)
	}
}

func TestMigrateLegacySourcesHealthColumns(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy-sources.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rawDB.Exec(`
CREATE TABLE sources (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL,
	url TEXT NOT NULL UNIQUE,
	kind TEXT NOT NULL DEFAULT 'auto',
	license TEXT NOT NULL DEFAULT '',
	allow_full_copy INTEGER NOT NULL DEFAULT 0,
	enabled INTEGER NOT NULL DEFAULT 1,
	last_fetched_at TEXT,
	created_at TEXT NOT NULL
);
INSERT INTO sources (id, name, url, last_fetched_at, created_at)
VALUES (1, 'Old Wire', 'https://old.example/rss.xml', '2026-12-01T08:00:00Z', '2026-12-01T07:00:00Z');`)
	if err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	rawDB.Close()

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open migrated db: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	src, err := st.GetSource(ctx, 1)
	if err != nil || src == nil {
		t.Fatalf("GetSource(1) after migration: src=%+v err=%v", src, err)
	}
	if src.Name != "Old Wire" || src.HealthStatus() != SourceHealthHealthy || src.ConsecutiveFailures != 0 || src.ETag != "" {
		t.Errorf("unexpected migrated source: %+v", src)
	}
	if _, _, err := st.RecordSourceFetchError(ctx, 1, time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC), "http 403"); err != nil {
		t.Fatalf("RecordSourceFetchError on migrated source: %v", err)
	}
	src, _ = st.GetSource(ctx, 1)
	if src.ConsecutiveFailures != 1 || src.LastError != "http 403" || src.NextRetryAt == nil {
		t.Errorf("migrated health columns did not persist: %+v", src)
	}
}

func TestRecordSourceFetchErrorConcurrentWriters(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "concurrent-errors.db")

	st1, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st1.Close()

	st2, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	id, err := st1.AddSource(ctx, Source{Name: "Shared Feed", URL: "https://shared.example/rss.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}

	const perStore = 10
	start := make(chan struct{})
	errCh := make(chan error, perStore*2)
	var wg sync.WaitGroup
	when := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	for _, st := range []*Store{st1, st2} {
		for i := 0; i < perStore; i++ {
			wg.Add(1)
			go func(s *Store) {
				defer wg.Done()
				<-start
				if _, _, err := s.RecordSourceFetchError(ctx, id, when, "http 503"); err != nil {
					errCh <- err
				}
			}(st)
		}
	}
	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent RecordSourceFetchError failed: %v", err)
	}
	src, err := st1.GetSource(ctx, id)
	if err != nil || src == nil {
		t.Fatalf("GetSource: src=%+v err=%v", src, err)
	}
	if src.ConsecutiveFailures != perStore*2 {
		t.Errorf("ConsecutiveFailures = %d, want %d", src.ConsecutiveFailures, perStore*2)
	}
}

func TestBlockedDomainsAndMarkArticlesPaywalled(t *testing.T) {
	ctx := context.Background()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srcID, err := st.AddSource(ctx, Source{
		Name:    "Mixed Feed",
		URL:     "https://mixed.example.org/rss.xml",
		Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	articles := []Article{
		{
			SourceID:       srcID,
			CanonicalURL:   "https://www.paywall.example.com/news/1",
			OriginalURL:    "https://www.paywall.example.com/news/1",
			Title:          "Exact domain article",
			PublishedAt:    now,
			FullText:       "Cached text that must be wiped",
			AllowCopy:      true,
			PaywallStatus:  "free",
			ContentHash:    "h1",
			RelevanceScore: 2.0,
		},
		{
			SourceID:       srcID,
			CanonicalURL:   "https://sports.paywall.example.com/news/2",
			OriginalURL:    "https://sports.paywall.example.com/news/2",
			Title:          "Subdomain article",
			PublishedAt:    now,
			PaywallStatus:  "free",
			ContentHash:    "h2",
			RelevanceScore: 2.0,
		},
		{
			SourceID:       srcID,
			CanonicalURL:   "https://cdn.redirect.example.org/story-3",
			OriginalURL:    "https://paywall.example.com/original-3",
			Title:          "Matched via original URL",
			PublishedAt:    now,
			PaywallStatus:  "free",
			ContentHash:    "h3",
			RelevanceScore: 2.0,
		},
		{
			SourceID:       srcID,
			CanonicalURL:   "https://notpaywall.example.com/news/4",
			OriginalURL:    "https://notpaywall.example.com/news/4",
			Title:          "Similar suffix domain must stay free",
			PublishedAt:    now,
			PaywallStatus:  "free",
			ContentHash:    "h4",
			RelevanceScore: 2.0,
		},
		{
			SourceID:       srcID,
			CanonicalURL:   "https://open.example.org/about/paywall.example.com",
			OriginalURL:    "https://open.example.org/about/paywall.example.com",
			Title:          "Path mention must stay free",
			PublishedAt:    now,
			PaywallStatus:  "free",
			ContentHash:    "h5",
			RelevanceScore: 2.0,
		},
	}
	for _, a := range articles {
		if _, err := st.UpsertArticle(ctx, a); err != nil {
			t.Fatalf("UpsertArticle(%s): %v", a.CanonicalURL, err)
		}
	}

	// Reject invalid domains.
	if _, _, _, err := st.BlockDomainAndMarkArticlesPaywalled(ctx, "not a domain"); !errors.Is(err, ErrInvalidDomain) {
		t.Fatalf("expected ErrInvalidDomain, got %v", err)
	}

	// Block domain via URL/www input and mark matching articles paywalled atomically.
	domain, added, marked, err := st.BlockDomainAndMarkArticlesPaywalled(ctx, "https://WWW.Paywall.Example.com/news/1")
	if err != nil {
		t.Fatalf("BlockDomainAndMarkArticlesPaywalled: %v", err)
	}
	if domain != "paywall.example.com" || !added || marked != 3 {
		t.Fatalf("got domain=%q added=%v marked=%d, want paywall.example.com / true / 3", domain, added, marked)
	}

	// Idempotent re-block reports added=false and marked=0.
	domain2, added2, marked2, err := st.BlockDomainAndMarkArticlesPaywalled(ctx, "paywall.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if domain2 != "paywall.example.com" || added2 || marked2 != 0 {
		t.Fatalf("second block got domain=%q added=%v marked=%d, want paywall.example.com / false / 0", domain2, added2, marked2)
	}

	// Verify only the 2 unrelated articles remain free and cached FullText on paywalled article is cleared.
	free, err := st.ListRecentFreeArticles(ctx, now.Add(-time.Hour), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(free) != 2 {
		t.Fatalf("expected 2 remaining free articles, got %d: %+v", len(free), free)
	}
	var paywallStatus, fullText string
	var allowCopy int
	if err := st.db.QueryRowContext(ctx, `SELECT paywall_status, allow_copy, full_text FROM articles WHERE canonical_url = ?`,
		"https://www.paywall.example.com/news/1").Scan(&paywallStatus, &allowCopy, &fullText); err != nil {
		t.Fatal(err)
	}
	if paywallStatus != "paywalled" || allowCopy != 0 || fullText != "" {
		t.Errorf("expected paywalled/allow_copy=0/empty full_text, got %q / %d / %q", paywallStatus, allowCopy, fullText)
	}

	// List, Has, and Remove custom blocked domains.
	list, err := st.ListBlockedDomains(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Domain != "paywall.example.com" || list[0].CreatedAt.IsZero() {
		t.Fatalf("ListBlockedDomains = %+v, want 1 entry for paywall.example.com", list)
	}
	has, err := st.HasBlockedDomain(ctx, "www.paywall.example.com")
	if err != nil || !has {
		t.Fatalf("HasBlockedDomain = %v, %v; want true, nil", has, err)
	}

	removed, err := st.RemoveBlockedDomain(ctx, "paywall.example.com")
	if err != nil || !removed {
		t.Fatalf("RemoveBlockedDomain = %v, %v; want true, nil", removed, err)
	}
	removedAgain, err := st.RemoveBlockedDomain(ctx, "paywall.example.com")
	if err != nil || removedAgain {
		t.Fatalf("second RemoveBlockedDomain = %v, %v; want false, nil", removedAgain, err)
	}
	listAfter, err := st.ListBlockedDomains(ctx)
	if err != nil || len(listAfter) != 0 {
		t.Fatalf("expected empty blocked_domains after remove, got %+v (err=%v)", listAfter, err)
	}
}

func TestArticleAndInterestEmbeddingsPersistenceAndCascade(t *testing.T) {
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
	oldTime := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	artID, err := st.UpsertArticle(ctx, Article{
		SourceID:      srcID,
		CanonicalURL:  "https://wire.example/a1",
		OriginalURL:   "https://wire.example/a1",
		Title:         "Central bank adjusts policy",
		PublishedAt:   oldTime,
		PaywallStatus: "free",
		ContentHash:   "hash-a1",
	})
	if err != nil {
		t.Fatal(err)
	}

	blob := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	if err := st.UpsertArticleEmbedding(ctx, ArticleEmbedding{
		ArticleID:   artID,
		Model:       "ollama:nomic-embed-text",
		ContentHash: "hash-a1",
		Dimensions:  2,
		Vector:      blob,
	}); err != nil {
		t.Fatalf("UpsertArticleEmbedding: %v", err)
	}

	// Lookup by ID and by canonical URL matches model; other model returns empty.
	byID, err := st.GetArticleEmbeddings(ctx, []int64{artID}, "ollama:nomic-embed-text")
	if err != nil {
		t.Fatalf("GetArticleEmbeddings: %v", err)
	}
	if got, ok := byID[artID]; !ok || !reflect.DeepEqual(got.Vector, blob) || got.ContentHash != "hash-a1" || got.Dimensions != 2 {
		t.Fatalf("unexpected article embedding by ID: %+v", got)
	}
	byURL, err := st.GetArticleEmbeddingsByCanonicalURL(ctx, []string{"https://wire.example/a1"}, "ollama:nomic-embed-text")
	if err != nil {
		t.Fatalf("GetArticleEmbeddingsByCanonicalURL: %v", err)
	}
	if got, ok := byURL["https://wire.example/a1"]; !ok || !reflect.DeepEqual(got.Vector, blob) {
		t.Fatalf("unexpected article embedding by URL: %+v", got)
	}
	otherModel, err := st.GetArticleEmbeddings(ctx, []int64{artID}, "openai:text-embedding-3-small")
	if err != nil || len(otherModel) != 0 {
		t.Fatalf("expected empty map for different model, got %+v err=%v", otherModel, err)
	}

	// Interest embedding upsert & cascade delete.
	intID, err := st.AddInterest(ctx, nil, "Economics", []string{"inflation", "central bank"}, nil, 1.0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertInterestEmbedding(ctx, InterestEmbedding{
		InterestID: intID,
		Model:      "ollama:nomic-embed-text",
		TextHash:   "th-1",
		Dimensions: 2,
		Vector:     blob,
	}); err != nil {
		t.Fatalf("UpsertInterestEmbedding: %v", err)
	}
	intEmbs, err := st.ListInterestEmbeddings(ctx, "ollama:nomic-embed-text")
	if err != nil || len(intEmbs) != 1 || !reflect.DeepEqual(intEmbs[intID].Vector, blob) {
		t.Fatalf("unexpected interest embeddings: %+v err=%v", intEmbs, err)
	}
	if err := st.DeleteInterest(ctx, intID); err != nil {
		t.Fatal(err)
	}
	intEmbsAfter, err := st.ListInterestEmbeddings(ctx, "ollama:nomic-embed-text")
	if err != nil || len(intEmbsAfter) != 0 {
		t.Fatalf("expected interest_embeddings cascade deleted, got %+v err=%v", intEmbsAfter, err)
	}

	// Prior story embedding saved in SaveEdition and loaded in ListPriorStories.
	ed := Edition{
		Date:        "2026-01-01",
		GeneratedAt: oldTime,
		StoryCount:  1,
		Stories: []Story{{
			EditionDate:      "2026-01-01",
			ClusterKey:       "ck-1",
			PrimaryTopic:     "Economics",
			Title:            "Rate decision",
			BriefSummary:     "Central bank adjusts policy.",
			DetailedSummary:  "Details.",
			Score:            2.0,
			Provider:         "extractive",
			ClusterSignature: `{"articles":[]}`,
			EmbeddingBlob:    blob,
			EmbeddingModel:   "ollama:nomic-embed-text",
		}},
	}
	if err := st.SaveEdition(ctx, ed); err != nil {
		t.Fatalf("SaveEdition: %v", err)
	}
	priors, err := st.ListPriorStories(ctx, "2025-12-25", "2026-01-02")
	if err != nil || len(priors) != 1 {
		t.Fatalf("ListPriorStories: len=%d err=%v", len(priors), err)
	}
	if !reflect.DeepEqual(priors[0].EmbeddingBlob, blob) || priors[0].EmbeddingModel != "ollama:nomic-embed-text" {
		t.Errorf("unexpected prior story embedding: blob=%v model=%q", priors[0].EmbeddingBlob, priors[0].EmbeddingModel)
	}

	// PruneOldArticles cascades deletion to article_embeddings.
	pruned, err := st.PruneOldArticles(ctx, oldTime.Add(time.Hour))
	if err != nil || pruned != 1 {
		t.Fatalf("PruneOldArticles = %d, %v; want 1, nil", pruned, err)
	}
	byIDAfter, err := st.GetArticleEmbeddings(ctx, []int64{artID}, "ollama:nomic-embed-text")
	if err != nil || len(byIDAfter) != 0 {
		t.Fatalf("expected article_embeddings cascade deleted, got %+v err=%v", byIDAfter, err)
	}
}

func TestMigrateLegacyPublishedStoriesAddsEmbeddingColumns(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy.db")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`
CREATE TABLE published_stories (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	edition_date TEXT NOT NULL,
	primary_topic TEXT NOT NULL,
	title TEXT NOT NULL,
	brief_summary TEXT NOT NULL,
	cluster_signature TEXT NOT NULL DEFAULT '',
	score REAL NOT NULL DEFAULT 0,
	UNIQUE(edition_date, title, cluster_signature)
);
INSERT INTO published_stories (edition_date, primary_topic, title, brief_summary, cluster_signature, score)
VALUES ('2026-01-01', 'Tech', 'Legacy Story', 'Legacy summary.', '', 3.0);
`); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	rawDB.Close()

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open legacy DB failed: %v", err)
	}
	defer st.Close()

	priors, err := st.ListPriorStories(context.Background(), "", "2026-01-02")
	if err != nil || len(priors) != 1 || priors[0].Title != "Legacy Story" {
		t.Fatalf("unexpected priors after migration: %+v err=%v", priors, err)
	}
}

func TestMigrateLegacyStoriesAddsTokenCostColumnsAndAIUsageTable(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy_stories_cost.db")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`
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
	cluster_key TEXT NOT NULL DEFAULT '',
	summary_input_hash TEXT NOT NULL DEFAULT '',
	primary_topic TEXT NOT NULL,
	title TEXT NOT NULL,
	brief_summary TEXT NOT NULL,
	detailed_summary TEXT NOT NULL,
	score REAL NOT NULL DEFAULT 0,
	provider TEXT NOT NULL DEFAULT 'extractive',
	is_update INTEGER NOT NULL DEFAULT 0,
	previous_edition_date TEXT NOT NULL DEFAULT '',
	cluster_signature TEXT NOT NULL DEFAULT '',
	read_at TEXT,
	saved INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
INSERT INTO editions (edition_date, generated_at, story_count, article_count, intro_note)
VALUES ('2026-12-01', '2026-12-01T08:00:00Z', 1, 0, 'Legacy');
INSERT INTO stories (edition_date, cluster_key, summary_input_hash, primary_topic, title, brief_summary, detailed_summary, score, provider, created_at)
VALUES ('2026-12-01', 'ck-legacy-1', 'h-1', 'Tech', 'Pre-Cost Story', 'Brief', 'Detail', 2.0, 'openai:gpt-4o-mini', '2026-12-01T08:00:00Z');
`); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	rawDB.Close()

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open legacy DB failed: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	ed, err := st.GetEdition(ctx, "2026-12-01")
	if err != nil || ed == nil || len(ed.Stories) != 1 {
		t.Fatalf("GetEdition after migration failed: (%+v, %v)", ed, err)
	}
	got := ed.Stories[0]
	if got.PromptTokens != 0 || got.CompletionTokens != 0 || got.CostUSD != 0 || got.CostKnown {
		t.Errorf("expected legacy story cost columns defaulted to 0/false, got %+v", got)
	}

	storyID := got.ID
	if _, err := st.RecordAIUsage(ctx, AIUsage{
		Operation:        AIUsageOpSummarize,
		Provider:         "openai",
		Model:            "gpt-4o-mini",
		StoryID:          &storyID,
		PromptTokens:     500,
		CompletionTokens: 150,
		CostUSD:          0.000165,
		CostKnown:        true,
	}); err != nil {
		t.Fatalf("RecordAIUsage after migration failed: %v", err)
	}
	rows, err := st.ListAIUsage(ctx, AIUsageListOptions{StoryID: &storyID})
	if err != nil || len(rows) != 1 || rows[0].PromptTokens != 500 || !rows[0].CostKnown {
		t.Fatalf("ListAIUsage after migration failed: (%+v, %v)", rows, err)
	}
}

func TestGetAIUsageSummaryTimezoneBoundariesAndDeletionPreservation(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	// Empty ledger returns zero summary with CostKnown() == true.
	empty, err := st.GetAIUsageSummary(ctx, time.Time{}, time.Time{})
	if err != nil || empty.CallCount != 0 || empty.CostUSD != 0 || !empty.CostKnown() || len(empty.Breakdown) != 0 {
		t.Fatalf("expected empty AIUsageSummary, got (%+v, %v)", empty, err)
	}

	// Inverted range returns zero summary cleanly.
	tStart := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	tEnd := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	inv, err := st.GetAIUsageSummary(ctx, tStart, tEnd)
	if err != nil || inv.CallCount != 0 {
		t.Fatalf("expected empty summary for inverted range, got (%+v, %v)", inv, err)
	}

	// Set up a source, article, edition, and story so we can verify pruning/deletion preserves ledger spend.
	srcID, err := st.AddSource(ctx, Source{Name: "Ledger Feed", URL: "https://ledger.example/rss.xml", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	artID, err := st.UpsertArticle(ctx, Article{
		SourceID:       srcID,
		CanonicalURL:   "https://ledger.example/post-1",
		OriginalURL:    "https://ledger.example/post-1",
		Title:          "Boundary Test Article",
		PublishedAt:    time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
		PaywallStatus:  "free",
		ContentHash:    "hash-boundary-1",
		RelevanceScore: 3.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveEdition(ctx, Edition{
		Date: "2026-12-01", GeneratedAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), StoryCount: 1, ArticleCount: 1,
		Stories: []Story{{
			ClusterKey:      "ck-boundary",
			PrimaryTopic:    "Tech",
			Title:           "Boundary Story",
			BriefSummary:    "Brief",
			DetailedSummary: "Detail",
			Provider:        "gemini:gemini-2.5-flash",
			Articles:        []Article{{ID: artID}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	ed, err := st.GetEdition(ctx, "2026-12-01")
	if err != nil || ed == nil || len(ed.Stories) != 1 {
		t.Fatalf("GetEdition: (%+v, %v)", ed, err)
	}
	storyID := ed.Stories[0].ID

	// America/New_York December 2026 is [2026-12-01T05:00:00Z, 2027-01-01T05:00:00Z).
	decStartUTC := time.Date(2026, 12, 1, 0, 0, 0, 0, ny).UTC()
	decEndUTC := time.Date(2027, 1, 1, 0, 0, 0, 0, ny).UTC()

	records := []AIUsage{
		// 2026-12-01T04:59:59Z = Nov 30 23:59:59 EST -> OUTSIDE Dec in NY (excluded).
		{CreatedAt: decStartUTC.Add(-time.Second), Operation: AIUsageOpSummarize, Provider: "openai", Model: "gpt-4o-mini", PromptTokens: 1000, CompletionTokens: 100, CostUSD: 0.50, CostKnown: true},
		// 2026-12-01T05:00:00Z = Dec 1 00:00:00 EST -> INSIDE Dec in NY (included, linked to storyID).
		{CreatedAt: decStartUTC, Operation: AIUsageOpSummarize, Provider: "gemini", Model: "gemini-2.5-flash", StoryID: &storyID, PromptTokens: 1200, CompletionTokens: 300, CostUSD: 0.08, CostKnown: true},
		// 2027-01-01T04:59:59Z = Dec 31 23:59:59 EST -> INSIDE Dec in NY (included).
		{CreatedAt: decEndUTC.Add(-time.Second), Operation: "embed", Provider: "openai", Model: "text-embedding-3-small", PromptTokens: 2000, CompletionTokens: 0, CostUSD: 0.06, CostKnown: true},
		// Unpriced row with bogus non-zero CostUSD -> CostUSD must be ignored because cost_known=0.
		{CreatedAt: decStartUTC.Add(24 * time.Hour), Operation: "grade", Provider: "openai", Model: "custom-model", PromptTokens: 400, CompletionTokens: 50, CostUSD: 99.0, CostKnown: false},
		// 2027-01-01T05:00:00Z = Jan 1 00:00:00 EST -> OUTSIDE Dec in NY (exclusive upper bound).
		{CreatedAt: decEndUTC, Operation: AIUsageOpSummarize, Provider: "gemini", Model: "gemini-2.5-flash", PromptTokens: 1000, CompletionTokens: 100, CostUSD: 0.75, CostKnown: true},
	}
	for i, r := range records {
		if _, err := st.RecordAIUsage(ctx, r); err != nil {
			t.Fatalf("RecordAIUsage[%d]: %v", i, err)
		}
	}

	got, err := st.GetAIUsageSummary(ctx, decStartUTC, decEndUTC)
	if err != nil {
		t.Fatalf("GetAIUsageSummary(NY Dec): %v", err)
	}
	if got.CallCount != 3 || got.PromptTokens != 3600 || got.CompletionTokens != 350 || got.UnknownCostCalls != 1 || got.CostKnown() {
		t.Fatalf("unexpected NY Dec totals: %+v", got)
	}
	if got.CostUSD < 0.1399 || got.CostUSD > 0.1401 {
		t.Errorf("expected NY Dec CostUSD ~= 0.14 (ignoring unpriced bogus cost), got %.6f", got.CostUSD)
	}
	if len(got.Breakdown) != 3 {
		t.Fatalf("expected 3 breakdown rows, got %+v", got.Breakdown)
	}

	// Prune old articles and delete the edition/stories directly; historical monthly spend must remain intact.
	if _, err := st.PruneOldArticles(ctx, time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("PruneOldArticles: %v", err)
	}
	if _, err := st.db.ExecContext(ctx, `DELETE FROM editions WHERE edition_date = '2026-12-01'`); err != nil {
		t.Fatalf("delete edition: %v", err)
	}

	afterPrune, err := st.GetAIUsageSummary(ctx, decStartUTC, decEndUTC)
	if err != nil {
		t.Fatalf("GetAIUsageSummary after prune/delete: %v", err)
	}
	if afterPrune.CallCount != got.CallCount || afterPrune.PromptTokens != got.PromptTokens ||
		afterPrune.CompletionTokens != got.CompletionTokens || afterPrune.UnknownCostCalls != got.UnknownCostCalls ||
		math.Abs(afterPrune.CostUSD-got.CostUSD) > 1e-9 || len(afterPrune.Breakdown) != len(got.Breakdown) {
		t.Errorf("deleting editions/articles altered historical AI usage summary: before=%+v after=%+v", got, afterPrune)
	}

	// Sub-second [start, end) bounds must filter whole-second RFC3339 timestamps accurately:
	// decStartUTC has a row at exact .000s; [decStartUTC+500ms, decStartUTC+900ms) excludes it,
	// while [decStartUTC, decStartUTC+500ms) includes it.
	subExcluded, err := st.GetAIUsageSummary(ctx, decStartUTC.Add(500*time.Millisecond), decStartUTC.Add(900*time.Millisecond))
	if err != nil || subExcluded.CallCount != 0 {
		t.Errorf("expected 0 calls in sub-second window after whole-second row, got (%+v, %v)", subExcluded, err)
	}
	subIncluded, err := st.GetAIUsageSummary(ctx, decStartUTC, decStartUTC.Add(500*time.Millisecond))
	if err != nil || subIncluded.CallCount != 1 {
		t.Errorf("expected 1 call in [decStartUTC, decStartUTC+500ms), got (%+v, %v)", subIncluded, err)
	}
}

func TestMigrateLegacyInterestsAddsMaxStoriesColumn(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy_interests.db")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`
CREATE TABLE interests (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	parent_id INTEGER REFERENCES interests(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	slug TEXT NOT NULL,
	path TEXT NOT NULL UNIQUE,
	keywords_json TEXT NOT NULL DEFAULT '[]',
	exclude_json TEXT NOT NULL DEFAULT '[]',
	weight REAL NOT NULL DEFAULT 1.0,
	enabled INTEGER NOT NULL DEFAULT 1
);
INSERT INTO interests (name, slug, path, keywords_json, exclude_json, weight, enabled)
VALUES ('Finance', 'finance', 'Finance', '["markets"]', '[]', 1.2, 1);
`); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	rawDB.Close()

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open legacy DB failed: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	flat, err := st.ListInterestsFlat(ctx, false)
	if err != nil || len(flat) != 1 {
		t.Fatalf("ListInterestsFlat after migration: (%+v, %v)", flat, err)
	}
	if flat[0].Name != "Finance" || flat[0].MaxStories != 0 {
		t.Errorf("expected legacy Finance interest with MaxStories=0, got %+v", flat[0])
	}

	if err := st.UpdateInterest(ctx, flat[0].ID, "Finance", []string{"markets", "rates"}, nil, 1.2, 3); err != nil {
		t.Fatalf("UpdateInterest after migration: %v", err)
	}
	cfg := config.Default()
	cfg.Interests = []config.InterestConfig{
		{
			Name:       "Sports",
			Keywords:   []string{"rugby"},
			MaxStories: 4,
			Children: []config.InterestConfig{
				{Name: "NZ All Blacks", Keywords: []string{"all blacks"}, MaxStories: 8},
			},
		},
	}
	if err := st.SyncFromConfig(ctx, cfg); err != nil {
		t.Fatalf("SyncFromConfig after migration: %v", err)
	}

	flat, err = st.ListInterestsFlat(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	byPath := make(map[string]Interest, len(flat))
	for _, it := range flat {
		byPath[it.Path] = it
	}
	if byPath["Finance"].MaxStories != 3 {
		t.Errorf("expected Finance MaxStories=3, got %+v", byPath["Finance"])
	}
	if byPath["Sports"].MaxStories != 4 {
		t.Errorf("expected Sports MaxStories=4, got %+v", byPath["Sports"])
	}
	if byPath["Sports > NZ All Blacks"].MaxStories != 8 {
		t.Errorf("expected Sports > NZ All Blacks MaxStories=8, got %+v", byPath["Sports > NZ All Blacks"])
	}

	// Re-syncing with MaxStories=0 clears override cleanly.
	cfg.Interests[0].MaxStories = -1 // clamped to 0
	cfg.Interests[0].Children[0].MaxStories = 0
	if err := st.SyncFromConfig(ctx, cfg); err != nil {
		t.Fatalf("re-SyncFromConfig: %v", err)
	}
	flat, err = st.ListInterestsFlat(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range flat {
		if (it.Path == "Sports" || it.Path == "Sports > NZ All Blacks") && it.MaxStories != 0 {
			t.Errorf("expected %q MaxStories reset to 0 after re-sync, got %d", it.Path, it.MaxStories)
		}
	}
}
