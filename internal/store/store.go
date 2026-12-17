package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	_ "modernc.org/sqlite"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/paywall"
)

// ErrInvalidDomain is returned when a paywall blocklist domain is empty or malformed.
var ErrInvalidDomain = paywall.ErrInvalidDomain

// BlockedDomain represents a custom paywalled domain persisted in SQLite.
type BlockedDomain struct {
	Domain    string
	CreatedAt time.Time
}

// Store wraps SQLite persistence for sources, interests, articles, stories, and daily editions.
type Store struct {
	db      *sql.DB
	userID  int64            // effective tenant ID; <= 0 defaults to DefaultUserID (1)
	derived bool             // true for handles created via ForUser; Close() is a no-op
	nowFunc func() time.Time // optional clock override for tests; defaults to time.Now
}

func (s *Store) now() time.Time {
	if s != nil && s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

const (
	SourceHealthPending = "pending"
	SourceHealthHealthy = "healthy"
	SourceHealthWarning = "warning"
	SourceHealthFailing = "failing"

	// SourceFailingThreshold is the number of consecutive fetch failures after which
	// a source transitions from "warning" to "failing".
	SourceFailingThreshold = 3

	// SourceBackoffBase and SourceBackoffMax bound exponential backoff for failing feeds.
	SourceBackoffBase = 30 * time.Minute
	SourceBackoffMax  = 24 * time.Hour
)

type Source struct {
	ID                  int64
	Name                string
	URL                 string
	Kind                string
	License             string
	AllowFullCopy       bool
	Enabled             bool
	LastFetchedAt       *time.Time
	LastError           string
	LastErrorAt         *time.Time
	ConsecutiveFailures int
	ETag                string
	LastModified        string
	NextRetryAt         *time.Time
	CreatedAt           time.Time
}

// HealthStatus classifies a source's current fetch health: "healthy", "warning", "failing", or "pending".
func (s Source) HealthStatus() string {
	switch {
	case s.ConsecutiveFailures >= SourceFailingThreshold:
		return SourceHealthFailing
	case s.ConsecutiveFailures > 0:
		return SourceHealthWarning
	case s.LastFetchedAt != nil:
		return SourceHealthHealthy
	default:
		return SourceHealthPending
	}
}

// InBackoff reports whether the source is currently waiting for its exponential backoff window to expire.
func (s Source) InBackoff(now time.Time) bool {
	return s.NextRetryAt != nil && now.Before(*s.NextRetryAt)
}

// SourceBackoffDuration computes the exponential backoff delay for consecutiveFailures,
// doubling from SourceBackoffBase up to SourceBackoffMax without integer overflow.
func SourceBackoffDuration(consecutiveFailures int) time.Duration {
	if consecutiveFailures <= 0 {
		return 0
	}
	d := SourceBackoffBase
	for i := 1; i < consecutiveFailures; i++ {
		if d >= SourceBackoffMax/2 {
			return SourceBackoffMax
		}
		d *= 2
	}
	if d > SourceBackoffMax {
		return SourceBackoffMax
	}
	return d
}

type Interest struct {
	ID         int64
	ParentID   *int64
	Name       string
	Slug       string
	Path       string
	Keywords   []string
	Exclude    []string
	Weight     float64
	MaxStories int
	Enabled    bool
	Children   []Interest
}

type Article struct {
	ID             int64
	SourceID       int64
	SourceName     string
	CanonicalURL   string
	OriginalURL    string
	Title          string
	Author         string
	PublishedAt    time.Time
	Excerpt        string
	FullText       string
	TransientText  string // optional in-memory extracted text used only for summarization; never persisted to SQLite
	License        string
	AllowCopy      bool
	PaywallStatus  string // "free", "paywalled", "unknown"
	ContentHash    string
	MatchedTopics  []string
	RelevanceScore float64
	Embedding      []float32 // optional in-memory dense vector hydrated when embeddings are enabled
	CreatedAt      time.Time
}

// ArticleEmbedding stores a compact little-endian float32 vector blob for an article and model.
type ArticleEmbedding struct {
	ArticleID   int64
	Model       string
	ContentHash string
	Dimensions  int
	Vector      []byte
	UpdatedAt   time.Time
}

// InterestEmbedding caches a compact little-endian float32 vector blob for an interest node and model.
type InterestEmbedding struct {
	InterestID int64
	Model      string
	TextHash   string
	Dimensions int
	Vector     []byte
	UpdatedAt  time.Time
}

type Story struct {
	ID                  int64
	EditionDate         string
	ClusterKey          string
	SummaryInputHash    string
	PrimaryTopic        string
	Title               string
	BriefSummary        string
	DetailedSummary     string
	Score               float64
	Provider            string
	PromptTokens        int
	CompletionTokens    int
	CostUSD             float64
	CostKnown           bool
	IsUpdate            bool
	PreviousEditionDate string
	ClusterSignature    string
	EmbeddingBlob       []byte
	EmbeddingModel      string
	ReadAt              *time.Time
	Saved               bool
	Articles            []Article
	CreatedAt           time.Time
}

// StoryState holds lightweight per-story state for edition filter counts without
// loading story summaries or attached articles.
type StoryState struct {
	ID           int64
	EditionDate  string
	PrimaryTopic string
	ReadAt       *time.Time
	Saved        bool
}

const (
	// AIUsageOpSummarize identifies LLM calls made to synthesize a news story summary.
	AIUsageOpSummarize = "summarize"
	// AIUsageOpRank identifies LLM calls made to grade and rank candidate stories per interest.
	AIUsageOpRank = "rank"
)

// AIUsage records a single actual LLM API call in the append-only ai_usage ledger.
type AIUsage struct {
	ID               int64
	CreatedAt        time.Time
	Operation        string
	Provider         string
	Model            string
	StoryID          *int64
	PromptTokens     int
	CompletionTokens int
	CostUSD          float64
	CostKnown        bool
}

// AIUsageListOptions filters queries against the append-only ai_usage ledger.
type AIUsageListOptions struct {
	Since     time.Time // inclusive lower bound on created_at when non-zero
	Until     time.Time // exclusive upper bound on created_at when non-zero
	Operation string
	Provider  string
	StoryID   *int64
	Limit     int
}

// AIUsageBreakdown aggregates AI usage metrics for a single (operation, provider, model) group.
type AIUsageBreakdown struct {
	Operation        string
	Provider         string
	Model            string
	CallCount        int
	PromptTokens     int
	CompletionTokens int
	CostUSD          float64
	UnknownCostCalls int
}

// ProviderModel returns "provider:model" when Model is non-empty, or Provider otherwise.
func (b AIUsageBreakdown) ProviderModel() string {
	if b.Model != "" {
		return b.Provider + ":" + b.Model
	}
	return b.Provider
}

// CostKnown reports whether every call in this group had a known cost (including $0 local calls).
func (b AIUsageBreakdown) CostKnown() bool {
	return b.UnknownCostCalls == 0
}

// AIUsageSummary holds aggregated AI usage totals and per-(operation, provider, model)
// breakdowns over a half-open [start, end) time range.
type AIUsageSummary struct {
	CallCount        int
	PromptTokens     int
	CompletionTokens int
	CostUSD          float64
	UnknownCostCalls int
	Breakdown        []AIUsageBreakdown
}

// CostKnown reports whether every call in the summary had a known cost (including $0 local calls).
func (s AIUsageSummary) CostKnown() bool {
	return s.UnknownCostCalls == 0
}

// Sentinel markers used in SQLite FTS5 snippet() output so HTML templates can render
// <mark> highlights with full contextual auto-escaping.
const (
	FTSSnippetStart = "\x1e"
	FTSSnippetEnd   = "\x1f"
)

// SearchOptions configures full-text and saved/topic archive queries across editions.
type SearchOptions struct {
	Query     string
	Topic     string
	SavedOnly bool
	Limit     int
}

// SearchResult pairs a matched story with its FTS5 relevance rank and match snippet.
type SearchResult struct {
	Story   Story
	Snippet string
	Rank    float64
}

// PriorStoryRef holds metadata and cluster signature for a story published in a prior edition.
type PriorStoryRef struct {
	ID               int64
	EditionDate      string
	PrimaryTopic     string
	Title            string
	BriefSummary     string
	ClusterSignature string
	EmbeddingBlob    []byte
	EmbeddingModel   string
	Embedding        []float32 // optional decoded vector hydrated when matching the active embedding model
}

type Edition struct {
	Date         string
	GeneratedAt  time.Time
	StoryCount   int
	ArticleCount int
	IntroNote    string
	Stories      []Story
}

// SchedulerState captures the active background scheduler configuration and next run timestamp
// so both single-process and split-container deployments can expose it in the Web UI.
type SchedulerState struct {
	Mode      string    `json:"mode"`
	Spec      string    `json:"spec"`
	Timezone  string    `json:"timezone"`
	NextRunAt time.Time `json:"next_run_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

const (
	RefreshStatePending = "pending"
	RefreshStateRunning = "running"

	// RefreshStaleTimeout is how long a pending or running refresh coordination record
	// remains active before a new refresh request may supersede it (e.g. after a crash).
	RefreshStaleTimeout = 15 * time.Minute
)

// RefreshRequest coordinates on-demand ingestion triggers between the web container
// (`openlede serve`) and the aggregator container (`openlede daemon`) via shared SQLite.
type RefreshRequest struct {
	State       string    `json:"state"`
	RequestedAt time.Time `json:"requested_at,omitempty"`
	StartedAt   time.Time `json:"started_at,omitempty"`
}

// IsFresh reports whether the refresh request is still active (not stale) relative to now.
func (r *RefreshRequest) IsFresh(now time.Time) bool {
	if r == nil {
		return false
	}
	switch r.State {
	case RefreshStateRunning:
		ref := r.StartedAt
		if ref.IsZero() {
			ref = r.RequestedAt
		}
		return !ref.IsZero() && now.Sub(ref) <= RefreshStaleTimeout
	case RefreshStatePending:
		return !r.RequestedAt.IsZero() && now.Sub(r.RequestedAt) <= RefreshStaleTimeout
	default:
		return false
	}
}

// AIFallbackDiagnostic captures sanitized fallback error telemetry for a single AI
// operation ("summarize", "rank", or "embed") during the most recent ingestion pass.
type AIFallbackDiagnostic struct {
	Operation string `json:"operation"`
	Provider  string `json:"provider"`
	Count     int    `json:"count"`
	LastError string `json:"last_error"`
}

// AIRunStatus captures active configured AI features/providers and any sanitized LLM
// fallback errors observed during the most recent ingestion pass.
type AIRunStatus struct {
	Summarizer            string                 `json:"summarizer"`
	SummarizerDetailLevel string                 `json:"summarizer_detail_level,omitempty"`
	FallbackToLocal       bool                   `json:"fallback_to_local,omitempty"`
	Ranker                string                 `json:"ranker,omitempty"`
	Embedder              string                 `json:"embedder,omitempty"`
	FallbackCount         int                    `json:"fallback_count,omitempty"`
	LastFallbackError     string                 `json:"last_fallback_error,omitempty"`
	Fallbacks             []AIFallbackDiagnostic `json:"fallbacks,omitempty"`
}

// HasLLMConfigured reports whether any LLM-backed summarizer, AI ranker, or embedding provider is enabled.
func (a AIRunStatus) HasLLMConfigured() bool {
	sum := strings.ToLower(strings.TrimSpace(a.Summarizer))
	if sum != "" && sum != "extractive" {
		return true
	}
	return strings.TrimSpace(a.Ranker) != "" || strings.TrimSpace(a.Embedder) != ""
}

// ConfigOnly returns a copy containing only static provider configuration (no per-run fallback errors).
func (a AIRunStatus) ConfigOnly() AIRunStatus {
	return AIRunStatus{
		Summarizer:            strings.TrimSpace(a.Summarizer),
		SummarizerDetailLevel: strings.TrimSpace(a.SummarizerDetailLevel),
		FallbackToLocal:       a.FallbackToLocal,
		Ranker:                strings.TrimSpace(a.Ranker),
		Embedder:              strings.TrimSpace(a.Embedder),
	}
}

// LastRunStats captures the outcome of the most recent ingestion & edition build pass
// so both single-process and split-container deployments can display run status in the Web UI.
type LastRunStats struct {
	CompletedAt             time.Time    `json:"completed_at"`
	EditionDate             string       `json:"edition_date"`
	StoriesBuilt            int          `json:"stories_built"`
	ArticlesIngest          int          `json:"articles_ingested"`
	RecentArticlesEvaluated int          `json:"recent_articles_evaluated,omitempty"`
	EligibleArticles        int          `json:"eligible_articles,omitempty"`
	PriorArticlesSkipped    int          `json:"prior_articles_skipped,omitempty"`
	PriorStoriesSkipped     int          `json:"prior_stories_skipped,omitempty"`
	ClustersBeforeSelection int          `json:"clusters_before_selection,omitempty"`
	DroppedByCaps           int          `json:"dropped_by_caps,omitempty"`
	SourcesOK               int          `json:"sources_ok"`
	SourcesNotModified      int          `json:"sources_not_modified,omitempty"`
	SourcesBackedOff        int          `json:"sources_backed_off,omitempty"`
	SourcesFailed           int          `json:"sources_failed"`
	PaywalledSkip           int          `json:"paywalled_skipped"`
	FetchErrorSkip          int          `json:"fetch_error_skipped"`
	SummariesReused         int          `json:"summaries_reused"`
	DurationMs              int64        `json:"duration_ms"`
	Error                   string       `json:"error,omitempty"`
	AI                      *AIRunStatus `json:"ai,omitempty"`
}

// RuntimeStatus bundles scheduler, refresh coordination, aggregator AI config, and last-run metadata
// fetched in a single SQLite query for Web UI pages and /healthz.
type RuntimeStatus struct {
	Scheduler *SchedulerState
	Refresh   *RefreshRequest
	LastRun   *LastRunStats
	AIConfig  *AIRunStatus
}

// Open opens (or creates) the SQLite database at path, applies pragmas in deterministic order, and runs migrations.
func Open(path string) (*Store, error) {
	if path != ":memory:" {
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create db directory %q: %w", dir, err)
			}
		}
	}

	// Pass raw path (no unescaped file:%s URI pitfalls) and no cache=shared for :memory:.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}
	db.SetMaxOpenConns(1)

	ctx := context.Background()
	// Set busy_timeout FIRST so concurrent containers wait cleanly before WAL/migrations.
	if _, err := db.ExecContext(ctx, `PRAGMA busy_timeout = 5000`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("set busy_timeout: %w", err)
	}
	if _, err := db.ExecContext(ctx, `PRAGMA foreign_keys = ON`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("enable foreign_keys: %w", err)
	}
	if path != ":memory:" {
		if err := enableWALMode(ctx, db); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("enable WAL mode: %w", err)
		}
	}

	s := &Store{db: db, userID: DefaultUserID}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// enableWALMode switches a file-backed SQLite database to WAL mode, retrying briefly on
// SQLITE_BUSY because SQLite does not always invoke the busy handler during concurrent
// journal-mode transitions (e.g. when aggregator + web containers boot simultaneously).
func enableWALMode(ctx context.Context, db *sql.DB) error {
	deadline := time.Now().Add(5 * time.Second)
	backoff := 10 * time.Millisecond
	for {
		var mode string
		err := db.QueryRowContext(ctx, `PRAGMA journal_mode = WAL`).Scan(&mode)
		if err == nil {
			return nil
		}
		if !isSQLiteBusyErr(err) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < 50*time.Millisecond {
			backoff *= 2
		}
	}
}

func isSQLiteBusyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") || strings.Contains(msg, "database is locked")
}

func (s *Store) Close() error {
	if s == nil || s.db == nil || s.derived {
		return nil
	}
	return s.db.Close()
}

func ensureSourceColumnsTx(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(sources)`)
	if err != nil {
		return fmt.Errorf("inspect sources table: %w", err)
	}
	existing := make(map[string]struct{})
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("scan sources table_info: %w", err)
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
		{"last_error", `ALTER TABLE sources ADD COLUMN last_error TEXT NOT NULL DEFAULT ''`},
		{"last_error_at", `ALTER TABLE sources ADD COLUMN last_error_at TEXT`},
		{"consecutive_failures", `ALTER TABLE sources ADD COLUMN consecutive_failures INTEGER NOT NULL DEFAULT 0`},
		{"etag", `ALTER TABLE sources ADD COLUMN etag TEXT NOT NULL DEFAULT ''`},
		{"last_modified", `ALTER TABLE sources ADD COLUMN last_modified TEXT NOT NULL DEFAULT ''`},
		{"next_retry_at", `ALTER TABLE sources ADD COLUMN next_retry_at TEXT`},
	}
	for _, m := range migrations {
		if _, ok := existing[m.column]; ok {
			continue
		}
		if _, err := conn.ExecContext(ctx, m.ddl); err != nil {
			return fmt.Errorf("add sources.%s: %w", m.column, err)
		}
	}
	return nil
}

func ensureInterestColumnsTx(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(interests)`)
	if err != nil {
		return fmt.Errorf("inspect interests table: %w", err)
	}
	existing := make(map[string]struct{})
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("scan interests table_info: %w", err)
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
		{"max_stories", `ALTER TABLE interests ADD COLUMN max_stories INTEGER NOT NULL DEFAULT 0`},
	}
	for _, m := range migrations {
		if _, ok := existing[m.column]; ok {
			continue
		}
		if _, err := conn.ExecContext(ctx, m.ddl); err != nil {
			return fmt.Errorf("add interests.%s: %w", m.column, err)
		}
	}
	return nil
}

func ensurePublishedStoryColumnsTx(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(published_stories)`)
	if err != nil {
		return fmt.Errorf("inspect published_stories table: %w", err)
	}
	existing := make(map[string]struct{})
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("scan published_stories table_info: %w", err)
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
		{"embedding", `ALTER TABLE published_stories ADD COLUMN embedding BLOB`},
		{"embedding_model", `ALTER TABLE published_stories ADD COLUMN embedding_model TEXT NOT NULL DEFAULT ''`},
	}
	for _, m := range migrations {
		if _, ok := existing[m.column]; ok {
			continue
		}
		if _, err := conn.ExecContext(ctx, m.ddl); err != nil {
			return fmt.Errorf("add published_stories.%s: %w", m.column, err)
		}
	}
	return nil
}

func ensureStoriesFTSTx(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, `
CREATE VIRTUAL TABLE IF NOT EXISTS stories_fts USING fts5(
	title,
	brief_summary,
	detailed_summary,
	source_names,
	primary_topic,
	tokenize = 'unicode61 remove_diacritics 2'
)`); err != nil {
		return fmt.Errorf("create stories_fts: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
CREATE TRIGGER IF NOT EXISTS trg_stories_fts_delete
AFTER DELETE ON stories
BEGIN
	DELETE FROM stories_fts WHERE rowid = old.id;
END`); err != nil {
		return fmt.Errorf("create trg_stories_fts_delete: %w", err)
	}

	var backfilled string
	err := conn.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'stories_fts_backfilled'`).Scan(&backfilled)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check stories_fts_backfilled: %w", err)
	}
	if backfilled != "1" {
		if _, err := conn.ExecContext(ctx, `DELETE FROM stories_fts`); err != nil {
			return fmt.Errorf("clear stories_fts for backfill: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO stories_fts (rowid, title, brief_summary, detailed_summary, source_names, primary_topic)
SELECT s.id,
       s.title,
       s.brief_summary,
       s.detailed_summary,
       COALESCE((
           SELECT GROUP_CONCAT(name, ' ')
           FROM (
               SELECT DISTINCT src.name
               FROM story_articles sa
               JOIN articles a ON a.id = sa.article_id
               JOIN sources src ON src.id = a.source_id
               WHERE sa.story_id = s.id
               ORDER BY src.name ASC
           )
       ), ''),
       s.primary_topic
FROM stories s`); err != nil {
			return fmt.Errorf("backfill stories_fts: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `INSERT OR REPLACE INTO meta (key, value) VALUES ('stories_fts_backfilled', '1')`); err != nil {
			return fmt.Errorf("mark stories_fts_backfilled: %w", err)
		}
	}
	return nil
}

func upsertStoryFTSTx(ctx context.Context, tx *sql.Tx, storyID int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM stories_fts WHERE rowid = ?`, storyID); err != nil {
		return fmt.Errorf("delete stories_fts row %d: %w", storyID, err)
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO stories_fts (rowid, title, brief_summary, detailed_summary, source_names, primary_topic)
SELECT s.id,
       s.title,
       s.brief_summary,
       s.detailed_summary,
       COALESCE((
           SELECT GROUP_CONCAT(name, ' ')
           FROM (
               SELECT DISTINCT src.name
               FROM story_articles sa
               JOIN articles a ON a.id = sa.article_id AND a.user_id = s.user_id
               JOIN sources src ON src.id = a.source_id AND src.user_id = s.user_id
               WHERE sa.story_id = s.id
               ORDER BY src.name ASC
           )
       ), ''),
       s.primary_topic
FROM stories s
WHERE s.id = ?`, storyID); err != nil {
		return fmt.Errorf("upsert stories_fts row %d: %w", storyID, err)
	}
	return nil
}

func backfillStoryClusterKeys(ctx context.Context, conn *sql.Conn) error {
	type pendingStory struct {
		id          int64
		editionDate string
	}

	pendingRows, err := conn.QueryContext(ctx, `SELECT id, edition_date FROM stories WHERE cluster_key = '' ORDER BY id ASC`)
	if err != nil {
		return fmt.Errorf("query stories missing cluster_key: %w", err)
	}
	var pending []pendingStory
	for pendingRows.Next() {
		var p pendingStory
		if err := pendingRows.Scan(&p.id, &p.editionDate); err != nil {
			pendingRows.Close()
			return fmt.Errorf("scan story missing cluster_key: %w", err)
		}
		pending = append(pending, p)
	}
	if err := pendingRows.Err(); err != nil {
		pendingRows.Close()
		return err
	}
	pendingRows.Close()

	if len(pending) == 0 {
		return nil
	}

	used := make(map[string]struct{})
	existingRows, err := conn.QueryContext(ctx, `SELECT edition_date, cluster_key FROM stories WHERE cluster_key != ''`)
	if err != nil {
		return fmt.Errorf("query existing cluster_keys: %w", err)
	}
	for existingRows.Next() {
		var edDate, key string
		if err := existingRows.Scan(&edDate, &key); err != nil {
			existingRows.Close()
			return fmt.Errorf("scan existing cluster_key: %w", err)
		}
		used[edDate+"\x00"+key] = struct{}{}
	}
	if err := existingRows.Err(); err != nil {
		existingRows.Close()
		return err
	}
	existingRows.Close()

	for _, p := range pending {
		urlRows, err := conn.QueryContext(ctx, `
SELECT a.canonical_url
FROM story_articles sa
JOIN articles a ON a.id = sa.article_id
WHERE sa.story_id = ?`, p.id)
		if err != nil {
			return fmt.Errorf("query story %d articles for backfill: %w", p.id, err)
		}
		var urls []string
		for urlRows.Next() {
			var u string
			if err := urlRows.Scan(&u); err != nil {
				urlRows.Close()
				return fmt.Errorf("scan story %d article url: %w", p.id, err)
			}
			urls = append(urls, u)
		}
		if err := urlRows.Err(); err != nil {
			urlRows.Close()
			return err
		}
		urlRows.Close()

		key := ClusterKeyFromURLs(urls)
		if key == "" {
			key = fmt.Sprintf("legacy:%d", p.id)
		}
		if _, exists := used[p.editionDate+"\x00"+key]; exists {
			key = fmt.Sprintf("legacy:%d", p.id)
		}
		used[p.editionDate+"\x00"+key] = struct{}{}

		if _, err := conn.ExecContext(ctx, `UPDATE stories SET cluster_key = ? WHERE id = ?`, key, p.id); err != nil {
			return fmt.Errorf("backfill cluster_key for story %d: %w", p.id, err)
		}
	}
	return nil
}

// ClusterKeyFromURLs derives a deterministic SHA-256 hex key from a deduplicated, sorted set of URLs.
func ClusterKeyFromURLs(urls []string) string {
	if len(urls) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(urls))
	unique := make([]string, 0, len(urls))
	for _, raw := range urls {
		u := strings.TrimSpace(raw)
		if u == "" {
			continue
		}
		if _, ok := seen[u]; ok {
			continue
		}
		seen[u] = struct{}{}
		unique = append(unique, u)
	}
	if len(unique) == 0 {
		return ""
	}
	sort.Strings(unique)
	encoded, _ := json.Marshal(unique)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// ClusterKeyFromArticles derives a deterministic cluster key from the cluster's member articles.
func ClusterKeyFromArticles(articles []Article) string {
	if len(articles) == 0 {
		return ""
	}
	ids := make([]string, 0, len(articles))
	for _, a := range articles {
		id := strings.TrimSpace(a.CanonicalURL)
		if id == "" {
			id = strings.TrimSpace(a.OriginalURL)
		}
		if id == "" && a.ID > 0 {
			id = fmt.Sprintf("article:%d", a.ID)
		}
		if id == "" {
			id = strings.TrimSpace(a.Title)
		}
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ClusterKeyFromURLs(ids)
}

// SeedFromConfig seeds initial sources and interests ONLY once per user (so deletions
// or edits made via the Web UI / CLI are never resurrected on restart).
func (s *Store) SeedFromConfig(ctx context.Context, cfg *config.Config) error {
	seedKey := s.userMetaKey(metaKeyConfigSeeded)
	var seeded string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, seedKey).Scan(&seeded)
	if err == nil && seeded == "1" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	if err := s.SyncFromConfig(ctx, cfg); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT OR REPLACE INTO meta (key, value) VALUES (?, '1')`, seedKey)
	return err
}

const (
	metaKeyConfigSeeded      = "config_seeded"
	metaKeySchedulerState    = "scheduler_state"
	metaKeyRefreshRequested  = "refresh_requested"
	metaKeyLastRunStats      = "last_run_stats"
	metaKeyOnboardingSkipped = "onboarding_skipped"
	metaKeyHideRead          = "hide_read"
	metaKeyAggregatorAICfg   = "aggregator_ai_config"
)

var locationCache sync.Map // map[string]*time.Location

func loadLocationCached(name string) (*time.Location, error) {
	if cached, ok := locationCache.Load(name); ok {
		return cached.(*time.Location), nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, err
	}
	locationCache.Store(name, loc)
	return loc, nil
}

// SetSchedulerState persists the latest scheduler status into the shared SQLite meta table for this user.
func (s *Store) SetSchedulerState(ctx context.Context, state SchedulerState) error {
	if state.UpdatedAt.IsZero() {
		state.UpdatedAt = time.Now().UTC()
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("marshal scheduler state: %w", err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT OR REPLACE INTO meta (key, value) VALUES (?, ?)`,
		s.userMetaKey(metaKeySchedulerState), string(raw),
	)
	return err
}

// ClearSchedulerState removes the persisted scheduler status for this user (called on graceful shutdown).
func (s *Store) ClearSchedulerState(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, s.userMetaKey(metaKeySchedulerState))
	return err
}

// GetSchedulerState returns the last recorded scheduler status for this user, or (nil, nil) if none is stored.
func (s *Store) GetSchedulerState(ctx context.Context) (*SchedulerState, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, s.userMetaKey(metaKeySchedulerState)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var state SchedulerState
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return nil, fmt.Errorf("unmarshal scheduler state: %w", err)
	}
	if state.Timezone != "" && !state.NextRunAt.IsZero() {
		if loc, err := loadLocationCached(state.Timezone); err == nil {
			state.NextRunAt = state.NextRunAt.In(loc)
		}
	}
	return &state, nil
}

// SetLastRunStats persists the most recent ingestion run outcome in SQLite meta for this user.
func (s *Store) SetLastRunStats(ctx context.Context, stats LastRunStats) error {
	if stats.CompletedAt.IsZero() {
		stats.CompletedAt = s.now().UTC()
	}
	raw, err := json.Marshal(stats)
	if err != nil {
		return fmt.Errorf("marshal last run stats: %w", err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT OR REPLACE INTO meta (key, value) VALUES (?, ?)`,
		s.userMetaKey(metaKeyLastRunStats), string(raw),
	)
	return err
}

// GetLastRunStats returns the last recorded ingestion run outcome for this user, or (nil, nil) if none is stored.
func (s *Store) GetLastRunStats(ctx context.Context) (*LastRunStats, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, s.userMetaKey(metaKeyLastRunStats)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var stats LastRunStats
	if err := json.Unmarshal([]byte(raw), &stats); err != nil {
		return nil, fmt.Errorf("unmarshal last run stats: %w", err)
	}
	return &stats, nil
}

// SetAIConfig persists the aggregator's instance-wide active AI configuration (provider/model
// settings only; any per-run fallback errors are stripped) so split-container web instances can
// show active AI status even before a user's first ingestion pass finishes.
func (s *Store) SetAIConfig(ctx context.Context, cfg AIRunStatus) error {
	clean := cfg.ConfigOnly()
	raw, err := json.Marshal(clean)
	if err != nil {
		return fmt.Errorf("marshal aggregator ai config: %w", err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT OR REPLACE INTO meta (key, value) VALUES (?, ?)`,
		metaKeyAggregatorAICfg, string(raw),
	)
	return err
}

// GetRefreshRequest returns the current refresh coordination record for this user, or (nil, nil) if none is stored.
func (s *Store) GetRefreshRequest(ctx context.Context) (*RefreshRequest, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, s.userMetaKey(metaKeyRefreshRequested)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var req RefreshRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		return nil, fmt.Errorf("unmarshal refresh request: %w", err)
	}
	return &req, nil
}

// GetRuntimeStatus reads scheduler_state, refresh_requested, last_run_stats, and aggregator_ai_config in a single query.
func (s *Store) GetRuntimeStatus(ctx context.Context) (RuntimeStatus, error) {
	schedKey := s.userMetaKey(metaKeySchedulerState)
	refreshKey := s.userMetaKey(metaKeyRefreshRequested)
	lastRunKey := s.userMetaKey(metaKeyLastRunStats)

	rows, err := s.db.QueryContext(ctx,
		`SELECT key, value FROM meta WHERE key IN (?, ?, ?, ?)`,
		schedKey, refreshKey, lastRunKey, metaKeyAggregatorAICfg,
	)
	if err != nil {
		return RuntimeStatus{}, err
	}
	defer rows.Close()

	var status RuntimeStatus
	for rows.Next() {
		var key, raw string
		if err := rows.Scan(&key, &raw); err != nil {
			return RuntimeStatus{}, err
		}
		switch key {
		case schedKey:
			var st SchedulerState
			if json.Unmarshal([]byte(raw), &st) == nil {
				if st.Timezone != "" && !st.NextRunAt.IsZero() {
					if loc, err := loadLocationCached(st.Timezone); err == nil {
						st.NextRunAt = st.NextRunAt.In(loc)
					}
				}
				status.Scheduler = &st
			}
		case refreshKey:
			var req RefreshRequest
			if json.Unmarshal([]byte(raw), &req) == nil {
				status.Refresh = &req
			}
		case lastRunKey:
			var lr LastRunStats
			if json.Unmarshal([]byte(raw), &lr) == nil {
				status.LastRun = &lr
			}
		case metaKeyAggregatorAICfg:
			var aiCfg AIRunStatus
			if json.Unmarshal([]byte(raw), &aiCfg) == nil {
				clean := aiCfg.ConfigOnly()
				status.AIConfig = &clean
			}
		}
	}
	if err := rows.Err(); err != nil {
		return RuntimeStatus{}, err
	}
	return status, nil
}

// GetOnboardingSkipped reports whether this user dismissed the onboarding prompt.
func (s *Store) GetOnboardingSkipped(ctx context.Context) (bool, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, s.userMetaKey(metaKeyOnboardingSkipped)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(raw) == "1", nil
}

// SetOnboardingSkipped records or clears whether this user dismissed the onboarding prompt.
func (s *Store) SetOnboardingSkipped(ctx context.Context, skipped bool) error {
	key := s.userMetaKey(metaKeyOnboardingSkipped)
	if skipped {
		_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO meta (key, value) VALUES (?, '1')`, key)
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, key)
	return err
}

// GetHideRead reports whether this user enabled auto-hiding read stories on the Daily Edition.
func (s *Store) GetHideRead(ctx context.Context) (bool, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, s.userMetaKey(metaKeyHideRead)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(raw) == "1", nil
}

// SetHideRead persists or clears whether this user hides read stories on the Daily Edition.
func (s *Store) SetHideRead(ctx context.Context, hide bool) error {
	key := s.userMetaKey(metaKeyHideRead)
	if hide {
		_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO meta (key, value) VALUES (?, '1')`, key)
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, key)
	return err
}

// RequestRefresh atomically enqueues a pending refresh request in SQLite meta for this user.
// If a fresh pending or running request already exists, queued is false and the existing record is returned.
func (s *Store) RequestRefresh(ctx context.Context) (RefreshRequest, bool, error) {
	refreshKey := s.userMetaKey(metaKeyRefreshRequested)
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return RefreshRequest{}, false, fmt.Errorf("acquire connection for refresh request: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return RefreshRequest{}, false, fmt.Errorf("begin refresh request tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	now := s.now().UTC()
	var existingRaw string
	err = conn.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, refreshKey).Scan(&existingRaw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return RefreshRequest{}, false, fmt.Errorf("read refresh request: %w", err)
	}
	if err == nil {
		var existing RefreshRequest
		if json.Unmarshal([]byte(existingRaw), &existing) == nil && existing.IsFresh(now) {
			if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
				return RefreshRequest{}, false, fmt.Errorf("commit refresh request check: %w", err)
			}
			committed = true
			return existing, false, nil
		}
	}

	req := RefreshRequest{
		State:       RefreshStatePending,
		RequestedAt: now,
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return RefreshRequest{}, false, fmt.Errorf("marshal refresh request: %w", err)
	}
	if _, err := conn.ExecContext(ctx,
		`INSERT OR REPLACE INTO meta (key, value) VALUES (?, ?)`,
		refreshKey, string(raw),
	); err != nil {
		return RefreshRequest{}, false, fmt.Errorf("write refresh request: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return RefreshRequest{}, false, fmt.Errorf("commit refresh request: %w", err)
	}
	committed = true
	return req, true, nil
}

// ClaimRefreshRequest atomically claims a pending refresh request for this user by transitioning it to "running".
// Uses a lock-free read fast path when idle so polling incurs zero SQLite write contention.
func (s *Store) ClaimRefreshRequest(ctx context.Context) (bool, error) {
	refreshKey := s.userMetaKey(metaKeyRefreshRequested)
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, refreshKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var peek RefreshRequest
	if err := json.Unmarshal([]byte(raw), &peek); err != nil || peek.State != RefreshStatePending {
		return false, nil
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, fmt.Errorf("acquire connection for refresh claim: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return false, fmt.Errorf("begin refresh claim tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	err = conn.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, refreshKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read refresh request for claim: %w", err)
	}
	var req RefreshRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil || req.State != RefreshStatePending {
		return false, nil
	}

	req.State = RefreshStateRunning
	req.StartedAt = s.now().UTC()
	updated, err := json.Marshal(req)
	if err != nil {
		return false, fmt.Errorf("marshal claimed refresh request: %w", err)
	}
	if _, err := conn.ExecContext(ctx,
		`INSERT OR REPLACE INTO meta (key, value) VALUES (?, ?)`,
		refreshKey, string(updated),
	); err != nil {
		return false, fmt.Errorf("update claimed refresh request: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return false, fmt.Errorf("commit claimed refresh request: %w", err)
	}
	committed = true
	return true, nil
}

// MarkRefreshRunning marks an ingestion pass for this user as actively running in SQLite meta,
// preserving RequestedAt if a pending request was already queued.
func (s *Store) MarkRefreshRunning(ctx context.Context) error {
	refreshKey := s.userMetaKey(metaKeyRefreshRequested)
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection for mark running: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("begin mark running tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	now := s.now().UTC()
	req := RefreshRequest{
		State:     RefreshStateRunning,
		StartedAt: now,
	}
	var existingRaw string
	if err := conn.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, refreshKey).Scan(&existingRaw); err == nil {
		var existing RefreshRequest
		if json.Unmarshal([]byte(existingRaw), &existing) == nil && !existing.RequestedAt.IsZero() {
			req.RequestedAt = existing.RequestedAt
		}
	}

	raw, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("marshal running refresh state: %w", err)
	}
	if _, err := conn.ExecContext(ctx,
		`INSERT OR REPLACE INTO meta (key, value) VALUES (?, ?)`,
		refreshKey, string(raw),
	); err != nil {
		return fmt.Errorf("write running refresh state: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("commit running refresh state: %w", err)
	}
	committed = true
	return nil
}

// ClearRunningRefresh clears the refresh coordination record for this user if it is currently marked "running"
// (or malformed), leaving any newly queued "pending" request intact.
func (s *Store) ClearRunningRefresh(ctx context.Context) error {
	refreshKey := s.userMetaKey(metaKeyRefreshRequested)
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection for clear running: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("begin clear running tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	var raw string
	err = conn.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, refreshKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read refresh request for clear: %w", err)
	}
	var req RefreshRequest
	if err := json.Unmarshal([]byte(raw), &req); err == nil && req.State == RefreshStatePending {
		// Preserve a pending request so it is picked up on the next poll or restart.
		return nil
	}

	if _, err := conn.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, refreshKey); err != nil {
		return fmt.Errorf("delete running refresh state: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("commit clear running refresh: %w", err)
	}
	committed = true
	return nil
}

// SyncFromConfig upserts all sources and interests defined in cfg into SQLite.
func (s *Store) SyncFromConfig(ctx context.Context, cfg *config.Config) error {
	for _, src := range cfg.Sources {
		if err := validateHTTPURL(src.URL); err != nil {
			return fmt.Errorf("invalid source URL %q: %w", src.URL, err)
		}
		enabled := true
		if src.Enabled != nil {
			enabled = *src.Enabled
		}
		kind := src.Kind
		if kind == "" {
			kind = "auto"
		}
		trimmedName := strings.TrimSpace(src.Name)
		trimmedURL := strings.TrimSpace(src.URL)

		if err := s.upsertSourceAndReindexFTS(ctx, trimmedName, trimmedURL, kind, strings.TrimSpace(src.License), src.AllowFullCopy, enabled); err != nil {
			return fmt.Errorf("sync source %q: %w", src.Name, err)
		}
	}

	for _, interest := range cfg.Interests {
		if err := s.syncInterestTree(ctx, nil, "", interest); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) syncInterestTree(ctx context.Context, parentID *int64, parentPath string, node config.InterestConfig) error {
	path := node.Name
	if parentPath != "" {
		path = parentPath + " > " + node.Name
	}
	slug := node.Slug
	if slug == "" {
		slug = config.Slugify(node.Name)
	}
	weight := node.Weight
	if weight <= 0 {
		weight = 1.0
	}
	maxStories := node.MaxStories
	if maxStories < 0 {
		maxStories = 0
	}
	kwJSON := marshalStringSlice(node.Keywords)
	exJSON := marshalStringSlice(node.Exclude)

	uid := s.effectiveUserID()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO interests (user_id, parent_id, name, slug, path, keywords_json, exclude_json, weight, max_stories, enabled)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1)
ON CONFLICT(user_id, path) DO UPDATE SET
	parent_id = excluded.parent_id,
	name = excluded.name,
	slug = excluded.slug,
	keywords_json = excluded.keywords_json,
	exclude_json = excluded.exclude_json,
	weight = excluded.weight,
	max_stories = excluded.max_stories`,
		uid, parentID, node.Name, slug, path, kwJSON, exJSON, weight, maxStories,
	)
	if err != nil {
		return fmt.Errorf("sync interest %q: %w", path, err)
	}

	var id int64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM interests WHERE user_id = ? AND path = ?`, uid, path).Scan(&id); err != nil {
		return fmt.Errorf("lookup interest %q: %w", path, err)
	}

	for _, child := range node.Children {
		if err := s.syncInterestTree(ctx, &id, path, child); err != nil {
			return err
		}
	}
	return nil
}

// --- Sources ---

const sourceSelectColumns = `id, name, url, kind, license, allow_full_copy, enabled, last_fetched_at, last_error, last_error_at, consecutive_failures, etag, last_modified, next_retry_at, created_at`

func scanSource(scanner interface{ Scan(...any) error }) (Source, error) {
	var src Source
	var allowCopy, enabled int
	var lastFetched, lastErrorAt, nextRetryAt sql.NullString
	var createdAt string
	if err := scanner.Scan(
		&src.ID, &src.Name, &src.URL, &src.Kind, &src.License,
		&allowCopy, &enabled, &lastFetched,
		&src.LastError, &lastErrorAt, &src.ConsecutiveFailures,
		&src.ETag, &src.LastModified, &nextRetryAt,
		&createdAt,
	); err != nil {
		return Source{}, err
	}
	src.AllowFullCopy = allowCopy != 0
	src.Enabled = enabled != 0
	if lastFetched.Valid && lastFetched.String != "" {
		if t, err := time.Parse(time.RFC3339, lastFetched.String); err == nil {
			src.LastFetchedAt = &t
		}
	}
	if lastErrorAt.Valid && lastErrorAt.String != "" {
		if t, err := time.Parse(time.RFC3339, lastErrorAt.String); err == nil {
			src.LastErrorAt = &t
		}
	}
	if nextRetryAt.Valid && nextRetryAt.String != "" {
		if t, err := time.Parse(time.RFC3339, nextRetryAt.String); err == nil {
			src.NextRetryAt = &t
		}
	}
	src.CreatedAt, _ = time.Parse(time.RFC3339, createdAt)
	return src, nil
}

func (s *Store) GetSource(ctx context.Context, id int64) (*Source, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+sourceSelectColumns+` FROM sources WHERE id = ? AND user_id = ?`, id, s.effectiveUserID())
	src, err := scanSource(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &src, nil
}

func (s *Store) ListSources(ctx context.Context, onlyEnabled bool) ([]Source, error) {
	query := `SELECT ` + sourceSelectColumns + ` FROM sources WHERE user_id = ?`
	if onlyEnabled {
		query += ` AND enabled = 1`
	}
	query += ` ORDER BY name ASC`

	rows, err := s.db.QueryContext(ctx, query, s.effectiveUserID())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Source
	for rows.Next() {
		src, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, src)
	}
	return out, rows.Err()
}

func (s *Store) AddSource(ctx context.Context, src Source) (int64, error) {
	srcURL := strings.TrimSpace(src.URL)
	if err := validateHTTPURL(srcURL); err != nil {
		return 0, err
	}
	if strings.TrimSpace(src.Name) == "" {
		src.Name = srcURL
	}
	if src.Kind == "" {
		src.Kind = "auto"
	}
	res, err := s.db.ExecContext(ctx, `
INSERT INTO sources (user_id, name, url, kind, license, allow_full_copy, enabled, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		s.effectiveUserID(),
		strings.TrimSpace(src.Name),
		srcURL,
		src.Kind,
		strings.TrimSpace(src.License),
		boolToInt(src.AllowFullCopy),
		boolToInt(src.Enabled),
		time.Now().UTC().Format(time.RFC3339),
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ImportSourcesResult summarizes a bulk source import (e.g. from OPML).
type ImportSourcesResult struct {
	Added     int
	Duplicate int
	Invalid   int
}

// ImportSources inserts non-duplicate HTTP/HTTPS sources in a single transaction,
// leaving existing sources untouched.
func (s *Store) ImportSources(ctx context.Context, sources []Source) (ImportSourcesResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ImportSourcesResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
INSERT OR IGNORE INTO sources (user_id, name, url, kind, license, allow_full_copy, enabled, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return ImportSourcesResult{}, err
	}
	defer stmt.Close()

	uid := s.effectiveUserID()
	nowStr := s.now().UTC().Format(time.RFC3339)
	var result ImportSourcesResult
	for _, src := range sources {
		srcURL := strings.TrimSpace(src.URL)
		if err := validateHTTPURL(srcURL); err != nil {
			result.Invalid++
			continue
		}
		name := strings.TrimSpace(src.Name)
		if name == "" {
			name = srcURL
		}
		kind := strings.TrimSpace(src.Kind)
		if kind == "" {
			kind = "auto"
		}
		res, err := stmt.ExecContext(ctx,
			uid,
			name,
			srcURL,
			kind,
			strings.TrimSpace(src.License),
			boolToInt(src.AllowFullCopy),
			boolToInt(src.Enabled),
			nowStr,
		)
		if err != nil {
			return ImportSourcesResult{}, err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return ImportSourcesResult{}, err
		}
		if affected > 0 {
			result.Added++
		} else {
			result.Duplicate++
		}
	}

	if err := tx.Commit(); err != nil {
		return ImportSourcesResult{}, err
	}
	return result, nil
}

func (s *Store) SetSourceEnabled(ctx context.Context, id int64, enabled bool) error {
	uid := s.effectiveUserID()
	if enabled {
		_, err := s.db.ExecContext(ctx, `UPDATE sources SET enabled = 1, next_retry_at = NULL WHERE id = ? AND user_id = ?`, id, uid)
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE sources SET enabled = 0 WHERE id = ? AND user_id = ?`, id, uid)
	return err
}

// DeleteSource removes a source and cleans up any stories left without articles.
func (s *Store) DeleteSource(ctx context.Context, id int64) error {
	uid := s.effectiveUserID()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	affectedRows, err := tx.QueryContext(ctx, `
SELECT DISTINCT sa.story_id
FROM story_articles sa
JOIN articles a ON a.id = sa.article_id
JOIN stories st ON st.id = sa.story_id
WHERE a.source_id = ? AND a.user_id = ? AND st.user_id = ?`, id, uid, uid)
	if err != nil {
		return err
	}
	var affectedStoryIDs []int64
	for affectedRows.Next() {
		var sid int64
		if err := affectedRows.Scan(&sid); err != nil {
			affectedRows.Close()
			return err
		}
		affectedStoryIDs = append(affectedStoryIDs, sid)
	}
	if err := affectedRows.Err(); err != nil {
		affectedRows.Close()
		return err
	}
	affectedRows.Close()

	res, err := tx.ExecContext(ctx, `DELETE FROM sources WHERE id = ? AND user_id = ?`, id, uid)
	if err != nil {
		return err
	}
	if affected, err := res.RowsAffected(); err == nil && affected == 0 {
		return tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `
DELETE FROM stories
WHERE user_id = ?
  AND NOT EXISTS (SELECT 1 FROM story_articles sa WHERE sa.story_id = stories.id)`, uid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE editions
SET story_count = (
        SELECT COUNT(*)
        FROM stories
        WHERE stories.user_id = editions.user_id
          AND stories.edition_date = editions.edition_date
    ),
    article_count = (
        SELECT COUNT(DISTINCT sa.article_id)
        FROM stories st
        JOIN story_articles sa ON sa.story_id = st.id
        WHERE st.user_id = editions.user_id
          AND st.edition_date = editions.edition_date
    )
WHERE user_id = ?`, uid); err != nil {
		return err
	}
	for _, sid := range affectedStoryIDs {
		if err := upsertStoryFTSTx(ctx, tx, sid); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) upsertSourceAndReindexFTS(ctx context.Context, name, srcURL, kind, license string, allowFullCopy, enabled bool) error {
	uid := s.effectiveUserID()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var existingID int64
	var existingName string
	err = tx.QueryRowContext(ctx, `SELECT id, name FROM sources WHERE user_id = ? AND url = ?`, uid, srcURL).Scan(&existingID, &existingName)
	foundExisting := false
	switch {
	case err == nil:
		foundExisting = true
	case errors.Is(err, sql.ErrNoRows):
	default:
		return err
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO sources (user_id, name, url, kind, license, allow_full_copy, enabled, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(user_id, url) DO UPDATE SET
	name = excluded.name,
	kind = excluded.kind,
	license = excluded.license,
	allow_full_copy = excluded.allow_full_copy,
	enabled = excluded.enabled`,
		uid, name, srcURL, kind, license,
		boolToInt(allowFullCopy), boolToInt(enabled), time.Now().UTC().Format(time.RFC3339),
	); err != nil {
		return err
	}

	if foundExisting && existingName != name {
		if err := reindexStoriesForSourceTx(ctx, tx, uid, existingID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func reindexStoriesForSourceTx(ctx context.Context, tx *sql.Tx, userID, sourceID int64) error {
	rows, err := tx.QueryContext(ctx, `
SELECT DISTINCT sa.story_id
FROM story_articles sa
JOIN articles a ON a.id = sa.article_id
JOIN stories st ON st.id = sa.story_id
WHERE a.source_id = ? AND a.user_id = ? AND st.user_id = ?`, sourceID, userID, userID)
	if err != nil {
		return err
	}
	var storyIDs []int64
	for rows.Next() {
		var sid int64
		if err := rows.Scan(&sid); err != nil {
			rows.Close()
			return err
		}
		storyIDs = append(storyIDs, sid)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for _, sid := range storyIDs {
		if err := upsertStoryFTSTx(ctx, tx, sid); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) MarkSourceFetched(ctx context.Context, id int64, when time.Time) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE sources
SET last_fetched_at = ?,
    last_error = '',
    last_error_at = NULL,
    consecutive_failures = 0,
    next_retry_at = NULL
WHERE id = ? AND user_id = ?`, when.UTC().Format(time.RFC3339), id, s.effectiveUserID())
	return err
}

// RecordSourceFetchSuccess marks a source as freshly fetched, clears any recorded error
// and backoff state, and updates its conditional HTTP validators (ETag / Last-Modified).
func (s *Store) RecordSourceFetchSuccess(ctx context.Context, id int64, when time.Time, etag, lastModified string) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE sources
SET last_fetched_at = ?,
    last_error = '',
    last_error_at = NULL,
    consecutive_failures = 0,
    etag = ?,
    last_modified = ?,
    next_retry_at = NULL
WHERE id = ? AND user_id = ?`,
		when.UTC().Format(time.RFC3339),
		sanitizeHTTPValidator(etag),
		sanitizeHTTPValidator(lastModified),
		id,
		s.effectiveUserID(),
	)
	return err
}

// RecordSourceFetchError increments a source's consecutive failure count, records the sanitized
// error message and timestamp, and schedules the next retry using exponential backoff.
func (s *Store) RecordSourceFetchError(ctx context.Context, id int64, when time.Time, errMsg string) (int, time.Time, error) {
	uid := s.effectiveUserID()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("acquire connection for source fetch error: %w", err)
	}
	defer conn.Close()

	// Use BEGIN IMMEDIATE so concurrent containers (aggregator + web retry) serialize
	// under busy_timeout instead of failing on a deferred read-to-write lock upgrade.
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return 0, time.Time{}, fmt.Errorf("begin source fetch error tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	var prevFailures int
	err = conn.QueryRowContext(ctx, `SELECT consecutive_failures FROM sources WHERE id = ? AND user_id = ?`, id, uid).Scan(&prevFailures)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, time.Time{}, nil
	}
	if err != nil {
		return 0, time.Time{}, err
	}

	failures := prevFailures + 1
	whenUTC := when.UTC()
	nextRetry := whenUTC.Add(SourceBackoffDuration(failures))

	if _, err := conn.ExecContext(ctx, `
UPDATE sources
SET last_error = ?,
    last_error_at = ?,
    consecutive_failures = ?,
    next_retry_at = ?
WHERE id = ? AND user_id = ?`,
		sanitizeSourceError(errMsg),
		whenUTC.Format(time.RFC3339),
		failures,
		nextRetry.Format(time.RFC3339),
		id,
		uid,
	); err != nil {
		return 0, time.Time{}, err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return 0, time.Time{}, fmt.Errorf("commit source fetch error: %w", err)
	}
	committed = true
	return failures, nextRetry, nil
}

// ResetSourceBackoff clears a source's backoff window so it will be attempted on the next run.
func (s *Store) ResetSourceBackoff(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sources SET next_retry_at = NULL WHERE id = ? AND user_id = ?`, id, s.effectiveUserID())
	return err
}

const (
	maxHTTPValidatorBytes = 512
	maxSourceErrorRunes   = 500
)

func sanitizeHTTPValidator(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > maxHTTPValidatorBytes {
		return ""
	}
	for i := 0; i < len(v); i++ {
		b := v[i]
		if (b < 0x20 && b != '\t') || b == 0x7f {
			return ""
		}
	}
	return v
}

func sanitizeSourceError(msg string) string {
	msg = strings.Join(strings.Fields(msg), " ")
	if msg == "" {
		return "unknown fetch error"
	}
	runes := []rune(msg)
	if len(runes) <= maxSourceErrorRunes {
		return msg
	}
	return strings.TrimRight(string(runes[:maxSourceErrorRunes-1]), " ") + "…"
}

// --- Interests ---

var (
	// ErrInterestNotFound is returned when an interest ID does not exist.
	ErrInterestNotFound = errors.New("interest not found")
	// ErrInterestConflict is returned when renaming an interest would collide with an existing path.
	ErrInterestConflict = errors.New("interest path already exists")
	// ErrInvalidInterest is returned when interest fields fail validation.
	ErrInvalidInterest = errors.New("invalid interest")
)

// HasInterests reports whether at least one interest node exists for this user without loading or decoding rows.
func (s *Store) HasInterests(ctx context.Context) (bool, error) {
	var exists int
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM interests WHERE user_id = ?)`, s.effectiveUserID()).Scan(&exists); err != nil {
		return false, err
	}
	return exists != 0, nil
}

func (s *Store) ListInterestsFlat(ctx context.Context, onlyEnabled bool) ([]Interest, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, parent_id, name, slug, path, keywords_json, exclude_json, weight, max_stories, enabled FROM interests WHERE user_id = ? ORDER BY path ASC`, s.effectiveUserID())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var all []Interest
	for rows.Next() {
		var it Interest
		var parentID sql.NullInt64
		var kwJSON, exJSON string
		var enabled int
		if err := rows.Scan(&it.ID, &parentID, &it.Name, &it.Slug, &it.Path, &kwJSON, &exJSON, &it.Weight, &it.MaxStories, &enabled); err != nil {
			return nil, err
		}
		if it.MaxStories < 0 {
			it.MaxStories = 0
		}
		if parentID.Valid {
			v := parentID.Int64
			it.ParentID = &v
		}
		_ = json.Unmarshal([]byte(kwJSON), &it.Keywords)
		_ = json.Unmarshal([]byte(exJSON), &it.Exclude)
		it.Enabled = enabled != 0
		all = append(all, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !onlyEnabled {
		return all, nil
	}
	return filterEffectivelyEnabledInterests(all), nil
}

// filterEffectivelyEnabledInterests retains only interests that are enabled along with all of their ancestors.
func filterEffectivelyEnabledInterests(all []Interest) []Interest {
	byID := make(map[int64]Interest, len(all))
	for _, it := range all {
		byID[it.ID] = it
	}
	memo := make(map[int64]bool, len(all))
	var isEnabled func(id int64) bool
	isEnabled = func(id int64) bool {
		if v, ok := memo[id]; ok {
			return v
		}
		memo[id] = false
		it, ok := byID[id]
		if !ok || !it.Enabled {
			return false
		}
		if it.ParentID != nil && !isEnabled(*it.ParentID) {
			return false
		}
		memo[id] = true
		return true
	}
	out := make([]Interest, 0, len(all))
	for _, it := range all {
		if isEnabled(it.ID) {
			out = append(out, it)
		}
	}
	return out
}

func (s *Store) ListInterestTree(ctx context.Context, onlyEnabled bool) ([]Interest, error) {
	flat, err := s.ListInterestsFlat(ctx, onlyEnabled)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]Interest, len(flat))
	for _, it := range flat {
		byID[it.ID] = it
	}
	childrenByParent := make(map[int64][]int64)
	var rootIDs []int64
	for _, it := range flat {
		if it.ParentID != nil {
			if _, ok := byID[*it.ParentID]; ok {
				childrenByParent[*it.ParentID] = append(childrenByParent[*it.ParentID], it.ID)
				continue
			}
		}
		rootIDs = append(rootIDs, it.ID)
	}
	var build func(id int64) Interest
	build = func(id int64) Interest {
		node := byID[id]
		node.Children = nil
		for _, cid := range childrenByParent[id] {
			node.Children = append(node.Children, build(cid))
		}
		return node
	}
	result := make([]Interest, 0, len(rootIDs))
	for _, id := range rootIDs {
		result = append(result, build(id))
	}
	return result, nil
}

func validateInterestName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("%w: interest name is required", ErrInvalidInterest)
	}
	if strings.Contains(name, " > ") || strings.ContainsRune(name, '\x00') {
		return "", fmt.Errorf("%w: interest name must not contain %q or NUL characters", ErrInvalidInterest, " > ")
	}
	return name, nil
}

func (s *Store) AddInterest(ctx context.Context, parentID *int64, name string, keywords, exclude []string, weight float64, maxStories int) (int64, error) {
	name, err := validateInterestName(name)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(weight) || math.IsInf(weight, 0) {
		return 0, fmt.Errorf("%w: interest weight must be finite", ErrInvalidInterest)
	}
	if weight <= 0 {
		weight = 1.0
	}
	if maxStories < 0 {
		return 0, fmt.Errorf("%w: interest max_stories must be >= 0", ErrInvalidInterest)
	}
	uid := s.effectiveUserID()
	path := name
	if parentID != nil {
		var parentPath string
		if err := s.db.QueryRowContext(ctx, `SELECT path FROM interests WHERE id = ? AND user_id = ?`, *parentID, uid).Scan(&parentPath); err != nil {
			return 0, fmt.Errorf("parent interest not found: %w", err)
		}
		path = parentPath + " > " + name
	}
	res, err := s.db.ExecContext(ctx, `
INSERT INTO interests (user_id, parent_id, name, slug, path, keywords_json, exclude_json, weight, max_stories, enabled)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1)`,
		uid, parentID, name, config.Slugify(name), path, marshalStringSlice(keywords), marshalStringSlice(exclude), weight, maxStories,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateInterest updates an existing interest node's name, keywords, exclusions, weight, and per-interest story cap.
// If the node is renamed, all descendant paths are updated atomically in the same SQLite transaction.
func (s *Store) UpdateInterest(ctx context.Context, id int64, name string, keywords, exclude []string, weight float64, maxStories int) error {
	name, err := validateInterestName(name)
	if err != nil {
		return err
	}
	if math.IsNaN(weight) || math.IsInf(weight, 0) {
		return fmt.Errorf("%w: interest weight must be finite", ErrInvalidInterest)
	}
	if weight <= 0 {
		weight = 1.0
	}
	if maxStories < 0 {
		return fmt.Errorf("%w: interest max_stories must be >= 0", ErrInvalidInterest)
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection for interest update: %w", err)
	}
	defer conn.Close()

	// Use BEGIN IMMEDIATE so split-container writes wait under busy_timeout instead of
	// failing immediately on a DEFERRED read-to-write lock upgrade.
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("begin interest update tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	uid := s.effectiveUserID()
	var parentID sql.NullInt64
	var oldPath string
	err = conn.QueryRowContext(ctx, `SELECT parent_id, path FROM interests WHERE id = ? AND user_id = ?`, id, uid).Scan(&parentID, &oldPath)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInterestNotFound
	}
	if err != nil {
		return err
	}

	newPath := name
	if parentID.Valid {
		var parentPath string
		if err := conn.QueryRowContext(ctx, `SELECT path FROM interests WHERE id = ? AND user_id = ?`, parentID.Int64, uid).Scan(&parentPath); err != nil {
			return fmt.Errorf("lookup parent interest %d: %w", parentID.Int64, err)
		}
		newPath = parentPath + " > " + name
	}

	slug := config.Slugify(name)
	kwJSON := marshalStringSlice(keywords)
	exJSON := marshalStringSlice(exclude)

	if newPath == oldPath {
		if _, err := conn.ExecContext(ctx, `
UPDATE interests
SET name = ?, slug = ?, keywords_json = ?, exclude_json = ?, weight = ?, max_stories = ?
WHERE id = ? AND user_id = ?`,
			name, slug, kwJSON, exJSON, weight, maxStories, id, uid,
		); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
			return fmt.Errorf("commit interest update: %w", err)
		}
		committed = true
		return nil
	}

	type descRow struct {
		id       int64
		parentID int64
		name     string
	}
	rows, err := conn.QueryContext(ctx, `
WITH RECURSIVE subtree(id, parent_id, name, depth) AS (
	SELECT id, parent_id, name, 1
	FROM interests
	WHERE parent_id = ? AND user_id = ?
	UNION ALL
	SELECT i.id, i.parent_id, i.name, s.depth + 1
	FROM interests i
	JOIN subtree s ON i.parent_id = s.id
	WHERE i.user_id = ?
)
SELECT id, parent_id, name FROM subtree ORDER BY depth ASC, id ASC`, id, uid, uid)
	if err != nil {
		return err
	}
	var descendants []descRow
	for rows.Next() {
		var d descRow
		if err := rows.Scan(&d.id, &d.parentID, &d.name); err != nil {
			rows.Close()
			return err
		}
		descendants = append(descendants, d)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	newPaths := make(map[int64]string, 1+len(descendants))
	orderedIDs := make([]int64, 0, 1+len(descendants))
	newPaths[id] = newPath
	orderedIDs = append(orderedIDs, id)
	for _, d := range descendants {
		p := newPaths[d.parentID] + " > " + d.name
		newPaths[d.id] = p
		orderedIDs = append(orderedIDs, d.id)
	}

	// Ensure none of the target paths collide with any row outside the renamed subtree.
	for _, nid := range orderedIDs {
		var conflictID int64
		err := conn.QueryRowContext(ctx, `SELECT id FROM interests WHERE user_id = ? AND path = ?`, uid, newPaths[nid]).Scan(&conflictID)
		if err == nil {
			if _, inSubtree := newPaths[conflictID]; !inSubtree {
				return fmt.Errorf("%w: %q", ErrInterestConflict, newPaths[nid])
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}

	// Assign temporary unique paths within the transaction when updating a subtree
	// so intermediate updates cannot trip UNIQUE(user_id, path) on self-overlapping renames.
	if len(descendants) > 0 {
		for _, nid := range orderedIDs {
			tmpPath := fmt.Sprintf("\x00rename:%d:%d", id, nid)
			if _, err := conn.ExecContext(ctx, `UPDATE interests SET path = ? WHERE id = ? AND user_id = ?`, tmpPath, nid, uid); err != nil {
				return err
			}
		}
	}

	if _, err := conn.ExecContext(ctx, `
UPDATE interests
SET name = ?, slug = ?, path = ?, keywords_json = ?, exclude_json = ?, weight = ?, max_stories = ?
WHERE id = ? AND user_id = ?`,
		name, slug, newPath, kwJSON, exJSON, weight, maxStories, id, uid,
	); err != nil {
		return err
	}
	for _, d := range descendants {
		if _, err := conn.ExecContext(ctx, `UPDATE interests SET path = ? WHERE id = ? AND user_id = ?`, newPaths[d.id], d.id, uid); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("commit interest rename: %w", err)
	}
	committed = true
	return nil
}

// SetInterestEnabled pauses or enables an interest node. Returns false if no interest with id exists for this user.
func (s *Store) SetInterestEnabled(ctx context.Context, id int64, enabled bool) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE interests SET enabled = ? WHERE id = ? AND user_id = ?`, boolToInt(enabled), id, s.effectiveUserID())
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

func (s *Store) DeleteInterest(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM interests WHERE id = ? AND user_id = ?`, id, s.effectiveUserID())
	return err
}

// --- Articles ---

// UpsertArticle atomically inserts or updates an article by canonical_url while preserving
// previously cached open-licensed copies (AllowCopy/FullText) and timestamps.
func (s *Store) UpsertArticle(ctx context.Context, a Article) (int64, error) {
	topicsJSON := marshalStringSlice(a.MatchedTopics)
	now := time.Now().UTC()
	pub := a.PublishedAt
	if pub.IsZero() {
		pub = now
	}
	pubStr := pub.UTC().Format(time.RFC3339)
	nowStr := now.Format(time.RFC3339)

	// Only update published_at on conflict when caller supplied a known timestamp.
	hasKnownPub := 0
	if !a.PublishedAt.IsZero() {
		hasKnownPub = 1
	}

	uid := s.effectiveUserID()
	var id int64
	err := s.db.QueryRowContext(ctx, `
INSERT INTO articles (
	user_id, source_id, canonical_url, original_url, title, author, published_at,
	excerpt, full_text, license, allow_copy, paywall_status, content_hash,
	matched_topics_json, relevance_score, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(user_id, canonical_url) DO UPDATE SET
	original_url = excluded.original_url,
	title = excluded.title,
	author = CASE WHEN excluded.author != '' THEN excluded.author ELSE articles.author END,
	published_at = CASE WHEN ? = 1 THEN excluded.published_at ELSE articles.published_at END,
	excerpt = CASE WHEN length(excluded.excerpt) >= length(articles.excerpt) THEN excluded.excerpt ELSE articles.excerpt END,
	license = CASE WHEN excluded.license != '' THEN excluded.license ELSE articles.license END,
	allow_copy = MAX(articles.allow_copy, excluded.allow_copy),
	full_text = CASE
		WHEN excluded.allow_copy = 1 AND length(excluded.full_text) >= length(articles.full_text) THEN excluded.full_text
		ELSE articles.full_text
	END,
	paywall_status = excluded.paywall_status,
	content_hash = excluded.content_hash,
	matched_topics_json = excluded.matched_topics_json,
	relevance_score = excluded.relevance_score
RETURNING id`,
		uid, a.SourceID, a.CanonicalURL, a.OriginalURL, a.Title, a.Author, pubStr,
		a.Excerpt, a.FullText, a.License, boolToInt(a.AllowCopy), a.PaywallStatus, a.ContentHash,
		topicsJSON, a.RelevanceScore, nowStr,
		hasKnownPub,
	).Scan(&id)
	return id, err
}

// MarkArticlePaywalled marks an already-stored article as paywalled and wipes any cached FullText.
func (s *Store) MarkArticlePaywalled(ctx context.Context, canonicalURL string) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE articles SET paywall_status = 'paywalled', allow_copy = 0, full_text = ''
WHERE user_id = ? AND canonical_url = ?`, s.effectiveUserID(), canonicalURL)
	return err
}

// --- Paywall Blocked Domains ---

// ListBlockedDomains returns all custom paywall blocked domains persisted for this user, sorted alphabetically.
func (s *Store) ListBlockedDomains(ctx context.Context) ([]BlockedDomain, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT domain, created_at FROM blocked_domains WHERE user_id = ? ORDER BY domain ASC`, s.effectiveUserID())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []BlockedDomain
	for rows.Next() {
		var bd BlockedDomain
		var created string
		if err := rows.Scan(&bd.Domain, &created); err != nil {
			return nil, err
		}
		bd.CreatedAt, _ = time.Parse(time.RFC3339, created)
		out = append(out, bd)
	}
	return out, rows.Err()
}

// HasBlockedDomain reports whether the normalized domain is present in blocked_domains for this user.
func (s *Store) HasBlockedDomain(ctx context.Context, rawDomain string) (bool, error) {
	domain, err := paywall.NormalizeDomain(rawDomain)
	if err != nil {
		return false, ErrInvalidDomain
	}
	var exists int
	err = s.db.QueryRowContext(ctx, `SELECT 1 FROM blocked_domains WHERE user_id = ? AND domain = ?`, s.effectiveUserID(), domain).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// BlockDomainAndMarkArticlesPaywalled atomically persists a custom blocked domain for this user and marks
// all matching articles belonging to this user as paywalled, clearing allow_copy and any cached full_text.
func (s *Store) BlockDomainAndMarkArticlesPaywalled(ctx context.Context, rawDomain string) (string, bool, int64, error) {
	domain, err := paywall.NormalizeDomain(rawDomain)
	if err != nil {
		return "", false, 0, ErrInvalidDomain
	}

	uid := s.effectiveUserID()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	nowStr := s.now().UTC().Format(time.RFC3339)
	res, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO blocked_domains (user_id, domain, created_at)
VALUES (?, ?, ?)`, uid, domain, nowStr)
	if err != nil {
		return "", false, 0, err
	}
	addedRows, err := res.RowsAffected()
	if err != nil {
		return "", false, 0, err
	}

	pattern := "%" + domain + "%"
	rows, err := tx.QueryContext(ctx, `
SELECT id, canonical_url, original_url
FROM articles
WHERE user_id = ?
  AND (paywall_status != 'paywalled' OR allow_copy != 0 OR full_text != '')
  AND (LOWER(canonical_url) LIKE ? OR LOWER(original_url) LIKE ?)`,
		uid, pattern, pattern,
	)
	if err != nil {
		return "", false, 0, err
	}

	var matchedIDs []int64
	for rows.Next() {
		var id int64
		var canonicalURL, originalURL string
		if err := rows.Scan(&id, &canonicalURL, &originalURL); err != nil {
			rows.Close()
			return "", false, 0, err
		}
		if urlMatchesNormalizedDomain(canonicalURL, domain) || urlMatchesNormalizedDomain(originalURL, domain) {
			matchedIDs = append(matchedIDs, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", false, 0, err
	}
	rows.Close()

	const updateChunkSize = 500
	var marked int64
	for start := 0; start < len(matchedIDs); start += updateChunkSize {
		end := start + updateChunkSize
		if end > len(matchedIDs) {
			end = len(matchedIDs)
		}
		chunk := matchedIDs[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, 0, len(chunk)+1)
		args = append(args, uid)
		for _, id := range chunk {
			args = append(args, id)
		}
		upd, err := tx.ExecContext(ctx, fmt.Sprintf(`
UPDATE articles
SET paywall_status = 'paywalled', allow_copy = 0, full_text = ''
WHERE user_id = ? AND id IN (%s)`, placeholders), args...)
		if err != nil {
			return "", false, 0, err
		}
		if n, err := upd.RowsAffected(); err == nil {
			marked += n
		}
	}

	if err := tx.Commit(); err != nil {
		return "", false, 0, err
	}
	return domain, addedRows > 0, marked, nil
}

func urlMatchesNormalizedDomain(rawURL, normalizedDomain string) bool {
	host, err := paywall.ExtractDomain(rawURL)
	if err != nil {
		return false
	}
	return paywall.MatchesDomain(host, normalizedDomain)
}

// RemoveBlockedDomain deletes a custom paywall blocked domain for this user from SQLite.
func (s *Store) RemoveBlockedDomain(ctx context.Context, rawDomain string) (bool, error) {
	domain, err := paywall.NormalizeDomain(rawDomain)
	if err != nil {
		return false, ErrInvalidDomain
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM blocked_domains WHERE user_id = ? AND domain = ?`, s.effectiveUserID(), domain)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// UpdateArticleTopics updates an article's matched topics and relevance score (used when interests change).
func (s *Store) UpdateArticleTopics(ctx context.Context, id int64, matchedTopics []string, score float64) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE articles SET matched_topics_json = ?, relevance_score = ?
WHERE id = ? AND user_id = ?`, marshalStringSlice(matchedTopics), score, id, s.effectiveUserID())
	return err
}

func (s *Store) ListRecentFreeArticles(ctx context.Context, since time.Time, minScore float64) ([]Article, error) {
	uid := s.effectiveUserID()
	rows, err := s.db.QueryContext(ctx, `
SELECT a.id, a.source_id, src.name, a.canonical_url, a.original_url, a.title, a.author,
       a.published_at, a.excerpt, a.full_text, a.license, a.allow_copy, a.paywall_status,
       a.content_hash, a.matched_topics_json, a.relevance_score, a.created_at
FROM articles a
JOIN sources src ON src.id = a.source_id
WHERE a.user_id = ?
  AND src.user_id = ?
  AND a.paywall_status = 'free'
  AND a.published_at >= ?
  AND a.relevance_score >= ?
ORDER BY a.relevance_score DESC, a.published_at DESC`,
		uid, uid, since.UTC().Format(time.RFC3339), minScore,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Article
	for rows.Next() {
		a, err := scanArticle(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// PruneOldArticles removes unreferenced articles older than cutoff for this user to bound SQLite size.
func (s *Store) PruneOldArticles(ctx context.Context, olderThan time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
DELETE FROM articles
WHERE user_id = ?
  AND published_at < ?
  AND NOT EXISTS (SELECT 1 FROM story_articles sa WHERE sa.article_id = articles.id)`,
		s.effectiveUserID(), olderThan.UTC().Format(time.RFC3339),
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// --- Embeddings ---

// UpsertArticleEmbedding stores or replaces the compact float32 embedding blob for an article owned by this user.
func (s *Store) UpsertArticleEmbedding(ctx context.Context, emb ArticleEmbedding) error {
	if emb.ArticleID <= 0 || strings.TrimSpace(emb.Model) == "" || len(emb.Vector) == 0 {
		return nil
	}
	var owned int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM articles WHERE id = ? AND user_id = ?`, emb.ArticleID, s.effectiveUserID()).Scan(&owned); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("article %d not found", emb.ArticleID)
		}
		return err
	}
	nowStr := s.now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
INSERT INTO article_embeddings (article_id, model, content_hash, dimensions, vector, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(article_id) DO UPDATE SET
	model = excluded.model,
	content_hash = excluded.content_hash,
	dimensions = excluded.dimensions,
	vector = excluded.vector,
	updated_at = excluded.updated_at`,
		emb.ArticleID, emb.Model, emb.ContentHash, emb.Dimensions, emb.Vector, nowStr,
	)
	return err
}

// GetArticleEmbeddings loads cached embeddings for articleIDs owned by this user matching model.
func (s *Store) GetArticleEmbeddings(ctx context.Context, articleIDs []int64, model string) (map[int64]ArticleEmbedding, error) {
	out := make(map[int64]ArticleEmbedding)
	if len(articleIDs) == 0 || strings.TrimSpace(model) == "" {
		return out, nil
	}
	uid := s.effectiveUserID()
	const chunkSize = 500
	for start := 0; start < len(articleIDs); start += chunkSize {
		end := start + chunkSize
		if end > len(articleIDs) {
			end = len(articleIDs)
		}
		chunk := articleIDs[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, 0, len(chunk)+2)
		args = append(args, uid, model)
		for _, id := range chunk {
			args = append(args, id)
		}
		query := fmt.Sprintf(`
SELECT ae.article_id, ae.model, ae.content_hash, ae.dimensions, ae.vector, ae.updated_at
FROM article_embeddings ae
JOIN articles a ON a.id = ae.article_id
WHERE a.user_id = ? AND ae.model = ? AND ae.article_id IN (%s)`, placeholders)
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var emb ArticleEmbedding
			var updated string
			if err := rows.Scan(&emb.ArticleID, &emb.Model, &emb.ContentHash, &emb.Dimensions, &emb.Vector, &updated); err != nil {
				rows.Close()
				return nil, err
			}
			emb.UpdatedAt, _ = time.Parse(time.RFC3339, updated)
			out[emb.ArticleID] = emb
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// GetArticleEmbeddingsByCanonicalURL loads cached embeddings for canonical URLs owned by this user matching model.
func (s *Store) GetArticleEmbeddingsByCanonicalURL(ctx context.Context, urls []string, model string) (map[string]ArticleEmbedding, error) {
	out := make(map[string]ArticleEmbedding)
	if len(urls) == 0 || strings.TrimSpace(model) == "" {
		return out, nil
	}
	uid := s.effectiveUserID()
	const chunkSize = 500
	for start := 0; start < len(urls); start += chunkSize {
		end := start + chunkSize
		if end > len(urls) {
			end = len(urls)
		}
		chunk := urls[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, 0, len(chunk)+2)
		args = append(args, uid, model)
		for _, u := range chunk {
			args = append(args, u)
		}
		query := fmt.Sprintf(`
SELECT a.canonical_url, ae.article_id, ae.model, ae.content_hash, ae.dimensions, ae.vector, ae.updated_at
FROM article_embeddings ae
JOIN articles a ON a.id = ae.article_id
WHERE a.user_id = ? AND ae.model = ? AND a.canonical_url IN (%s)`, placeholders)
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var canonicalURL string
			var emb ArticleEmbedding
			var updated string
			if err := rows.Scan(&canonicalURL, &emb.ArticleID, &emb.Model, &emb.ContentHash, &emb.Dimensions, &emb.Vector, &updated); err != nil {
				rows.Close()
				return nil, err
			}
			emb.UpdatedAt, _ = time.Parse(time.RFC3339, updated)
			out[canonicalURL] = emb
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// UpsertInterestEmbedding stores or replaces the cached embedding blob for an interest node owned by this user.
func (s *Store) UpsertInterestEmbedding(ctx context.Context, emb InterestEmbedding) error {
	if emb.InterestID <= 0 || strings.TrimSpace(emb.Model) == "" || len(emb.Vector) == 0 {
		return nil
	}
	var owned int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM interests WHERE id = ? AND user_id = ?`, emb.InterestID, s.effectiveUserID()).Scan(&owned); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrInterestNotFound
		}
		return err
	}
	nowStr := s.now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
INSERT INTO interest_embeddings (interest_id, model, text_hash, dimensions, vector, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(interest_id) DO UPDATE SET
	model = excluded.model,
	text_hash = excluded.text_hash,
	dimensions = excluded.dimensions,
	vector = excluded.vector,
	updated_at = excluded.updated_at`,
		emb.InterestID, emb.Model, emb.TextHash, emb.Dimensions, emb.Vector, nowStr,
	)
	return err
}

// ListInterestEmbeddings loads all cached interest embeddings for this user matching model.
func (s *Store) ListInterestEmbeddings(ctx context.Context, model string) (map[int64]InterestEmbedding, error) {
	out := make(map[int64]InterestEmbedding)
	if strings.TrimSpace(model) == "" {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT ie.interest_id, ie.model, ie.text_hash, ie.dimensions, ie.vector, ie.updated_at
FROM interest_embeddings ie
JOIN interests i ON i.id = ie.interest_id
WHERE i.user_id = ? AND ie.model = ?`, s.effectiveUserID(), model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var emb InterestEmbedding
		var updated string
		if err := rows.Scan(&emb.InterestID, &emb.Model, &emb.TextHash, &emb.Dimensions, &emb.Vector, &updated); err != nil {
			return nil, err
		}
		emb.UpdatedAt, _ = time.Parse(time.RFC3339, updated)
		out[emb.InterestID] = emb
	}
	return out, rows.Err()
}

// --- Editions & Stories ---

type existingEditionStory struct {
	id          int64
	clusterKey  string
	articleIDs  map[int64]struct{}
	articleURLs map[string]struct{}
}

// SaveEdition persists an edition snapshot for this user while preserving stable story IDs for unchanged
// and evolving same-day story clusters.
func (s *Store) SaveEdition(ctx context.Context, ed Edition) error {
	uid := s.effectiveUserID()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
INSERT INTO editions (user_id, edition_date, generated_at, story_count, article_count, intro_note)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(user_id, edition_date) DO UPDATE SET
	generated_at = excluded.generated_at,
	story_count = excluded.story_count,
	article_count = excluded.article_count,
	intro_note = excluded.intro_note`,
		uid, ed.Date, ed.GeneratedAt.UTC().Format(time.RFC3339), ed.StoryCount, ed.ArticleCount, ed.IntroNote,
	); err != nil {
		return err
	}

	existing, err := loadExistingEditionStoriesTx(ctx, tx, uid, ed.Date)
	if err != nil {
		return err
	}

	resolvedKeys, err := resolveIncomingClusterKeysTx(ctx, tx, uid, ed.Stories)
	if err != nil {
		return err
	}

	matchedIDs, claimedIDs := matchStoriesToExisting(ed.Stories, resolvedKeys, existing)

	if err := deleteUnclaimedStoriesTx(ctx, tx, uid, ed.Date, claimedIDs); err != nil {
		return err
	}

	now := time.Now().UTC().Format(time.RFC3339)
	for i, st := range ed.Stories {
		clusterKey := resolvedKeys[i]
		storyID := matchedIDs[i]
		promptTokens := maxInt0(st.PromptTokens)
		completionTokens := maxInt0(st.CompletionTokens)
		costUSD := sanitizeCostUSD(st.CostUSD)
		if storyID > 0 {
			if _, err := tx.ExecContext(ctx, `
UPDATE stories
SET cluster_key = ?,
    summary_input_hash = ?,
    primary_topic = ?,
    title = ?,
    brief_summary = ?,
    detailed_summary = ?,
    score = ?,
    provider = ?,
    prompt_tokens = ?,
    completion_tokens = ?,
    cost_usd = ?,
    cost_known = ?,
    is_update = ?,
    previous_edition_date = ?,
    cluster_signature = ?
WHERE id = ? AND user_id = ?`,
				clusterKey, st.SummaryInputHash, st.PrimaryTopic, st.Title, st.BriefSummary, st.DetailedSummary,
				st.Score, st.Provider, promptTokens, completionTokens, costUSD, boolToInt(st.CostKnown),
				boolToInt(st.IsUpdate), st.PreviousEditionDate, st.ClusterSignature, storyID, uid,
			); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM story_articles WHERE story_id = ?`, storyID); err != nil {
				return err
			}
		} else {
			res, err := tx.ExecContext(ctx, `
INSERT INTO stories (
	user_id, edition_date, cluster_key, summary_input_hash, primary_topic, title, brief_summary, detailed_summary,
	score, provider, prompt_tokens, completion_tokens, cost_usd, cost_known,
	is_update, previous_edition_date, cluster_signature, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				uid, ed.Date, clusterKey, st.SummaryInputHash, st.PrimaryTopic, st.Title, st.BriefSummary, st.DetailedSummary,
				st.Score, st.Provider, promptTokens, completionTokens, costUSD, boolToInt(st.CostKnown),
				boolToInt(st.IsUpdate), st.PreviousEditionDate, st.ClusterSignature, now,
			)
			if err != nil {
				return err
			}
			storyID, err = res.LastInsertId()
			if err != nil {
				return err
			}
		}

		// Record durable story signature history so same-day replacements never forget displaced stories.
		if _, err := tx.ExecContext(ctx, `
INSERT INTO published_stories (user_id, edition_date, primary_topic, title, brief_summary, cluster_signature, score, embedding, embedding_model)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(user_id, edition_date, title, cluster_signature) DO UPDATE SET
	primary_topic = excluded.primary_topic,
	brief_summary = excluded.brief_summary,
	score = MAX(published_stories.score, excluded.score),
	embedding = CASE WHEN excluded.embedding IS NOT NULL AND length(excluded.embedding) > 0 THEN excluded.embedding ELSE published_stories.embedding END,
	embedding_model = CASE WHEN excluded.embedding IS NOT NULL AND length(excluded.embedding) > 0 THEN excluded.embedding_model ELSE published_stories.embedding_model END`,
			uid, ed.Date, st.PrimaryTopic, st.Title, st.BriefSummary, st.ClusterSignature, st.Score, st.EmbeddingBlob, st.EmbeddingModel,
		); err != nil {
			return err
		}
		for _, art := range st.Articles {
			// Enforce same-user article ownership when linking articles to stories and publication history.
			if _, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO story_articles (story_id, article_id)
SELECT ?, a.id
FROM articles a
WHERE a.id = ? AND a.user_id = ?`, storyID, art.ID, uid); err != nil {
				return err
			}
			// Snapshot publication-time content_hash alongside durable article publication history.
			if _, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO published_articles (user_id, edition_date, article_id, content_hash)
SELECT ?, ?, a.id, COALESCE(NULLIF(?, ''), a.content_hash)
FROM articles a
WHERE a.id = ? AND a.user_id = ?`,
				uid, ed.Date, art.ContentHash, art.ID, uid,
			); err != nil {
				return err
			}
		}
		if err := upsertStoryFTSTx(ctx, tx, storyID); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func loadExistingEditionStoriesTx(ctx context.Context, tx *sql.Tx, userID int64, editionDate string) ([]existingEditionStory, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT id, cluster_key
FROM stories
WHERE user_id = ? AND edition_date = ?
ORDER BY id ASC`, userID, editionDate)
	if err != nil {
		return nil, err
	}
	var out []existingEditionStory
	byID := make(map[int64]int)
	for rows.Next() {
		var es existingEditionStory
		if err := rows.Scan(&es.id, &es.clusterKey); err != nil {
			rows.Close()
			return nil, err
		}
		es.articleIDs = make(map[int64]struct{})
		es.articleURLs = make(map[string]struct{})
		byID[es.id] = len(out)
		out = append(out, es)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	if len(out) == 0 {
		return nil, nil
	}

	artRows, err := tx.QueryContext(ctx, `
SELECT sa.story_id, sa.article_id, a.canonical_url
FROM story_articles sa
JOIN stories s ON s.id = sa.story_id
JOIN articles a ON a.id = sa.article_id
WHERE s.user_id = ? AND s.edition_date = ? AND a.user_id = ?`, userID, editionDate, userID)
	if err != nil {
		return nil, err
	}
	for artRows.Next() {
		var storyID, articleID int64
		var canonicalURL string
		if err := artRows.Scan(&storyID, &articleID, &canonicalURL); err != nil {
			artRows.Close()
			return nil, err
		}
		idx, ok := byID[storyID]
		if !ok {
			continue
		}
		out[idx].articleIDs[articleID] = struct{}{}
		if u := strings.TrimSpace(canonicalURL); u != "" {
			out[idx].articleURLs[u] = struct{}{}
		}
	}
	if err := artRows.Err(); err != nil {
		artRows.Close()
		return nil, err
	}
	artRows.Close()

	return out, nil
}

func resolveIncomingClusterKeysTx(ctx context.Context, tx *sql.Tx, userID int64, stories []Story) ([]string, error) {
	keys := make([]string, len(stories))
	seen := make(map[string]struct{}, len(stories))
	for i, st := range stories {
		key := strings.TrimSpace(st.ClusterKey)
		explicit := key != ""
		if !explicit {
			var err error
			key, err = deriveStoryClusterKeyTx(ctx, tx, userID, st)
			if err != nil {
				return nil, err
			}
		}
		if _, dup := seen[key]; dup {
			if explicit {
				return nil, fmt.Errorf("duplicate cluster_key %q in edition", key)
			}
			// Disambiguate synthetic fallback keys (e.g. empty-article fixtures with duplicate titles).
			for n := 2; ; n++ {
				cand := fmt.Sprintf("%s#%d", key, n)
				if _, exists := seen[cand]; !exists {
					key = cand
					break
				}
			}
		}
		seen[key] = struct{}{}
		keys[i] = key
	}
	return keys, nil
}

func deriveStoryClusterKeyTx(ctx context.Context, tx *sql.Tx, userID int64, st Story) (string, error) {
	ids := make([]string, 0, len(st.Articles))
	for _, art := range st.Articles {
		id := strings.TrimSpace(art.CanonicalURL)
		if id == "" && art.ID > 0 {
			var canonicalURL string
			err := tx.QueryRowContext(ctx, `SELECT canonical_url FROM articles WHERE id = ? AND user_id = ?`, art.ID, userID).Scan(&canonicalURL)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", err
			}
			id = strings.TrimSpace(canonicalURL)
		}
		if id == "" {
			id = strings.TrimSpace(art.OriginalURL)
		}
		if id == "" && art.ID > 0 {
			id = fmt.Sprintf("article:%d", art.ID)
		}
		if id == "" {
			id = strings.TrimSpace(art.Title)
		}
		if id != "" {
			ids = append(ids, id)
		}
	}
	if key := ClusterKeyFromURLs(ids); key != "" {
		return key, nil
	}
	sum := sha256.Sum256([]byte("title:" + strings.TrimSpace(st.Title)))
	return hex.EncodeToString(sum[:]), nil
}

func matchStoriesToExisting(incoming []Story, resolvedKeys []string, existing []existingEditionStory) ([]int64, []int64) {
	matchedIDs := make([]int64, len(incoming))
	if len(incoming) == 0 || len(existing) == 0 {
		return matchedIDs, nil
	}

	claimed := make(map[int64]bool, len(existing))
	existingByKey := make(map[string]int64, len(existing))
	for _, ex := range existing {
		if ex.clusterKey != "" {
			existingByKey[ex.clusterKey] = ex.id
		}
	}

	// Pass 1: exact (edition_date, cluster_key) match.
	for i, key := range resolvedKeys {
		if exID, ok := existingByKey[key]; ok && !claimed[exID] {
			matchedIDs[i] = exID
			claimed[exID] = true
		}
	}

	// Pass 2: match remaining incoming stories to unclaimed existing stories globally
	// via min-cost max-flow, prioritizing maximum retention of existing story IDs,
	// then maximum total article overlap, then lowest existing story ID.
	var remIn []int
	for i, st := range incoming {
		if matchedIDs[i] == 0 && len(st.Articles) > 0 {
			remIn = append(remIn, i)
		}
	}
	var remEx []int
	for j, ex := range existing {
		if !claimed[ex.id] {
			remEx = append(remEx, j)
		}
	}
	if len(remIn) > 0 && len(remEx) > 0 {
		overlaps := make([][]int, len(remIn))
		hasEdge := false
		for i, inIdx := range remIn {
			row := make([]int, len(remEx))
			for j, exIdx := range remEx {
				if ov := countArticleOverlap(incoming[inIdx].Articles, existing[exIdx]); ov > 0 {
					row[j] = ov
					hasEdge = true
				}
			}
			overlaps[i] = row
		}
		if hasEdge {
			for i, matchJ := range maxCardinalityMaxOverlapMatch(overlaps) {
				if matchJ < 0 {
					continue
				}
				exID := existing[remEx[matchJ]].id
				matchedIDs[remIn[i]] = exID
				claimed[exID] = true
			}
		}
	}

	claimedIDs := make([]int64, 0, len(claimed))
	for id := range claimed {
		claimedIDs = append(claimedIDs, id)
	}
	return matchedIDs, claimedIDs
}

type flowEdge struct {
	to   int
	rev  int
	cap  int
	cost int64
}

// maxCardinalityMaxOverlapMatch finds a 1-to-1 matching over positive entries in overlaps[i][j]
// that maximizes the number of matched pairs first, total overlap second, and prefers smaller j on ties.
// Returns slice of length len(overlaps) where result[i] is the matched column index or -1.
func maxCardinalityMaxOverlapMatch(overlaps [][]int) []int {
	n := len(overlaps)
	if n == 0 {
		return nil
	}
	m := len(overlaps[0])
	res := make([]int, n)
	for i := range res {
		res[i] = -1
	}
	if m == 0 {
		return res
	}

	src := 0
	inOffset := 1
	exOffset := 1 + n
	sink := 1 + n + m
	nodeCount := sink + 1

	graph := make([][]flowEdge, nodeCount)
	addEdge := func(from, to, capacity int, cost int64) {
		fwdIdx := len(graph[from])
		revIdx := len(graph[to])
		graph[from] = append(graph[from], flowEdge{to: to, rev: revIdx, cap: capacity, cost: cost})
		graph[to] = append(graph[to], flowEdge{to: from, rev: fwdIdx, cap: 0, cost: -cost})
	}

	// Ensure deterministic lowest-index tie-breaker sum (< m*m) can never outweigh a +1 overlap gain.
	tieScale := int64(m)*int64(m) + 1
	for i := 0; i < n; i++ {
		addEdge(src, inOffset+i, 1, 0)
		for j := 0; j < m; j++ {
			if ov := overlaps[i][j]; ov > 0 {
				cost := -int64(ov)*tieScale + int64(j)
				addEdge(inOffset+i, exOffset+j, 1, cost)
			}
		}
	}
	for j := 0; j < m; j++ {
		addEdge(exOffset+j, sink, 1, 0)
	}

	dist := make([]int64, nodeCount)
	prevNode := make([]int, nodeCount)
	prevEdge := make([]int, nodeCount)
	inQueue := make([]bool, nodeCount)

	for {
		for i := range dist {
			dist[i] = math.MaxInt64
			prevNode[i] = -1
			prevEdge[i] = -1
			inQueue[i] = false
		}
		dist[src] = 0
		queue := []int{src}
		inQueue[src] = true

		for head := 0; head < len(queue); head++ {
			u := queue[head]
			inQueue[u] = false
			for ei, e := range graph[u] {
				if e.cap <= 0 {
					continue
				}
				if nd := dist[u] + e.cost; nd < dist[e.to] {
					dist[e.to] = nd
					prevNode[e.to] = u
					prevEdge[e.to] = ei
					if !inQueue[e.to] {
						queue = append(queue, e.to)
						inQueue[e.to] = true
					}
				}
			}
		}
		if prevNode[sink] == -1 {
			break
		}

		for v := sink; v != src; v = prevNode[v] {
			u := prevNode[v]
			ei := prevEdge[v]
			graph[u][ei].cap--
			rev := graph[u][ei].rev
			graph[v][rev].cap++
		}
	}

	for i := 0; i < n; i++ {
		for _, e := range graph[inOffset+i] {
			if e.to >= exOffset && e.to < sink && e.cap == 0 {
				res[i] = e.to - exOffset
				break
			}
		}
	}
	return res
}

func countArticleOverlap(articles []Article, ex existingEditionStory) int {
	overlap := 0
	seenIDs := make(map[int64]struct{}, len(articles))
	seenURLs := make(map[string]struct{}, len(articles))
	for _, art := range articles {
		if art.ID > 0 {
			if _, dup := seenIDs[art.ID]; dup {
				continue
			}
			seenIDs[art.ID] = struct{}{}
			if _, ok := ex.articleIDs[art.ID]; ok {
				overlap++
				continue
			}
		}
		if u := strings.TrimSpace(art.CanonicalURL); u != "" {
			if _, dup := seenURLs[u]; dup {
				continue
			}
			seenURLs[u] = struct{}{}
			if _, ok := ex.articleURLs[u]; ok {
				overlap++
			}
		}
	}
	return overlap
}

func deleteUnclaimedStoriesTx(ctx context.Context, tx *sql.Tx, userID int64, editionDate string, claimedIDs []int64) error {
	if len(claimedIDs) == 0 {
		_, err := tx.ExecContext(ctx, `DELETE FROM stories WHERE user_id = ? AND edition_date = ?`, userID, editionDate)
		return err
	}
	placeholders := strings.Repeat("?,", len(claimedIDs))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, 0, 2+len(claimedIDs))
	args = append(args, userID, editionDate)
	for _, id := range claimedIDs {
		args = append(args, id)
	}
	_, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM stories WHERE user_id = ? AND edition_date = ? AND id NOT IN (%s)`, placeholders), args...)
	return err
}

func (s *Store) ListEditions(ctx context.Context, limit int) ([]Edition, error) {
	if limit <= 0 {
		limit = 30
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT edition_date, generated_at, story_count, article_count, intro_note
FROM editions
WHERE user_id = ?
ORDER BY edition_date DESC
LIMIT ?`, s.effectiveUserID(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Edition
	for rows.Next() {
		var ed Edition
		var gen string
		if err := rows.Scan(&ed.Date, &gen, &ed.StoryCount, &ed.ArticleCount, &ed.IntroNote); err != nil {
			return nil, err
		}
		ed.GeneratedAt, _ = time.Parse(time.RFC3339, gen)
		out = append(out, ed)
	}
	return out, rows.Err()
}

// GetEdition reads an edition and all its stories+articles for this user inside a consistent read transaction.
func (s *Store) GetEdition(ctx context.Context, date string) (*Edition, error) {
	uid := s.effectiveUserID()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var ed Edition
	var gen string
	err = tx.QueryRowContext(ctx, `
SELECT edition_date, generated_at, story_count, article_count, intro_note
FROM editions WHERE user_id = ? AND edition_date = ?`, uid, date).Scan(&ed.Date, &gen, &ed.StoryCount, &ed.ArticleCount, &ed.IntroNote)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ed.GeneratedAt, _ = time.Parse(time.RFC3339, gen)

	rows, err := tx.QueryContext(ctx, `
SELECT id, edition_date, cluster_key, summary_input_hash, primary_topic, title, brief_summary, detailed_summary,
       score, provider, prompt_tokens, completion_tokens, cost_usd, cost_known,
       is_update, previous_edition_date, cluster_signature, read_at, saved, created_at
FROM stories
WHERE user_id = ? AND edition_date = ?
ORDER BY score DESC, id ASC`, uid, date)
	if err != nil {
		return nil, err
	}

	for rows.Next() {
		st, err := scanStory(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		ed.Stories = append(ed.Stories, st)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	for i := range ed.Stories {
		arts, err := listArticlesForStoryTx(ctx, tx, uid, ed.Stories[i].ID)
		if err != nil {
			return nil, err
		}
		ed.Stories[i].Articles = arts
	}
	return &ed, nil
}

// GetEditionStoryIDs returns a map of cluster_key -> story ID for an edition without loading
// story bodies or linked articles, backed by the (user_id, edition_date, cluster_key) unique index.
func (s *Store) GetEditionStoryIDs(ctx context.Context, date string) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT cluster_key, id
FROM stories
WHERE user_id = ? AND edition_date = ? AND cluster_key != ''`, s.effectiveUserID(), date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]int64)
	for rows.Next() {
		var clusterKey string
		var id int64
		if err := rows.Scan(&clusterKey, &id); err != nil {
			return nil, err
		}
		out[clusterKey] = id
	}
	return out, rows.Err()
}

// ListEditionStoryStates returns lightweight topic/read/saved metadata for every story in an
// edition without loading summaries or attached articles.
func (s *Store) ListEditionStoryStates(ctx context.Context, date string) ([]StoryState, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, edition_date, primary_topic, read_at, saved
FROM stories
WHERE user_id = ? AND edition_date = ?`, s.effectiveUserID(), date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var states []StoryState
	for rows.Next() {
		var (
			st      StoryState
			readRaw sql.NullString
			saved   int
		)
		if err := rows.Scan(&st.ID, &st.EditionDate, &st.PrimaryTopic, &readRaw, &saved); err != nil {
			return nil, err
		}
		if readRaw.Valid && strings.TrimSpace(readRaw.String) != "" {
			if parsed, err := time.Parse(time.RFC3339, readRaw.String); err == nil {
				st.ReadAt = &parsed
			}
		}
		st.Saved = saved != 0
		states = append(states, st)
	}
	return states, rows.Err()
}

func (s *Store) GetLatestEdition(ctx context.Context) (*Edition, error) {
	var date string
	err := s.db.QueryRowContext(ctx, `SELECT edition_date FROM editions WHERE user_id = ? ORDER BY edition_date DESC LIMIT 1`, s.effectiveUserID()).Scan(&date)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.GetEdition(ctx, date)
}

func (s *Store) GetStory(ctx context.Context, id int64) (*Story, error) {
	uid := s.effectiveUserID()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, `
SELECT id, edition_date, cluster_key, summary_input_hash, primary_topic, title, brief_summary, detailed_summary,
       score, provider, prompt_tokens, completion_tokens, cost_usd, cost_known,
       is_update, previous_edition_date, cluster_signature, read_at, saved, created_at
FROM stories WHERE id = ? AND user_id = ?`, id, uid)
	st, err := scanStory(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	arts, err := listArticlesForStoryTx(ctx, tx, uid, st.ID)
	if err != nil {
		return nil, err
	}
	st.Articles = arts
	return &st, nil
}

// SetStoryRead marks a story owned by this user as read (recording read_at if unset) or unread (clearing read_at).
// Returns false if no story with the given ID exists for this user.
func (s *Store) SetStoryRead(ctx context.Context, id int64, read bool) (bool, error) {
	uid := s.effectiveUserID()
	var (
		res sql.Result
		err error
	)
	if read {
		nowStr := time.Now().UTC().Format(time.RFC3339)
		res, err = s.db.ExecContext(ctx, `UPDATE stories SET read_at = COALESCE(read_at, ?) WHERE id = ? AND user_id = ?`, nowStr, id, uid)
	} else {
		res, err = s.db.ExecContext(ctx, `UPDATE stories SET read_at = NULL WHERE id = ? AND user_id = ?`, id, uid)
	}
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// SetStorySaved bookmarks or unbookmarks a story owned by this user.
// Returns false if no story with the given ID exists for this user.
func (s *Store) SetStorySaved(ctx context.Context, id int64, saved bool) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE stories SET saved = ? WHERE id = ? AND user_id = ?`, boolToInt(saved), id, s.effectiveUserID())
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// SearchStories queries stories owned by this user across current and archived daily editions using SQLite FTS5
// when opts.Query is non-empty, or lists filtered (e.g. saved/topic) stories when opts.Query is empty.
func (s *Store) SearchStories(ctx context.Context, opts SearchOptions) ([]SearchResult, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	rawQuery := strings.TrimSpace(opts.Query)
	topic := strings.TrimSpace(opts.Topic)
	uid := s.effectiveUserID()

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var results []SearchResult
	if rawQuery != "" {
		ftsQuery := buildFTS5Query(rawQuery)
		if ftsQuery == "" {
			return nil, nil
		}
		var sb strings.Builder
		sb.WriteString(`
SELECT s.id, s.edition_date, s.cluster_key, s.summary_input_hash, s.primary_topic,
       s.title, s.brief_summary, s.detailed_summary, s.score, s.provider,
       s.prompt_tokens, s.completion_tokens, s.cost_usd, s.cost_known,
       s.is_update, s.previous_edition_date, s.cluster_signature, s.read_at, s.saved, s.created_at,
       bm25(stories_fts, 10.0, 5.0, 2.0, 3.0, 2.0) AS rank,
       snippet(stories_fts, -1, ?, ?, '…', 28) AS match_snippet
FROM stories_fts
JOIN stories s ON s.id = stories_fts.rowid
WHERE stories_fts MATCH ? AND s.user_id = ?`)
		args := []any{FTSSnippetStart, FTSSnippetEnd, ftsQuery, uid}
		appendTopicAndSavedFilters(&sb, &args, topic, opts.SavedOnly)
		sb.WriteString(` ORDER BY rank ASC, s.edition_date DESC, s.score DESC, s.id ASC LIMIT ?`)
		args = append(args, limit)

		rows, err := tx.QueryContext(ctx, sb.String(), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var res SearchResult
			var costKnown, isUpdate, saved int
			var readAt sql.NullString
			var created string
			if err := rows.Scan(
				&res.Story.ID, &res.Story.EditionDate, &res.Story.ClusterKey, &res.Story.SummaryInputHash, &res.Story.PrimaryTopic,
				&res.Story.Title, &res.Story.BriefSummary, &res.Story.DetailedSummary, &res.Story.Score, &res.Story.Provider,
				&res.Story.PromptTokens, &res.Story.CompletionTokens, &res.Story.CostUSD, &costKnown,
				&isUpdate, &res.Story.PreviousEditionDate, &res.Story.ClusterSignature, &readAt, &saved, &created,
				&res.Rank, &res.Snippet,
			); err != nil {
				rows.Close()
				return nil, err
			}
			hydrateStoryMeta(&res.Story, costKnown, isUpdate, readAt, saved, created)
			results = append(results, res)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	} else {
		if !opts.SavedOnly && topic == "" {
			return nil, nil
		}
		var sb strings.Builder
		sb.WriteString(`
SELECT s.id, s.edition_date, s.cluster_key, s.summary_input_hash, s.primary_topic,
       s.title, s.brief_summary, s.detailed_summary, s.score, s.provider,
       s.prompt_tokens, s.completion_tokens, s.cost_usd, s.cost_known,
       s.is_update, s.previous_edition_date, s.cluster_signature, s.read_at, s.saved, s.created_at
FROM stories s
WHERE s.user_id = ?`)
		args := []any{uid}
		appendTopicAndSavedFilters(&sb, &args, topic, opts.SavedOnly)
		sb.WriteString(` ORDER BY s.edition_date DESC, s.score DESC, s.id ASC LIMIT ?`)
		args = append(args, limit)

		rows, err := tx.QueryContext(ctx, sb.String(), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			st, err := scanStory(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			results = append(results, SearchResult{Story: st})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	if len(results) > 0 {
		storyIDs := make([]int64, len(results))
		for i := range results {
			storyIDs[i] = results[i].Story.ID
		}
		artsByStory, err := listArticlesForStoriesTx(ctx, tx, uid, storyIDs)
		if err != nil {
			return nil, err
		}
		for i := range results {
			results[i].Story.Articles = artsByStory[results[i].Story.ID]
		}
	}
	return results, nil
}

func appendTopicAndSavedFilters(sb *strings.Builder, args *[]any, topic string, savedOnly bool) {
	if topic != "" {
		low := topic + " > "
		high := topic + " >!"
		if topic == "General" {
			sb.WriteString(` AND (s.primary_topic = '' OR s.primary_topic = ? OR (s.primary_topic >= ? AND s.primary_topic < ?))`)
		} else {
			sb.WriteString(` AND (s.primary_topic = ? OR (s.primary_topic >= ? AND s.primary_topic < ?))`)
		}
		*args = append(*args, topic, low, high)
	}
	if savedOnly {
		sb.WriteString(` AND s.saved = 1`)
	}
}

// buildFTS5Query safely converts arbitrary user search input into a valid FTS5 MATCH expression.
// Balanced quoted segments become exact FTS5 phrases; unquoted words of 3+ characters become
// prefix-matched tokens while 1-2 character tokens match exactly to avoid broad false positives.
func buildFTS5Query(raw string) string {
	const maxClauses = 20
	var clauses []string

	appendWords := func(segment string, asPhrase bool) {
		words := splitAlnumWords(segment)
		if len(words) == 0 {
			return
		}
		if asPhrase {
			if len(clauses) < maxClauses {
				clauses = append(clauses, `"`+strings.Join(words, " ")+`"`)
			}
			return
		}
		for _, w := range words {
			if len(clauses) >= maxClauses {
				return
			}
			if len([]rune(w)) >= 3 {
				clauses = append(clauses, `"`+w+`"*`)
			} else {
				clauses = append(clauses, `"`+w+`"`)
			}
		}
	}

	rest := strings.TrimSpace(raw)
	for len(rest) > 0 && len(clauses) < maxClauses {
		openIdx := strings.IndexByte(rest, '"')
		if openIdx < 0 {
			appendWords(rest, false)
			break
		}
		if openIdx > 0 {
			appendWords(rest[:openIdx], false)
		}
		afterOpen := rest[openIdx+1:]
		closeIdx := strings.IndexByte(afterOpen, '"')
		if closeIdx < 0 {
			// Unclosed quote: fall back to safe token matching for remaining text.
			appendWords(afterOpen, false)
			break
		}
		appendWords(afterOpen[:closeIdx], true)
		rest = afterOpen[closeIdx+1:]
	}

	return strings.Join(clauses, " ")
}

func splitAlnumWords(s string) []string {
	var words []string
	var cur strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		words = append(words, cur.String())
	}
	return words
}

func scanStory(r scanner) (Story, error) {
	var st Story
	var costKnown, isUpdate, saved int
	var readAt sql.NullString
	var created string
	if err := r.Scan(
		&st.ID, &st.EditionDate, &st.ClusterKey, &st.SummaryInputHash, &st.PrimaryTopic, &st.Title, &st.BriefSummary, &st.DetailedSummary,
		&st.Score, &st.Provider, &st.PromptTokens, &st.CompletionTokens, &st.CostUSD, &costKnown,
		&isUpdate, &st.PreviousEditionDate, &st.ClusterSignature, &readAt, &saved, &created,
	); err != nil {
		return st, err
	}
	hydrateStoryMeta(&st, costKnown, isUpdate, readAt, saved, created)
	return st, nil
}

func hydrateStoryMeta(st *Story, costKnown, isUpdate int, readAt sql.NullString, saved int, created string) {
	st.CostKnown = costKnown != 0
	st.IsUpdate = isUpdate != 0
	st.Saved = saved != 0
	if readAt.Valid && readAt.String != "" {
		if t, err := time.Parse(time.RFC3339, readAt.String); err == nil {
			st.ReadAt = &t
		}
	}
	st.CreatedAt, _ = time.Parse(time.RFC3339, created)
}

// ListPriorPublishedArticleRefs returns article IDs and non-empty publication-time content hashes
// already published for this user in editions strictly earlier than beforeEditionDate (YYYY-MM-DD). When
// sinceEditionDate and/or publishedSince are provided, each branch is driven from its bounded
// date index via UNION so query cost scales with the lookback window rather than full history.
func (s *Store) ListPriorPublishedArticleRefs(ctx context.Context, sinceEditionDate string, publishedSince time.Time, beforeEditionDate string) (map[int64]struct{}, map[string]struct{}, error) {
	query, args := buildPriorPublishedArticleRefsQueryForUser(s.effectiveUserID(), sinceEditionDate, publishedSince, beforeEditionDate)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	ids := make(map[int64]struct{})
	hashes := make(map[string]struct{})
	for rows.Next() {
		var id int64
		var hash string
		if err := rows.Scan(&id, &hash); err != nil {
			return nil, nil, err
		}
		ids[id] = struct{}{}
		if hash != "" {
			hashes[hash] = struct{}{}
		}
	}
	return ids, hashes, rows.Err()
}

func buildPriorPublishedArticleRefsQuery(sinceEditionDate string, publishedSince time.Time, beforeEditionDate string) (string, []any) {
	return buildPriorPublishedArticleRefsQueryForUser(DefaultUserID, sinceEditionDate, publishedSince, beforeEditionDate)
}

func buildPriorPublishedArticleRefsQueryForUser(userID int64, sinceEditionDate string, publishedSince time.Time, beforeEditionDate string) (string, []any) {
	if userID <= 0 {
		userID = DefaultUserID
	}
	switch {
	case sinceEditionDate != "" && !publishedSince.IsZero():
		// Split into two index-driven branches:
		// 1) Covering range scan on idx_published_articles_date (user_id, edition_date)
		// 2) Range scan on idx_articles_published (user_id, published_at) CROSS JOIN covering index on published_articles(user_id, article_id, edition_date)
		return `
SELECT pa.article_id, pa.content_hash
FROM published_articles pa
WHERE pa.user_id = ? AND pa.edition_date >= ? AND pa.edition_date < ?
UNION
SELECT pa.article_id, pa.content_hash
FROM articles a
CROSS JOIN published_articles pa ON pa.user_id = a.user_id AND pa.article_id = a.id
WHERE a.user_id = ? AND a.published_at >= ? AND pa.edition_date < ?`,
			[]any{userID, sinceEditionDate, beforeEditionDate, userID, publishedSince.UTC().Format(time.RFC3339), beforeEditionDate}
	case sinceEditionDate != "":
		return `
SELECT DISTINCT pa.article_id, pa.content_hash
FROM published_articles pa
WHERE pa.user_id = ? AND pa.edition_date >= ? AND pa.edition_date < ?`,
			[]any{userID, sinceEditionDate, beforeEditionDate}
	case !publishedSince.IsZero():
		return `
SELECT DISTINCT pa.article_id, pa.content_hash
FROM articles a
CROSS JOIN published_articles pa ON pa.user_id = a.user_id AND pa.article_id = a.id
WHERE a.user_id = ? AND a.published_at >= ? AND pa.edition_date < ?`,
			[]any{userID, publishedSince.UTC().Format(time.RFC3339), beforeEditionDate}
	default:
		return `
SELECT DISTINCT pa.article_id, pa.content_hash
FROM published_articles pa
WHERE pa.user_id = ? AND pa.edition_date < ?`,
			[]any{userID, beforeEditionDate}
	}
}

// ListPriorStories returns durable story signatures published for this user in editions strictly earlier than
// beforeEditionDate and on or after sinceEditionDate (when non-empty), ordered newest edition first.
func (s *Store) ListPriorStories(ctx context.Context, sinceEditionDate, beforeEditionDate string) ([]PriorStoryRef, error) {
	query := `
SELECT id, edition_date, primary_topic, title, brief_summary, cluster_signature, embedding, embedding_model
FROM published_stories
WHERE user_id = ? AND edition_date < ?`
	args := []any{s.effectiveUserID(), beforeEditionDate}
	if sinceEditionDate != "" {
		query += ` AND edition_date >= ?`
		args = append(args, sinceEditionDate)
	}
	query += ` ORDER BY edition_date DESC, score DESC, id ASC`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []PriorStoryRef
	for rows.Next() {
		var ref PriorStoryRef
		if err := rows.Scan(&ref.ID, &ref.EditionDate, &ref.PrimaryTopic, &ref.Title, &ref.BriefSummary, &ref.ClusterSignature, &ref.EmbeddingBlob, &ref.EmbeddingModel); err != nil {
			return nil, err
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}

func listArticlesForStoriesTx(ctx context.Context, tx *sql.Tx, userID int64, storyIDs []int64) (map[int64][]Article, error) {
	out := make(map[int64][]Article, len(storyIDs))
	if len(storyIDs) == 0 {
		return out, nil
	}
	placeholders := strings.Repeat("?,", len(storyIDs))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, 0, len(storyIDs)+2)
	args = append(args, userID, userID)
	for _, id := range storyIDs {
		args = append(args, id)
	}
	query := fmt.Sprintf(`
SELECT sa.story_id, a.id, a.source_id, src.name, a.canonical_url, a.original_url, a.title, a.author,
       a.published_at, a.excerpt, a.full_text, a.license, a.allow_copy, a.paywall_status,
       a.content_hash, a.matched_topics_json, a.relevance_score, a.created_at
FROM story_articles sa
JOIN articles a ON a.id = sa.article_id
JOIN sources src ON src.id = a.source_id
WHERE a.user_id = ? AND src.user_id = ? AND sa.story_id IN (%s)
ORDER BY sa.story_id ASC, a.relevance_score DESC, a.published_at DESC`, placeholders)

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var storyID int64
		var a Article
		var pub, created, topicsJSON string
		var allowCopy int
		if err := rows.Scan(
			&storyID, &a.ID, &a.SourceID, &a.SourceName, &a.CanonicalURL, &a.OriginalURL, &a.Title, &a.Author,
			&pub, &a.Excerpt, &a.FullText, &a.License, &allowCopy, &a.PaywallStatus,
			&a.ContentHash, &topicsJSON, &a.RelevanceScore, &created,
		); err != nil {
			return nil, err
		}
		a.AllowCopy = allowCopy != 0
		a.PublishedAt, _ = time.Parse(time.RFC3339, pub)
		a.CreatedAt, _ = time.Parse(time.RFC3339, created)
		_ = json.Unmarshal([]byte(topicsJSON), &a.MatchedTopics)
		out[storyID] = append(out[storyID], a)
	}
	return out, rows.Err()
}

func listArticlesForStoryTx(ctx context.Context, tx *sql.Tx, userID, storyID int64) ([]Article, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT a.id, a.source_id, src.name, a.canonical_url, a.original_url, a.title, a.author,
       a.published_at, a.excerpt, a.full_text, a.license, a.allow_copy, a.paywall_status,
       a.content_hash, a.matched_topics_json, a.relevance_score, a.created_at
FROM story_articles sa
JOIN articles a ON a.id = sa.article_id
JOIN sources src ON src.id = a.source_id
WHERE a.user_id = ? AND src.user_id = ? AND sa.story_id = ?
ORDER BY a.relevance_score DESC, a.published_at DESC`, userID, userID, storyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Article
	for rows.Next() {
		a, err := scanArticle(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

type scanner interface {
	Scan(dest ...any) error
}

func scanArticle(r scanner) (Article, error) {
	var a Article
	var pub, created, topicsJSON string
	var allowCopy int
	if err := r.Scan(
		&a.ID, &a.SourceID, &a.SourceName, &a.CanonicalURL, &a.OriginalURL, &a.Title, &a.Author,
		&pub, &a.Excerpt, &a.FullText, &a.License, &allowCopy, &a.PaywallStatus,
		&a.ContentHash, &topicsJSON, &a.RelevanceScore, &created,
	); err != nil {
		return a, err
	}
	a.AllowCopy = allowCopy != 0
	a.PublishedAt, _ = time.Parse(time.RFC3339, pub)
	a.CreatedAt, _ = time.Parse(time.RFC3339, created)
	_ = json.Unmarshal([]byte(topicsJSON), &a.MatchedTopics)
	return a, nil
}

func validateHTTPURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return errors.New("URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Hostname() == "" {
		return errors.New("URL must use http or https with a valid host")
	}
	return nil
}

func marshalStringSlice(in []string) string {
	if len(in) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(in)
	return string(b)
}

// RecordAIUsage appends a single actual LLM API call to the ai_usage ledger for this user.
func (s *Store) RecordAIUsage(ctx context.Context, usage AIUsage) (int64, error) {
	op := strings.TrimSpace(usage.Operation)
	if op == "" {
		return 0, errors.New("ai usage operation is required")
	}
	prov := strings.ToLower(strings.TrimSpace(usage.Provider))
	if prov == "" {
		return 0, errors.New("ai usage provider is required")
	}
	model := strings.TrimSpace(usage.Model)
	createdAt := usage.CreatedAt
	if createdAt.IsZero() {
		createdAt = s.now().UTC()
	} else {
		createdAt = createdAt.UTC()
	}
	uid := s.effectiveUserID()
	var storyID any
	if usage.StoryID != nil && *usage.StoryID > 0 {
		var owned int
		if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM stories WHERE id = ? AND user_id = ?`, *usage.StoryID, uid).Scan(&owned); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return 0, fmt.Errorf("story %d not found for user", *usage.StoryID)
			}
			return 0, err
		}
		storyID = *usage.StoryID
	}
	res, err := s.db.ExecContext(ctx, `
INSERT INTO ai_usage (
	user_id, created_at, operation, provider, model, story_id,
	prompt_tokens, completion_tokens, cost_usd, cost_known
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		uid, createdAt.Format(time.RFC3339), op, prov, model, storyID,
		maxInt0(usage.PromptTokens), maxInt0(usage.CompletionTokens),
		sanitizeCostUSD(usage.CostUSD), boolToInt(usage.CostKnown),
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListAIUsage returns append-only ai_usage rows for this user matching opts ordered newest first.
func (s *Store) ListAIUsage(ctx context.Context, opts AIUsageListOptions) ([]AIUsage, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > 10000 {
		limit = 10000
	}

	var sb strings.Builder
	sb.WriteString(`
SELECT id, created_at, operation, provider, model, story_id,
       prompt_tokens, completion_tokens, cost_usd, cost_known
FROM ai_usage
WHERE user_id = ?`)
	args := []any{s.effectiveUserID()}
	if !opts.Since.IsZero() {
		sb.WriteString(` AND created_at >= ?`)
		args = append(args, opts.Since.UTC().Format(time.RFC3339))
	}
	if !opts.Until.IsZero() {
		sb.WriteString(` AND created_at < ?`)
		args = append(args, opts.Until.UTC().Format(time.RFC3339))
	}
	if op := strings.TrimSpace(opts.Operation); op != "" {
		sb.WriteString(` AND operation = ?`)
		args = append(args, op)
	}
	if prov := strings.ToLower(strings.TrimSpace(opts.Provider)); prov != "" {
		sb.WriteString(` AND provider = ?`)
		args = append(args, prov)
	}
	if opts.StoryID != nil {
		sb.WriteString(` AND story_id = ?`)
		args = append(args, *opts.StoryID)
	}
	sb.WriteString(` ORDER BY created_at DESC, id DESC LIMIT ?`)
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []AIUsage
	for rows.Next() {
		var u AIUsage
		var created string
		var storyID sql.NullInt64
		var costKnown int
		if err := rows.Scan(
			&u.ID, &created, &u.Operation, &u.Provider, &u.Model, &storyID,
			&u.PromptTokens, &u.CompletionTokens, &u.CostUSD, &costKnown,
		); err != nil {
			return nil, err
		}
		u.CreatedAt, _ = time.Parse(time.RFC3339, created)
		if storyID.Valid {
			id := storyID.Int64
			u.StoryID = &id
		}
		u.CostKnown = costKnown != 0
		out = append(out, u)
	}
	return out, rows.Err()
}

// GetAIUsageSummary aggregates actual LLM API usage for this user over the half-open UTC range [start, end).
// Either bound may be zero to leave that side unbounded. Results include overall totals plus a
// deterministic breakdown grouped by (operation, provider, model).
func (s *Store) GetAIUsageSummary(ctx context.Context, start, end time.Time) (AIUsageSummary, error) {
	if !start.IsZero() && !end.IsZero() && !start.Before(end) {
		return AIUsageSummary{}, nil
	}

	var sb strings.Builder
	sb.WriteString(`
SELECT operation,
       provider,
       model,
       COUNT(*) AS call_count,
       COALESCE(SUM(prompt_tokens), 0) AS prompt_tokens,
       COALESCE(SUM(completion_tokens), 0) AS completion_tokens,
       COALESCE(SUM(CASE WHEN cost_known != 0 THEN cost_usd ELSE 0 END), 0) AS cost_usd,
       COALESCE(SUM(CASE WHEN cost_known = 0 THEN 1 ELSE 0 END), 0) AS unknown_cost_calls
FROM ai_usage
WHERE user_id = ?`)
	args := []any{s.effectiveUserID()}
	if !start.IsZero() {
		sb.WriteString(` AND created_at >= ?`)
		args = append(args, ceilSecondUTC(start).Format(time.RFC3339))
	}
	if !end.IsZero() {
		sb.WriteString(` AND created_at < ?`)
		args = append(args, ceilSecondUTC(end).Format(time.RFC3339))
	}
	sb.WriteString(`
GROUP BY operation, provider, model
ORDER BY cost_usd DESC, call_count DESC, operation ASC, provider ASC, model ASC`)

	rows, err := s.db.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return AIUsageSummary{}, err
	}
	defer rows.Close()

	var summary AIUsageSummary
	for rows.Next() {
		var b AIUsageBreakdown
		if err := rows.Scan(
			&b.Operation,
			&b.Provider,
			&b.Model,
			&b.CallCount,
			&b.PromptTokens,
			&b.CompletionTokens,
			&b.CostUSD,
			&b.UnknownCostCalls,
		); err != nil {
			return AIUsageSummary{}, err
		}
		b.CostUSD = sanitizeCostUSD(b.CostUSD)
		summary.CallCount += b.CallCount
		summary.PromptTokens += b.PromptTokens
		summary.CompletionTokens += b.CompletionTokens
		summary.CostUSD += b.CostUSD
		summary.UnknownCostCalls += b.UnknownCostCalls
		summary.Breakdown = append(summary.Breakdown, b)
	}
	if err := rows.Err(); err != nil {
		return AIUsageSummary{}, err
	}
	return summary, nil
}

// ceilSecondUTC rounds t up to the next whole second in UTC when t has sub-second nanoseconds.
// Because ai_usage.created_at is stored at whole-second RFC3339 precision, ceiling both bounds
// keeps half-open [start, end) filtering exact for sub-second timestamps.
func ceilSecondUTC(t time.Time) time.Time {
	u := t.UTC()
	if u.Nanosecond() > 0 {
		return u.Truncate(time.Second).Add(time.Second)
	}
	return u
}

func maxInt0(v int) int {
	if v < 0 {
		return 0
	}
	return v
}

func sanitizeCostUSD(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
