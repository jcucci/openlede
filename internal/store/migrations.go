package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	migrationMultiUserVersion = 1
	migrationMultiUserName    = "multi_user_isolation"

	migrationAuthVersion = 2
	migrationAuthName    = "auth_credentials_and_sessions"
)

func (s *Store) migrate(ctx context.Context) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection for migration: %w", err)
	}
	defer conn.Close()

	// Fast path: once the latest migration version is recorded, skip write locking entirely so
	// read-only / concurrent container startups incur zero SQLite write contention.
	if applied, err := isMigrationApplied(ctx, conn, migrationAuthVersion); err == nil && applied {
		return nil
	}

	// SQLite requires PRAGMA foreign_keys = OFF to be set OUTSIDE a transaction for
	// table-rebuild migrations. Always restore it via defer before returning conn to the pool.
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		return fmt.Errorf("disable foreign_keys for migration: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(), `PRAGMA foreign_keys = ON`)
	}()

	// Use BEGIN IMMEDIATE so concurrent containers (e.g. aggregator + web) serialize
	// schema inspection, table rebuilds, and backfills cleanly under busy_timeout.
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("begin migration transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	// Double-check after acquiring the IMMEDIATE write lock.
	if applied, err := isMigrationApplied(ctx, conn, migrationAuthVersion); err == nil && applied {
		if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
			return fmt.Errorf("commit no-op migration tx: %w", err)
		}
		committed = true
		return nil
	}

	nowStr := s.now().UTC().Format(time.RFC3339)

	v1Applied, _ := isMigrationApplied(ctx, conn, migrationMultiUserVersion)
	if !v1Applied {
		hasLegacy, err := hasExistingDataTablesTx(ctx, conn)
		if err != nil {
			return err
		}
		if !hasLegacy {
			if err := applyFreshMultiUserSchemaTx(ctx, conn, nowStr); err != nil {
				return err
			}
		} else {
			if err := upgradeLegacyToMultiUserTx(ctx, conn, nowStr); err != nil {
				return err
			}
		}
		if _, err := conn.ExecContext(ctx,
			`INSERT OR REPLACE INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
			migrationMultiUserVersion, migrationMultiUserName, nowStr,
		); err != nil {
			return fmt.Errorf("record schema migration %d: %w", migrationMultiUserVersion, err)
		}
	}

	v2Applied, _ := isMigrationApplied(ctx, conn, migrationAuthVersion)
	if !v2Applied {
		if err := applyAuthCredentialsAndSessionsTx(ctx, conn); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx,
			`INSERT OR REPLACE INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
			migrationAuthVersion, migrationAuthName, nowStr,
		); err != nil {
			return fmt.Errorf("record schema migration %d: %w", migrationAuthVersion, err)
		}
	}

	if err := verifyForeignKeysTx(ctx, conn); err != nil {
		return err
	}

	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("commit migration transaction: %w", err)
	}
	committed = true
	return nil
}

func applyAuthCredentialsAndSessionsTx(ctx context.Context, conn *sql.Conn) error {
	hasPasswordHash, err := tableHasColumnTx(ctx, conn, "users", "password_hash")
	if err != nil {
		return err
	}
	if !hasPasswordHash {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE users ADD COLUMN password_hash TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add users.password_hash: %w", err)
		}
	}

	const sessionsDDL = `
CREATE TABLE IF NOT EXISTS sessions (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	token_hash TEXT NOT NULL UNIQUE,
	created_at TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	last_seen_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id);
CREATE INDEX IF NOT EXISTS idx_sessions_expires ON sessions(expires_at);
`
	if _, err := conn.ExecContext(ctx, sessionsDDL); err != nil {
		return fmt.Errorf("create sessions table: %w", err)
	}
	return nil
}

func tableHasColumnTx(ctx context.Context, conn *sql.Conn, table, column string) (bool, error) {
	rows, err := conn.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return false, fmt.Errorf("inspect %s table: %w", table, err)
	}
	defer rows.Close()

	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return false, fmt.Errorf("scan %s table_info: %w", table, err)
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func isMigrationApplied(ctx context.Context, conn *sql.Conn, version int) (bool, error) {
	var v int
	err := conn.QueryRowContext(ctx, `SELECT version FROM schema_migrations WHERE version = ?`, version).Scan(&v)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return v == version, nil
}

func hasExistingDataTablesTx(ctx context.Context, conn *sql.Conn) (bool, error) {
	var count int
	err := conn.QueryRowContext(ctx, `
SELECT COUNT(*)
FROM sqlite_master
WHERE type = 'table'
  AND name IN (
      'sources', 'interests', 'articles', 'editions', 'stories',
      'published_articles', 'published_stories', 'blocked_domains', 'ai_usage', 'meta'
  )`).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("inspect sqlite_master: %w", err)
	}
	return count > 0, nil
}

func verifyForeignKeysTx(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("run PRAGMA foreign_key_check: %w", err)
	}
	defer rows.Close()

	var violations []string
	for rows.Next() {
		var tbl, parent string
		var rowid sql.NullInt64
		var fkid int
		if err := rows.Scan(&tbl, &rowid, &parent, &fkid); err != nil {
			return fmt.Errorf("scan foreign_key_check: %w", err)
		}
		violations = append(violations, fmt.Sprintf("%s(rowid=%d -> %s fk#%d)", tbl, rowid.Int64, parent, fkid))
		if len(violations) >= 10 {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate foreign_key_check: %w", err)
	}
	if len(violations) > 0 {
		return fmt.Errorf("foreign key integrity check failed before commit: %s", strings.Join(violations, "; "))
	}
	return nil
}

const schemaMigrationsAndUsersDDL = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL DEFAULT '',
	applied_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS users (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	external_subject TEXT NOT NULL UNIQUE,
	email TEXT NOT NULL DEFAULT '',
	display_name TEXT NOT NULL DEFAULT '',
	role TEXT NOT NULL DEFAULT 'member',
	timezone TEXT NOT NULL DEFAULT '',
	enabled INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL,
	last_seen_at TEXT
);
`

func seedDefaultUserTx(ctx context.Context, conn *sql.Conn, nowStr string) error {
	if _, err := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO users (id, external_subject, email, display_name, role, timezone, enabled, created_at)
VALUES (?, ?, '', 'Local Reader', ?, '', 1, ?)`,
		DefaultUserID, DefaultUserSubject, UserRoleAdmin, nowStr,
	); err != nil {
		return fmt.Errorf("seed default local user: %w", err)
	}
	return nil
}

func applyFreshMultiUserSchemaTx(ctx context.Context, conn *sql.Conn, nowStr string) error {
	if _, err := conn.ExecContext(ctx, schemaMigrationsAndUsersDDL); err != nil {
		return fmt.Errorf("create schema_migrations and users: %w", err)
	}
	if err := seedDefaultUserTx(ctx, conn, nowStr); err != nil {
		return err
	}

	const freshSchema = `
CREATE TABLE IF NOT EXISTS sources (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	url TEXT NOT NULL,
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
	created_at TEXT NOT NULL,
	UNIQUE(user_id, url),
	UNIQUE(id, user_id)
);
CREATE INDEX IF NOT EXISTS idx_sources_user ON sources(user_id, enabled, name);

CREATE TABLE IF NOT EXISTS interests (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
	parent_id INTEGER,
	name TEXT NOT NULL,
	slug TEXT NOT NULL,
	path TEXT NOT NULL,
	keywords_json TEXT NOT NULL DEFAULT '[]',
	exclude_json TEXT NOT NULL DEFAULT '[]',
	weight REAL NOT NULL DEFAULT 1.0,
	max_stories INTEGER NOT NULL DEFAULT 0,
	enabled INTEGER NOT NULL DEFAULT 1,
	UNIQUE(user_id, path),
	UNIQUE(id, user_id),
	FOREIGN KEY (parent_id, user_id) REFERENCES interests(id, user_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_interests_user_path ON interests(user_id, path);

CREATE TABLE IF NOT EXISTS articles (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
	source_id INTEGER NOT NULL,
	canonical_url TEXT NOT NULL,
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
	created_at TEXT NOT NULL,
	UNIQUE(user_id, canonical_url),
	FOREIGN KEY (source_id, user_id) REFERENCES sources(id, user_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_articles_published ON articles(user_id, published_at DESC);
CREATE INDEX IF NOT EXISTS idx_articles_paywall ON articles(user_id, paywall_status);
CREATE INDEX IF NOT EXISTS idx_articles_source ON articles(source_id);

CREATE TABLE IF NOT EXISTS editions (
	user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
	edition_date TEXT NOT NULL,
	generated_at TEXT NOT NULL,
	story_count INTEGER NOT NULL DEFAULT 0,
	article_count INTEGER NOT NULL DEFAULT 0,
	intro_note TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (user_id, edition_date)
);

CREATE TABLE IF NOT EXISTS stories (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
	edition_date TEXT NOT NULL,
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
	created_at TEXT NOT NULL,
	FOREIGN KEY (user_id, edition_date) REFERENCES editions(user_id, edition_date) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_stories_edition ON stories(user_id, edition_date, score DESC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_stories_edition_cluster ON stories(user_id, edition_date, cluster_key);
CREATE INDEX IF NOT EXISTS idx_stories_saved ON stories(user_id, saved, edition_date DESC, score DESC);
CREATE INDEX IF NOT EXISTS idx_stories_topic ON stories(user_id, primary_topic, edition_date DESC, score DESC);

CREATE TABLE IF NOT EXISTS story_articles (
	story_id INTEGER NOT NULL REFERENCES stories(id) ON DELETE CASCADE,
	article_id INTEGER NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	PRIMARY KEY (story_id, article_id)
);
CREATE INDEX IF NOT EXISTS idx_story_articles_article ON story_articles(article_id);

CREATE TABLE IF NOT EXISTS published_articles (
	user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
	edition_date TEXT NOT NULL,
	article_id INTEGER NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	content_hash TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (user_id, edition_date, article_id, content_hash)
);
CREATE INDEX IF NOT EXISTS idx_published_articles_date ON published_articles(user_id, edition_date, article_id, content_hash);
CREATE INDEX IF NOT EXISTS idx_published_articles_article ON published_articles(user_id, article_id, edition_date, content_hash);

CREATE TABLE IF NOT EXISTS published_stories (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
	edition_date TEXT NOT NULL,
	primary_topic TEXT NOT NULL,
	title TEXT NOT NULL,
	brief_summary TEXT NOT NULL,
	cluster_signature TEXT NOT NULL DEFAULT '',
	score REAL NOT NULL DEFAULT 0,
	embedding BLOB,
	embedding_model TEXT NOT NULL DEFAULT '',
	UNIQUE(user_id, edition_date, title, cluster_signature)
);
CREATE INDEX IF NOT EXISTS idx_published_stories_edition ON published_stories(user_id, edition_date DESC, score DESC);

CREATE TABLE IF NOT EXISTS article_embeddings (
	article_id INTEGER PRIMARY KEY REFERENCES articles(id) ON DELETE CASCADE,
	model TEXT NOT NULL,
	content_hash TEXT NOT NULL DEFAULT '',
	dimensions INTEGER NOT NULL DEFAULT 0,
	vector BLOB NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_article_embeddings_model ON article_embeddings(model);

CREATE TABLE IF NOT EXISTS interest_embeddings (
	interest_id INTEGER PRIMARY KEY REFERENCES interests(id) ON DELETE CASCADE,
	model TEXT NOT NULL,
	text_hash TEXT NOT NULL,
	dimensions INTEGER NOT NULL DEFAULT 0,
	vector BLOB NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_interest_embeddings_model ON interest_embeddings(model);

CREATE TABLE IF NOT EXISTS meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS blocked_domains (
	user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
	domain TEXT NOT NULL,
	created_at TEXT NOT NULL,
	PRIMARY KEY (user_id, domain)
);

CREATE TABLE IF NOT EXISTS ai_usage (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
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
CREATE INDEX IF NOT EXISTS idx_ai_usage_created ON ai_usage(user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_ai_usage_story ON ai_usage(story_id);
CREATE INDEX IF NOT EXISTS idx_ai_usage_op_created ON ai_usage(user_id, operation, created_at DESC);

CREATE VIRTUAL TABLE IF NOT EXISTS stories_fts USING fts5(
	title,
	brief_summary,
	detailed_summary,
	source_names,
	primary_topic,
	tokenize = 'unicode61 remove_diacritics 2'
);

CREATE TRIGGER IF NOT EXISTS trg_stories_fts_delete
AFTER DELETE ON stories
BEGIN
	DELETE FROM stories_fts WHERE rowid = old.id;
END;

INSERT OR REPLACE INTO meta (key, value) VALUES ('pub_history_backfilled', '1');
INSERT OR REPLACE INTO meta (key, value) VALUES ('stories_fts_backfilled', '1');
`
	if _, err := conn.ExecContext(ctx, freshSchema); err != nil {
		return fmt.Errorf("apply fresh multi-user schema: %w", err)
	}
	return nil
}

// upgradeLegacyToMultiUserTx upgrades any pre-multi-user SQLite database (from Phase 1/2/3A)
// into the Phase 3B multi-user schema inside an active BEGIN IMMEDIATE transaction with zero data loss.
func upgradeLegacyToMultiUserTx(ctx context.Context, conn *sql.Conn, nowStr string) error {
	// Step 1: Ensure every Phase 3A baseline table, column, and backfill is present first
	// so historical DBs (missing newer columns like max_stories, cost_usd, etag, embedding)
	// upgrade cleanly through one deterministic path.
	if err := ensurePhase3ABaselineTx(ctx, conn); err != nil {
		return err
	}

	// Step 2: Create schema_migrations & users tables and seed deterministic sentinel user 1.
	if _, err := conn.ExecContext(ctx, schemaMigrationsAndUsersDDL); err != nil {
		return fmt.Errorf("create schema_migrations and users: %w", err)
	}
	if err := seedDefaultUserTx(ctx, conn, nowStr); err != nil {
		return err
	}

	// Step 3: Rebuild user-scoped tables with user_id = 1 and composite PK/UNIQUE/FK constraints.
	// Because foreign_keys = OFF during the transaction, DROP TABLE preserves rows in unchanged
	// dependent tables (story_articles, article_embeddings, interest_embeddings, stories_fts)
	// and preserves all primary key IDs verbatim.
	rebuilds := []struct {
		name string
		sql  string
	}{
		{
			name: "sources",
			sql: `
CREATE TABLE sources_new (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	url TEXT NOT NULL,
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
	created_at TEXT NOT NULL,
	UNIQUE(user_id, url),
	UNIQUE(id, user_id)
);
INSERT INTO sources_new (
	id, user_id, name, url, kind, license, allow_full_copy, enabled,
	last_fetched_at, last_error, last_error_at, consecutive_failures,
	etag, last_modified, next_retry_at, created_at
)
SELECT
	id, 1, name, url, kind, license, allow_full_copy, enabled,
	last_fetched_at, last_error, last_error_at, consecutive_failures,
	etag, last_modified, next_retry_at, created_at
FROM sources;
DROP TABLE sources;
ALTER TABLE sources_new RENAME TO sources;
CREATE INDEX IF NOT EXISTS idx_sources_user ON sources(user_id, enabled, name);
`,
		},
		{
			name: "interests",
			sql: `
CREATE TABLE interests_new (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
	parent_id INTEGER,
	name TEXT NOT NULL,
	slug TEXT NOT NULL,
	path TEXT NOT NULL,
	keywords_json TEXT NOT NULL DEFAULT '[]',
	exclude_json TEXT NOT NULL DEFAULT '[]',
	weight REAL NOT NULL DEFAULT 1.0,
	max_stories INTEGER NOT NULL DEFAULT 0,
	enabled INTEGER NOT NULL DEFAULT 1,
	UNIQUE(user_id, path),
	UNIQUE(id, user_id),
	FOREIGN KEY (parent_id, user_id) REFERENCES interests(id, user_id) ON DELETE CASCADE
);
INSERT INTO interests_new (
	id, user_id, parent_id, name, slug, path, keywords_json, exclude_json,
	weight, max_stories, enabled
)
SELECT
	id, 1, parent_id, name, slug, path, keywords_json, exclude_json,
	weight, max_stories, enabled
FROM interests;
DROP TABLE interests;
ALTER TABLE interests_new RENAME TO interests;
CREATE INDEX IF NOT EXISTS idx_interests_user_path ON interests(user_id, path);
`,
		},
		{
			name: "blocked_domains",
			sql: `
CREATE TABLE blocked_domains_new (
	user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
	domain TEXT NOT NULL,
	created_at TEXT NOT NULL,
	PRIMARY KEY (user_id, domain)
);
INSERT INTO blocked_domains_new (user_id, domain, created_at)
SELECT 1, domain, created_at
FROM blocked_domains;
DROP TABLE blocked_domains;
ALTER TABLE blocked_domains_new RENAME TO blocked_domains;
`,
		},
		{
			name: "articles",
			sql: `
CREATE TABLE articles_new (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
	source_id INTEGER NOT NULL,
	canonical_url TEXT NOT NULL,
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
	created_at TEXT NOT NULL,
	UNIQUE(user_id, canonical_url),
	FOREIGN KEY (source_id, user_id) REFERENCES sources(id, user_id) ON DELETE CASCADE
);
INSERT INTO articles_new (
	id, user_id, source_id, canonical_url, original_url, title, author,
	published_at, excerpt, full_text, license, allow_copy, paywall_status,
	content_hash, matched_topics_json, relevance_score, created_at
)
SELECT
	id, 1, source_id, canonical_url, original_url, title, author,
	published_at, excerpt, full_text, license, allow_copy, paywall_status,
	content_hash, matched_topics_json, relevance_score, created_at
FROM articles;
DROP TABLE articles;
ALTER TABLE articles_new RENAME TO articles;
CREATE INDEX IF NOT EXISTS idx_articles_published ON articles(user_id, published_at DESC);
CREATE INDEX IF NOT EXISTS idx_articles_paywall ON articles(user_id, paywall_status);
CREATE INDEX IF NOT EXISTS idx_articles_source ON articles(source_id);
`,
		},
		{
			name: "editions",
			sql: `
CREATE TABLE editions_new (
	user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
	edition_date TEXT NOT NULL,
	generated_at TEXT NOT NULL,
	story_count INTEGER NOT NULL DEFAULT 0,
	article_count INTEGER NOT NULL DEFAULT 0,
	intro_note TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (user_id, edition_date)
);
INSERT INTO editions_new (user_id, edition_date, generated_at, story_count, article_count, intro_note)
SELECT 1, edition_date, generated_at, story_count, article_count, intro_note
FROM editions;
DROP TABLE editions;
ALTER TABLE editions_new RENAME TO editions;
`,
		},
		{
			name: "stories",
			sql: `
CREATE TABLE stories_new (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
	edition_date TEXT NOT NULL,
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
	created_at TEXT NOT NULL,
	FOREIGN KEY (user_id, edition_date) REFERENCES editions(user_id, edition_date) ON DELETE CASCADE
);
INSERT INTO stories_new (
	id, user_id, edition_date, cluster_key, summary_input_hash, primary_topic,
	title, brief_summary, detailed_summary, score, provider,
	prompt_tokens, completion_tokens, cost_usd, cost_known,
	is_update, previous_edition_date, cluster_signature, read_at, saved, created_at
)
SELECT
	id, 1, edition_date, cluster_key, summary_input_hash, primary_topic,
	title, brief_summary, detailed_summary, score, provider,
	prompt_tokens, completion_tokens, cost_usd, cost_known,
	is_update, previous_edition_date, cluster_signature, read_at, saved, created_at
FROM stories;
DROP TABLE stories;
ALTER TABLE stories_new RENAME TO stories;
CREATE INDEX IF NOT EXISTS idx_stories_edition ON stories(user_id, edition_date, score DESC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_stories_edition_cluster ON stories(user_id, edition_date, cluster_key);
CREATE INDEX IF NOT EXISTS idx_stories_saved ON stories(user_id, saved, edition_date DESC, score DESC);
CREATE INDEX IF NOT EXISTS idx_stories_topic ON stories(user_id, primary_topic, edition_date DESC, score DESC);
CREATE TRIGGER IF NOT EXISTS trg_stories_fts_delete
AFTER DELETE ON stories
BEGIN
	DELETE FROM stories_fts WHERE rowid = old.id;
END;
`,
		},
		{
			name: "published_articles",
			sql: `
CREATE TABLE published_articles_new (
	user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
	edition_date TEXT NOT NULL,
	article_id INTEGER NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	content_hash TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (user_id, edition_date, article_id, content_hash)
);
INSERT INTO published_articles_new (user_id, edition_date, article_id, content_hash)
SELECT 1, edition_date, article_id, content_hash
FROM published_articles;
DROP TABLE published_articles;
ALTER TABLE published_articles_new RENAME TO published_articles;
CREATE INDEX IF NOT EXISTS idx_published_articles_date ON published_articles(user_id, edition_date, article_id, content_hash);
CREATE INDEX IF NOT EXISTS idx_published_articles_article ON published_articles(user_id, article_id, edition_date, content_hash);
`,
		},
		{
			name: "published_stories",
			sql: `
CREATE TABLE published_stories_new (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
	edition_date TEXT NOT NULL,
	primary_topic TEXT NOT NULL,
	title TEXT NOT NULL,
	brief_summary TEXT NOT NULL,
	cluster_signature TEXT NOT NULL DEFAULT '',
	score REAL NOT NULL DEFAULT 0,
	embedding BLOB,
	embedding_model TEXT NOT NULL DEFAULT '',
	UNIQUE(user_id, edition_date, title, cluster_signature)
);
INSERT INTO published_stories_new (
	id, user_id, edition_date, primary_topic, title, brief_summary,
	cluster_signature, score, embedding, embedding_model
)
SELECT
	id, 1, edition_date, primary_topic, title, brief_summary,
	cluster_signature, score, embedding, embedding_model
FROM published_stories;
DROP TABLE published_stories;
ALTER TABLE published_stories_new RENAME TO published_stories;
CREATE INDEX IF NOT EXISTS idx_published_stories_edition ON published_stories(user_id, edition_date DESC, score DESC);
`,
		},
		{
			name: "ai_usage",
			sql: `
CREATE TABLE ai_usage_new (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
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
INSERT INTO ai_usage_new (
	id, user_id, created_at, operation, provider, model, story_id,
	prompt_tokens, completion_tokens, cost_usd, cost_known
)
SELECT
	id, 1, created_at, operation, provider, model, story_id,
	prompt_tokens, completion_tokens, cost_usd, cost_known
FROM ai_usage;
DROP TABLE ai_usage;
ALTER TABLE ai_usage_new RENAME TO ai_usage;
CREATE INDEX IF NOT EXISTS idx_ai_usage_created ON ai_usage(user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_ai_usage_story ON ai_usage(story_id);
CREATE INDEX IF NOT EXISTS idx_ai_usage_op_created ON ai_usage(user_id, operation, created_at DESC);
`,
		},
	}

	for _, r := range rebuilds {
		if _, err := conn.ExecContext(ctx, r.sql); err != nil {
			return fmt.Errorf("migrate table %s to multi-user: %w", r.name, err)
		}
	}

	// Step 4: Scope legacy single-user meta keys under user:1:<key>.
	scopedMetaKeys := []string{
		metaKeyConfigSeeded,
		metaKeySchedulerState,
		metaKeyRefreshRequested,
		metaKeyLastRunStats,
		metaKeyOnboardingSkipped,
	}
	for _, key := range scopedMetaKeys {
		scopedKey := formatUserMetaKey(DefaultUserID, key)
		if _, err := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO meta (key, value)
SELECT ?, value FROM meta WHERE key = ?`, scopedKey, key); err != nil {
			return fmt.Errorf("migrate meta key %q: %w", key, err)
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, key); err != nil {
			return fmt.Errorf("cleanup legacy meta key %q: %w", key, err)
		}
	}

	return nil
}

func ensurePhase3ABaselineTx(ctx context.Context, conn *sql.Conn) error {
	const legacyBaselineSchema = `
CREATE TABLE IF NOT EXISTS sources (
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

CREATE TABLE IF NOT EXISTS interests (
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

CREATE TABLE IF NOT EXISTS articles (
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

CREATE TABLE IF NOT EXISTS editions (
	edition_date TEXT PRIMARY KEY,
	generated_at TEXT NOT NULL,
	story_count INTEGER NOT NULL DEFAULT 0,
	article_count INTEGER NOT NULL DEFAULT 0,
	intro_note TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS stories (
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

CREATE TABLE IF NOT EXISTS story_articles (
	story_id INTEGER NOT NULL REFERENCES stories(id) ON DELETE CASCADE,
	article_id INTEGER NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	PRIMARY KEY (story_id, article_id)
);
CREATE INDEX IF NOT EXISTS idx_story_articles_article ON story_articles(article_id);

CREATE TABLE IF NOT EXISTS published_articles (
	edition_date TEXT NOT NULL,
	article_id INTEGER NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	content_hash TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (edition_date, article_id, content_hash)
);

CREATE TABLE IF NOT EXISTS published_stories (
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

CREATE TABLE IF NOT EXISTS article_embeddings (
	article_id INTEGER PRIMARY KEY REFERENCES articles(id) ON DELETE CASCADE,
	model TEXT NOT NULL,
	content_hash TEXT NOT NULL DEFAULT '',
	dimensions INTEGER NOT NULL DEFAULT 0,
	vector BLOB NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_article_embeddings_model ON article_embeddings(model);

CREATE TABLE IF NOT EXISTS interest_embeddings (
	interest_id INTEGER PRIMARY KEY REFERENCES interests(id) ON DELETE CASCADE,
	model TEXT NOT NULL,
	text_hash TEXT NOT NULL,
	dimensions INTEGER NOT NULL DEFAULT 0,
	vector BLOB NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_interest_embeddings_model ON interest_embeddings(model);

CREATE TABLE IF NOT EXISTS meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS blocked_domains (
	domain TEXT PRIMARY KEY,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS ai_usage (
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
`
	if _, err := conn.ExecContext(ctx, legacyBaselineSchema); err != nil {
		return fmt.Errorf("apply legacy baseline schema: %w", err)
	}
	if err := ensureSourceColumnsTx(ctx, conn); err != nil {
		return err
	}
	if err := ensureInterestColumnsTx(ctx, conn); err != nil {
		return err
	}
	if err := ensurePublishedStoryColumnsTx(ctx, conn); err != nil {
		return err
	}
	if err := ensureLegacyStoryColumnsAndBackfillsTx(ctx, conn); err != nil {
		return err
	}
	return nil
}

func ensureLegacyStoryColumnsAndBackfillsTx(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(stories)`)
	if err != nil {
		return fmt.Errorf("inspect stories table: %w", err)
	}
	existing := make(map[string]struct{})
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("scan stories table_info: %w", err)
		}
		existing[name] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	migrations := []struct {
		column string
		ddl    string
	}{
		{"is_update", `ALTER TABLE stories ADD COLUMN is_update INTEGER NOT NULL DEFAULT 0`},
		{"previous_edition_date", `ALTER TABLE stories ADD COLUMN previous_edition_date TEXT NOT NULL DEFAULT ''`},
		{"cluster_signature", `ALTER TABLE stories ADD COLUMN cluster_signature TEXT NOT NULL DEFAULT ''`},
		{"cluster_key", `ALTER TABLE stories ADD COLUMN cluster_key TEXT NOT NULL DEFAULT ''`},
		{"summary_input_hash", `ALTER TABLE stories ADD COLUMN summary_input_hash TEXT NOT NULL DEFAULT ''`},
		{"read_at", `ALTER TABLE stories ADD COLUMN read_at TEXT`},
		{"saved", `ALTER TABLE stories ADD COLUMN saved INTEGER NOT NULL DEFAULT 0`},
		{"prompt_tokens", `ALTER TABLE stories ADD COLUMN prompt_tokens INTEGER NOT NULL DEFAULT 0`},
		{"completion_tokens", `ALTER TABLE stories ADD COLUMN completion_tokens INTEGER NOT NULL DEFAULT 0`},
		{"cost_usd", `ALTER TABLE stories ADD COLUMN cost_usd REAL NOT NULL DEFAULT 0`},
		{"cost_known", `ALTER TABLE stories ADD COLUMN cost_known INTEGER NOT NULL DEFAULT 0`},
	}
	for _, m := range migrations {
		if _, ok := existing[m.column]; ok {
			continue
		}
		if _, err := conn.ExecContext(ctx, m.ddl); err != nil {
			return fmt.Errorf("add stories.%s: %w", m.column, err)
		}
	}

	if err := backfillStoryClusterKeys(ctx, conn); err != nil {
		return err
	}
	if err := ensureStoriesFTSTx(ctx, conn); err != nil {
		return err
	}

	var backfilled string
	err = conn.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'pub_history_backfilled'`).Scan(&backfilled)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check pub_history_backfilled: %w", err)
	}
	if backfilled != "1" {
		if _, err := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO published_articles (edition_date, article_id, content_hash)
SELECT s.edition_date, sa.article_id, a.content_hash
FROM story_articles sa
JOIN stories s ON s.id = sa.story_id
JOIN articles a ON a.id = sa.article_id`); err != nil {
			return fmt.Errorf("backfill published_articles: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO published_stories (edition_date, primary_topic, title, brief_summary, cluster_signature, score)
SELECT edition_date, primary_topic, title, brief_summary, cluster_signature, score
FROM stories`); err != nil {
			return fmt.Errorf("backfill published_stories: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `INSERT OR REPLACE INTO meta (key, value) VALUES ('pub_history_backfilled', '1')`); err != nil {
			return fmt.Errorf("mark pub_history_backfilled: %w", err)
		}
	}
	return nil
}

// formatUserMetaKey builds a per-user meta table key (e.g. "user:1:refresh_requested").
func formatUserMetaKey(userID int64, key string) string {
	if userID <= 0 {
		userID = DefaultUserID
	}
	return fmt.Sprintf("user:%d:%s", userID, key)
}

func (s *Store) userMetaKey(key string) string {
	return formatUserMetaKey(s.effectiveUserID(), key)
}
