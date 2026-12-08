package store

import (
	"bytes"
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMigratePreMultiUserFullFixtureZeroDataLoss(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "pre_multiuser_full.db")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw fixture db: %v", err)
	}

	// Build a complete Phase 3A (pre-multi-user) SQLite database populated across every table,
	// including interests.max_stories, stories token/cost columns, ai_usage, embeddings, FTS, and meta.
	preMultiUserFixture := `
CREATE TABLE sources (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL,
	url TEXT NOT NULL UNIQUE,
	kind TEXT NOT NULL DEFAULT 'auto',
	license TEXT NOT NULL DEFAULT '',
	allow_full_copy INTEGER NOT NULL DEFAULT 0,
	enabled INTEGER NOT NULL DEFAULT 1,
	last_fetched_at TEXT,
	last_error TEXT NOT NULL DEFAULT '',
	last_error_at TEXT,
	consecutive_failures INTEGER NOT NULL DEFAULT 0,
	etag TEXT NOT NULL DEFAULT '',
	last_modified TEXT NOT NULL DEFAULT '',
	next_retry_at TEXT,
	created_at TEXT NOT NULL
);
CREATE TABLE interests (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	parent_id INTEGER REFERENCES interests(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	slug TEXT NOT NULL,
	path TEXT NOT NULL UNIQUE,
	keywords_json TEXT NOT NULL DEFAULT '[]',
	exclude_json TEXT NOT NULL DEFAULT '[]',
	weight REAL NOT NULL DEFAULT 1.0,
	max_stories INTEGER NOT NULL DEFAULT 0,
	enabled INTEGER NOT NULL DEFAULT 1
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
	cluster_key TEXT NOT NULL DEFAULT '',
	summary_input_hash TEXT NOT NULL DEFAULT '',
	primary_topic TEXT NOT NULL,
	title TEXT NOT NULL,
	brief_summary TEXT NOT NULL,
	detailed_summary TEXT NOT NULL,
	score REAL NOT NULL DEFAULT 0,
	provider TEXT NOT NULL DEFAULT 'extractive',
	prompt_tokens INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0,
	cost_usd REAL NOT NULL DEFAULT 0,
	cost_known INTEGER NOT NULL DEFAULT 0,
	is_update INTEGER NOT NULL DEFAULT 0,
	previous_edition_date TEXT NOT NULL DEFAULT '',
	cluster_signature TEXT NOT NULL DEFAULT '',
	read_at TEXT,
	saved INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
CREATE UNIQUE INDEX idx_stories_edition_cluster ON stories(edition_date, cluster_key);
CREATE TABLE story_articles (
	story_id INTEGER NOT NULL REFERENCES stories(id) ON DELETE CASCADE,
	article_id INTEGER NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	PRIMARY KEY (story_id, article_id)
);
CREATE TABLE published_articles (
	edition_date TEXT NOT NULL,
	article_id INTEGER NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	content_hash TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (edition_date, article_id, content_hash)
);
CREATE TABLE published_stories (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	edition_date TEXT NOT NULL,
	primary_topic TEXT NOT NULL,
	title TEXT NOT NULL,
	brief_summary TEXT NOT NULL,
	cluster_signature TEXT NOT NULL DEFAULT '',
	score REAL NOT NULL DEFAULT 0,
	embedding BLOB,
	embedding_model TEXT NOT NULL DEFAULT '',
	UNIQUE(edition_date, title, cluster_signature)
);
CREATE TABLE article_embeddings (
	article_id INTEGER PRIMARY KEY REFERENCES articles(id) ON DELETE CASCADE,
	model TEXT NOT NULL,
	content_hash TEXT NOT NULL DEFAULT '',
	dimensions INTEGER NOT NULL DEFAULT 0,
	vector BLOB NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE TABLE interest_embeddings (
	interest_id INTEGER PRIMARY KEY REFERENCES interests(id) ON DELETE CASCADE,
	model TEXT NOT NULL,
	text_hash TEXT NOT NULL,
	dimensions INTEGER NOT NULL DEFAULT 0,
	vector BLOB NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE TABLE meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE blocked_domains (
	domain TEXT PRIMARY KEY,
	created_at TEXT NOT NULL
);
CREATE TABLE ai_usage (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	created_at TEXT NOT NULL,
	operation TEXT NOT NULL,
	provider TEXT NOT NULL,
	model TEXT NOT NULL DEFAULT '',
	story_id INTEGER REFERENCES stories(id) ON DELETE SET NULL,
	prompt_tokens INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0,
	cost_usd REAL NOT NULL DEFAULT 0,
	cost_known INTEGER NOT NULL DEFAULT 0
);
CREATE VIRTUAL TABLE stories_fts USING fts5(
	title,
	brief_summary,
	detailed_summary,
	source_names,
	primary_topic,
	tokenize = 'unicode61 remove_diacritics 2'
);
CREATE TRIGGER trg_stories_fts_delete
AFTER DELETE ON stories
BEGIN
	DELETE FROM stories_fts WHERE rowid = old.id;
END;

INSERT INTO sources (id, name, url, kind, license, allow_full_copy, enabled, last_fetched_at, etag, last_modified, created_at)
VALUES (10, 'Legacy Science Wire', 'https://legacy-sci.example/rss.xml', 'rss', 'CC-BY-4.0', 1, 1, '2026-11-30T07:00:00Z', '"etag-legacy"', 'Mon, 30 Nov 2026 07:00:00 GMT', '2026-11-01T00:00:00Z');

INSERT INTO interests (id, parent_id, name, slug, path, keywords_json, exclude_json, weight, max_stories, enabled)
VALUES
	(20, NULL, 'Science', 'science', 'Science', '["physics","space"]', '[]', 1.5, 5, 1),
	(21, 20, 'Fusion', 'fusion', 'Science > Fusion', '["tokamak","plasma"]', '["jazz"]', 2.0, 3, 1);

INSERT INTO blocked_domains (domain, created_at)
VALUES ('paywall-legacy.example', '2026-11-15T00:00:00Z');

INSERT INTO articles (id, source_id, canonical_url, original_url, title, author, published_at, excerpt, full_text, license, allow_copy, paywall_status, content_hash, matched_topics_json, relevance_score, created_at)
VALUES (30, 10, 'https://legacy-sci.example/fusion-breakthrough', 'https://legacy-sci.example/fusion-breakthrough', 'Tokamak Plasma Containment Milestone', 'Dr. Ada', '2026-11-30T06:00:00Z', 'Fusion milestone excerpt.', 'Full CC-BY-4.0 fusion article text preserved.', 'CC-BY-4.0', 1, 'free', 'hash-fusion-30', '["Science > Fusion"]', 4.2, '2026-11-30T06:05:00Z');

INSERT INTO editions (edition_date, generated_at, story_count, article_count, intro_note)
VALUES ('2026-11-30', '2026-11-30T08:00:00Z', 1, 1, 'Legacy single-user briefing.');

INSERT INTO stories (id, edition_date, cluster_key, summary_input_hash, primary_topic, title, brief_summary, detailed_summary, score, provider, prompt_tokens, completion_tokens, cost_usd, cost_known, is_update, previous_edition_date, cluster_signature, read_at, saved, created_at)
VALUES (40, '2026-11-30', 'ck-fusion-40', 'in-hash-40', 'Science > Fusion', 'Tokamak Plasma Containment Reaches Record Duration', 'Plasma held steady for 12 minutes.', 'Engineers maintained stable tokamak plasma confinement for 12 minutes.', 4.2, 'openai:gpt-4o-mini', 1500, 350, 0.000435, 1, 0, '', 'sig-fusion-40', '2026-11-30T09:15:00Z', 1, '2026-11-30T08:00:00Z');

INSERT INTO story_articles (story_id, article_id) VALUES (40, 30);
INSERT INTO published_articles (edition_date, article_id, content_hash) VALUES ('2026-11-30', 30, 'hash-fusion-30');
INSERT INTO published_stories (id, edition_date, primary_topic, title, brief_summary, cluster_signature, score, embedding, embedding_model)
VALUES (50, '2026-11-30', 'Science > Fusion', 'Tokamak Plasma Containment Reaches Record Duration', 'Plasma held steady for 12 minutes.', 'sig-fusion-40', 4.2, X'0000803F00000040', 'ollama:nomic-embed-text');

INSERT INTO article_embeddings (article_id, model, content_hash, dimensions, vector, updated_at)
VALUES (30, 'ollama:nomic-embed-text', 'hash-fusion-30', 2, X'0000803F00000000', '2026-11-30T07:30:00Z');
INSERT INTO interest_embeddings (interest_id, model, text_hash, dimensions, vector, updated_at)
VALUES (21, 'ollama:nomic-embed-text', 'th-fusion', 2, X'000000000000803F', '2026-11-30T07:30:00Z');

INSERT INTO ai_usage (id, created_at, operation, provider, model, story_id, prompt_tokens, completion_tokens, cost_usd, cost_known)
VALUES
	(60, '2026-11-30T08:00:00Z', 'summarize', 'openai', 'gpt-4o-mini', 40, 1500, 350, 0.000435, 1),
	(61, '2026-11-30T07:59:00Z', 'rank', 'openai', 'gpt-4o-mini', NULL, 900, 120, 0.000207, 1);

INSERT INTO stories_fts (rowid, title, brief_summary, detailed_summary, source_names, primary_topic)
VALUES (40, 'Tokamak Plasma Containment Reaches Record Duration', 'Plasma held steady for 12 minutes.', 'Engineers maintained stable tokamak plasma confinement for 12 minutes.', 'Legacy Science Wire', 'Science > Fusion');

INSERT INTO meta (key, value) VALUES
	('config_seeded', '1'),
	('pub_history_backfilled', '1'),
	('stories_fts_backfilled', '1'),
	('scheduler_state', '{"mode":"daily","spec":"06:30","timezone":"UTC","next_run_at":"2026-12-01T06:30:00Z","updated_at":"2026-11-30T08:00:00Z"}'),
	('last_run_stats', '{"completed_at":"2026-11-30T08:00:00Z","edition_date":"2026-11-30","stories_built":1,"articles_ingested":1,"sources_ok":1,"sources_failed":0,"paywalled_skipped":0,"fetch_error_skipped":0,"summaries_reused":0,"duration_ms":420}');
`
	if _, err := rawDB.Exec(preMultiUserFixture); err != nil {
		rawDB.Close()
		t.Fatalf("seed pre-multi-user fixture: %v", err)
	}
	rawDB.Close()

	// First Open upgrades automatically; second Open proves idempotency via schema_migrations.
	for attempt := 1; attempt <= 2; attempt++ {
		st, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open attempt %d failed: %v", attempt, err)
		}

		// Verify schema_migrations recorded version 1.
		var migName string
		if err := st.db.QueryRowContext(ctx, `SELECT name FROM schema_migrations WHERE version = 1`).Scan(&migName); err != nil || migName != migrationMultiUserName {
			st.Close()
			t.Fatalf("attempt %d: expected schema_migrations version 1 (%q), got (%q, %v)", attempt, migrationMultiUserName, migName, err)
		}

		// Verify sentinel user 1 exists.
		u1, err := st.GetUser(ctx, DefaultUserID)
		if err != nil || u1 == nil || u1.ExternalSubject != DefaultUserSubject || u1.Role != UserRoleAdmin || !u1.Enabled {
			st.Close()
			t.Fatalf("attempt %d: unexpected sentinel user: (%+v, %v)", attempt, u1, err)
		}

		// Verify PRAGMA foreign_key_check is completely clean.
		fkRows, err := st.db.QueryContext(ctx, `PRAGMA foreign_key_check`)
		if err != nil {
			st.Close()
			t.Fatalf("attempt %d: PRAGMA foreign_key_check: %v", attempt, err)
		}
		if fkRows.Next() {
			fkRows.Close()
			st.Close()
			t.Fatalf("attempt %d: PRAGMA foreign_key_check reported violations", attempt)
		}
		fkRows.Close()

		// Verify sources preserved with ID 10 and ETag.
		src, err := st.GetSource(ctx, 10)
		if err != nil || src == nil || src.Name != "Legacy Science Wire" || src.ETag != `"etag-legacy"` || !src.AllowFullCopy {
			st.Close()
			t.Fatalf("attempt %d: migrated source mismatch: (%+v, %v)", attempt, src, err)
		}

		// Verify interests preserved with parent_id and max_stories.
		flatInts, err := st.ListInterestsFlat(ctx, false)
		if err != nil || len(flatInts) != 2 {
			st.Close()
			t.Fatalf("attempt %d: migrated interests count mismatch: (%+v, %v)", attempt, flatInts, err)
		}
		if flatInts[0].ID != 20 || flatInts[0].MaxStories != 5 || flatInts[1].ID != 21 || flatInts[1].ParentID == nil || *flatInts[1].ParentID != 20 || flatInts[1].MaxStories != 3 {
			st.Close()
			t.Fatalf("attempt %d: migrated interests fields/max_stories lost: %+v", attempt, flatInts)
		}

		// Verify blocked_domains preserved.
		if blocked, err := st.HasBlockedDomain(ctx, "paywall-legacy.example"); err != nil || !blocked {
			st.Close()
			t.Fatalf("attempt %d: migrated blocked domain missing: (%v, %v)", attempt, blocked, err)
		}

		// Verify article and open-licensed full_text preserved.
		arts, err := st.ListRecentFreeArticles(ctx, time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC), 0)
		if err != nil || len(arts) != 1 || arts[0].ID != 30 || !arts[0].AllowCopy || arts[0].FullText != "Full CC-BY-4.0 fusion article text preserved." {
			st.Close()
			t.Fatalf("attempt %d: migrated article mismatch: (%+v, %v)", attempt, arts, err)
		}

		// Verify embeddings preserved.
		artEmbs, err := st.GetArticleEmbeddings(ctx, []int64{30}, "ollama:nomic-embed-text")
		if err != nil || len(artEmbs) != 1 || !bytes.Equal(artEmbs[30].Vector, []byte{0, 0, 0x80, 0x3f, 0, 0, 0, 0}) {
			st.Close()
			t.Fatalf("attempt %d: migrated article_embeddings mismatch: (%+v, %v)", attempt, artEmbs, err)
		}
		intEmbs, err := st.ListInterestEmbeddings(ctx, "ollama:nomic-embed-text")
		if err != nil || len(intEmbs) != 1 || !bytes.Equal(intEmbs[21].Vector, []byte{0, 0, 0, 0, 0, 0, 0x80, 0x3f}) {
			st.Close()
			t.Fatalf("attempt %d: migrated interest_embeddings mismatch: (%+v, %v)", attempt, intEmbs, err)
		}

		// Verify edition, story ID 40, token/cost columns, read_at, saved, and linked article preserved.
		ed, err := st.GetEdition(ctx, "2026-11-30")
		if err != nil || ed == nil || len(ed.Stories) != 1 {
			st.Close()
			t.Fatalf("attempt %d: migrated edition mismatch: (%+v, %v)", attempt, ed, err)
		}
		story := ed.Stories[0]
		if story.ID != 40 || story.PromptTokens != 1500 || story.CompletionTokens != 350 || !story.CostKnown || story.CostUSD < 0.00043 || story.ReadAt == nil || !story.Saved || len(story.Articles) != 1 || story.Articles[0].ID != 30 {
			st.Close()
			t.Fatalf("attempt %d: migrated story metadata lost: %+v", attempt, story)
		}

		// Verify published_articles and published_stories (including embedding blob) preserved.
		priorIDs, priorHashes, err := st.ListPriorPublishedArticleRefs(ctx, "2026-11-01", time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC), "2026-12-01")
		if err != nil {
			st.Close()
			t.Fatalf("attempt %d: ListPriorPublishedArticleRefs: %v", attempt, err)
		}
		if _, ok := priorIDs[30]; !ok {
			st.Close()
			t.Fatalf("attempt %d: migrated published_articles missing article 30", attempt)
		}
		if _, ok := priorHashes["hash-fusion-30"]; !ok {
			st.Close()
			t.Fatalf("attempt %d: migrated published_articles missing content_hash", attempt)
		}
		priorStories, err := st.ListPriorStories(ctx, "2026-11-01", "2026-12-01")
		if err != nil || len(priorStories) != 1 || priorStories[0].ID != 50 || priorStories[0].EmbeddingModel != "ollama:nomic-embed-text" || len(priorStories[0].EmbeddingBlob) != 8 {
			st.Close()
			t.Fatalf("attempt %d: migrated published_stories mismatch: (%+v, %v)", attempt, priorStories, err)
		}

		// Verify ai_usage rows (linked & unlinked) preserved.
		usageRows, err := st.ListAIUsage(ctx, AIUsageListOptions{})
		if err != nil || len(usageRows) != 2 {
			st.Close()
			t.Fatalf("attempt %d: migrated ai_usage mismatch: (%+v, %v)", attempt, usageRows, err)
		}
		usageSum, err := st.GetAIUsageSummary(ctx, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		if err != nil || usageSum.CallCount != 2 || usageSum.PromptTokens != 2400 || usageSum.CompletionTokens != 470 {
			st.Close()
			t.Fatalf("attempt %d: migrated ai_usage summary mismatch: (%+v, %v)", attempt, usageSum, err)
		}

		// Verify FTS search still finds migrated story 40.
		ftsHits, err := st.SearchStories(ctx, SearchOptions{Query: "Tokamak"})
		if err != nil || len(ftsHits) != 1 || ftsHits[0].Story.ID != 40 {
			st.Close()
			t.Fatalf("attempt %d: migrated FTS search mismatch: (%+v, %v)", attempt, ftsHits, err)
		}

		// Verify meta keys migrated to user:1:* and readable via GetRuntimeStatus.
		rt, err := st.GetRuntimeStatus(ctx)
		if err != nil || rt.Scheduler == nil || rt.Scheduler.Spec != "06:30" || rt.LastRun == nil || rt.LastRun.StoriesBuilt != 1 {
			st.Close()
			t.Fatalf("attempt %d: migrated runtime meta mismatch: (%+v, %v)", attempt, rt, err)
		}

		st.Close()
	}

	// Verify a newly created User 2 can coexist with overlapping URLs/paths/domains/dates with zero leakage.
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("re-open migrated db: %v", err)
	}
	defer st.Close()

	user2ID, err := st.CreateUser(ctx, User{ExternalSubject: "alice", DisplayName: "Alice", Role: UserRoleMember, Enabled: true})
	if err != nil {
		t.Fatalf("CreateUser(alice): %v", err)
	}
	u2 := st.ForUser(user2ID)

	if hits, err := u2.SearchStories(ctx, SearchOptions{Query: "Tokamak"}); err != nil || len(hits) != 0 {
		t.Fatalf("User 2 FTS search leaked migrated User 1 story: (%+v, %v)", hits, err)
	}
	if _, err := u2.AddSource(ctx, Source{Name: "Alice Science Wire", URL: "https://legacy-sci.example/rss.xml", Enabled: true}); err != nil {
		t.Fatalf("User 2 should be allowed same source URL as migrated User 1: %v", err)
	}
	if _, err := u2.AddInterest(ctx, nil, "Science", []string{"biology"}, nil, 1.0, 2); err != nil {
		t.Fatalf("User 2 should be allowed same interest path as migrated User 1: %v", err)
	}
	if _, _, _, err := u2.BlockDomainAndMarkArticlesPaywalled(ctx, "paywall-legacy.example"); err != nil {
		t.Fatalf("User 2 should be allowed same blocked domain as migrated User 1: %v", err)
	}
	if err := u2.SaveEdition(ctx, Edition{Date: "2026-11-30", GeneratedAt: time.Now().UTC(), IntroNote: "Alice Nov 30"}); err != nil {
		t.Fatalf("User 2 should be allowed same edition_date as migrated User 1: %v", err)
	}
}

func TestMigrateRejectsCorruptForeignKeysAndRollsBack(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "corrupt_fk.db")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Seed a legacy DB with a dangling FK in story_articles referencing missing article_id = 9999.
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
INSERT INTO editions (edition_date, generated_at) VALUES ('2026-11-30', '2026-11-30T08:00:00Z');
INSERT INTO stories (id, edition_date, primary_topic, title, brief_summary, detailed_summary, created_at)
VALUES (1, '2026-11-30', 'Tech', 'Orphaned Ref', 'Brief', 'Detail', '2026-11-30T08:00:00Z');
INSERT INTO story_articles (story_id, article_id) VALUES (1, 9999);
`); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	rawDB.Close()

	st, err := Open(dbPath)
	if err == nil {
		st.Close()
		t.Fatalf("expected Open to fail PRAGMA foreign_key_check on corrupt legacy DB")
	}
	if !strings.Contains(err.Error(), "foreign key integrity check failed") {
		t.Fatalf("expected foreign key integrity error, got: %v", err)
	}

	// Verify rollback left schema_migrations unrecorded (atomic rollback).
	verifyDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer verifyDB.Close()
	var tableCount int
	if err := verifyDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'`).Scan(&tableCount); err != nil {
		t.Fatal(err)
	}
	if tableCount != 0 {
		t.Fatalf("expected failed migration transaction to roll back schema_migrations, got count=%d", tableCount)
	}
}
