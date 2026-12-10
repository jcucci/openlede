package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jcucci/openlede/internal/config"
)

const (
	// DriverSQLite is the default, zero-ops local storage backend.
	DriverSQLite = "sqlite"

	// DefaultUserID is the deterministic sentinel user ID for single-user deployments
	// and upgraded legacy SQLite databases.
	DefaultUserID int64 = 1
	// DefaultUserSubject is the deterministic external_subject for the local sentinel user.
	DefaultUserSubject = "local"

	// UserRoleAdmin identifies an instance administrator.
	UserRoleAdmin = "admin"
	// UserRoleMember identifies a standard household/family reader.
	UserRoleMember = "member"
)

// ErrUnsupportedDriver is returned by OpenFromConfig when storage.driver names a backend
// that is not supported or not yet enabled in this build.
var ErrUnsupportedDriver = errors.New("unsupported storage driver")

// UserRepository manages user accounts, local credentials, and account lifecycle metadata across tenants.
type UserRepository interface {
	GetUser(ctx context.Context, id int64) (*User, error)
	GetUserBySubject(ctx context.Context, externalSubject string) (*User, error)
	GetUserAuthBySubject(ctx context.Context, externalSubject string) (*User, string, error)
	ListUsers(ctx context.Context, onlyEnabled bool) ([]User, error)
	CreateUser(ctx context.Context, user User) (int64, error)
	CreateUserWithPassword(ctx context.Context, user User, passwordHash string) (int64, error)
	UpdateUser(ctx context.Context, user User) error
	SetUserEnabled(ctx context.Context, id int64, enabled bool) (bool, error)
	SetUserPasswordHash(ctx context.Context, id int64, passwordHash string) error
	CountPasswordUsers(ctx context.Context) (int, error)
	BootstrapLocalAdmin(ctx context.Context, user User, passwordHash string) (int64, error)
	TouchUserLastSeen(ctx context.Context, id int64, when time.Time) error
}

// SessionRepository manages opaque authenticated sessions stored strictly as SHA-256 token hashes.
type SessionRepository interface {
	CreateSession(ctx context.Context, session Session) (int64, error)
	GetSessionByTokenHash(ctx context.Context, tokenHash string) (*Session, error)
	TouchSession(ctx context.Context, tokenHash string, lastSeenAt time.Time) error
	DeleteSession(ctx context.Context, tokenHash string) error
	DeleteUserSessions(ctx context.Context, userID int64) error
	DeleteExpiredSessions(ctx context.Context, now time.Time) (int64, error)
}

// SourceRepository manages configured news feeds and their fetch health/backoff metadata.
type SourceRepository interface {
	GetSource(ctx context.Context, id int64) (*Source, error)
	ListSources(ctx context.Context, onlyEnabled bool) ([]Source, error)
	AddSource(ctx context.Context, src Source) (int64, error)
	ImportSources(ctx context.Context, sources []Source) (ImportSourcesResult, error)
	SetSourceEnabled(ctx context.Context, id int64, enabled bool) error
	DeleteSource(ctx context.Context, id int64) error
	MarkSourceFetched(ctx context.Context, id int64, when time.Time) error
	RecordSourceFetchSuccess(ctx context.Context, id int64, when time.Time, etag, lastModified string) error
	RecordSourceFetchError(ctx context.Context, id int64, when time.Time, errMsg string) (int, time.Time, error)
	ResetSourceBackoff(ctx context.Context, id int64) error
}

// InterestRepository manages the hierarchical topic tree used to score and group articles.
type InterestRepository interface {
	HasInterests(ctx context.Context) (bool, error)
	ListInterestsFlat(ctx context.Context, onlyEnabled bool) ([]Interest, error)
	ListInterestTree(ctx context.Context, onlyEnabled bool) ([]Interest, error)
	AddInterest(ctx context.Context, parentID *int64, name string, keywords, exclude []string, weight float64, maxStories int) (int64, error)
	UpdateInterest(ctx context.Context, id int64, name string, keywords, exclude []string, weight float64, maxStories int) error
	SetInterestEnabled(ctx context.Context, id int64, enabled bool) (bool, error)
	DeleteInterest(ctx context.Context, id int64) error
}

// ArticleRepository manages ingested articles, paywall verdicts, topic scores, and retention pruning.
type ArticleRepository interface {
	UpsertArticle(ctx context.Context, a Article) (int64, error)
	MarkArticlePaywalled(ctx context.Context, canonicalURL string) error
	UpdateArticleTopics(ctx context.Context, id int64, matchedTopics []string, score float64) error
	ListRecentFreeArticles(ctx context.Context, since time.Time, minScore float64) ([]Article, error)
	PruneOldArticles(ctx context.Context, olderThan time.Time) (int64, error)
}

// BlockedDomainRepository manages custom paywall-blocked domains persisted at runtime.
type BlockedDomainRepository interface {
	ListBlockedDomains(ctx context.Context) ([]BlockedDomain, error)
	HasBlockedDomain(ctx context.Context, rawDomain string) (bool, error)
	BlockDomainAndMarkArticlesPaywalled(ctx context.Context, rawDomain string) (string, bool, int64, error)
	RemoveBlockedDomain(ctx context.Context, rawDomain string) (bool, error)
}

// EmbeddingRepository caches dense vector embeddings for articles and interest nodes.
type EmbeddingRepository interface {
	UpsertArticleEmbedding(ctx context.Context, emb ArticleEmbedding) error
	GetArticleEmbeddings(ctx context.Context, articleIDs []int64, model string) (map[int64]ArticleEmbedding, error)
	GetArticleEmbeddingsByCanonicalURL(ctx context.Context, urls []string, model string) (map[string]ArticleEmbedding, error)
	UpsertInterestEmbedding(ctx context.Context, emb InterestEmbedding) error
	ListInterestEmbeddings(ctx context.Context, model string) (map[int64]InterestEmbedding, error)
}

// EditionRepository manages daily editions, clustered stories, read/saved state, archive search,
// and cross-day deduplication history.
type EditionRepository interface {
	SaveEdition(ctx context.Context, ed Edition) error
	ListEditions(ctx context.Context, limit int) ([]Edition, error)
	GetEdition(ctx context.Context, date string) (*Edition, error)
	GetEditionStoryIDs(ctx context.Context, date string) (map[string]int64, error)
	ListEditionStoryStates(ctx context.Context, date string) ([]StoryState, error)
	GetLatestEdition(ctx context.Context) (*Edition, error)
	GetStory(ctx context.Context, id int64) (*Story, error)
	SetStoryRead(ctx context.Context, id int64, read bool) (bool, error)
	SetStorySaved(ctx context.Context, id int64, saved bool) (bool, error)
	SearchStories(ctx context.Context, opts SearchOptions) ([]SearchResult, error)
	ListPriorPublishedArticleRefs(ctx context.Context, sinceEditionDate string, publishedSince time.Time, beforeEditionDate string) (map[int64]struct{}, map[string]struct{}, error)
	ListPriorStories(ctx context.Context, sinceEditionDate, beforeEditionDate string) ([]PriorStoryRef, error)
}

// AIUsageRepository manages the append-only ledger of actual LLM API calls.
type AIUsageRepository interface {
	RecordAIUsage(ctx context.Context, usage AIUsage) (int64, error)
	ListAIUsage(ctx context.Context, opts AIUsageListOptions) ([]AIUsage, error)
	GetAIUsageSummary(ctx context.Context, start, end time.Time) (AIUsageSummary, error)
}

// RuntimeRepository manages config seeding/syncing, scheduler telemetry, onboarding state,
// and cross-process refresh coordination scoped to the active tenant user.
type RuntimeRepository interface {
	SeedFromConfig(ctx context.Context, cfg *config.Config) error
	SyncFromConfig(ctx context.Context, cfg *config.Config) error
	SetSchedulerState(ctx context.Context, state SchedulerState) error
	ClearSchedulerState(ctx context.Context) error
	GetSchedulerState(ctx context.Context) (*SchedulerState, error)
	SetLastRunStats(ctx context.Context, stats LastRunStats) error
	GetLastRunStats(ctx context.Context) (*LastRunStats, error)
	SetAIConfig(ctx context.Context, cfg AIRunStatus) error
	GetRefreshRequest(ctx context.Context) (*RefreshRequest, error)
	GetRuntimeStatus(ctx context.Context) (RuntimeStatus, error)
	RequestRefresh(ctx context.Context) (RefreshRequest, bool, error)
	ClaimRefreshRequest(ctx context.Context) (bool, error)
	MarkRefreshRunning(ctx context.Context) error
	ClearRunningRefresh(ctx context.Context) error
	GetOnboardingSkipped(ctx context.Context) (bool, error)
	SetOnboardingSkipped(ctx context.Context, skipped bool) error
	GetHideRead(ctx context.Context) (bool, error)
	SetHideRead(ctx context.Context, hide bool) error
}

// Repository is the storage abstraction used by the ingestion pipeline, web server, and CLI.
// SQLite (*Store) is the zero-ops default implementation; alternative backends (such as Postgres)
// implement this interface without coupling higher layers to SQLite.
type Repository interface {
	io.Closer
	// ForUser returns a tenant-scoped Repository handle bound to userID (defaulting to
	// DefaultUserID when userID <= 0). Calling Close() on a derived handle is a no-op.
	ForUser(userID int64) Repository
	// UserID returns the tenant user ID bound to this repository handle.
	UserID() int64
	UserRepository
	SessionRepository
	SourceRepository
	InterestRepository
	ArticleRepository
	BlockedDomainRepository
	EmbeddingRepository
	EditionRepository
	AIUsageRepository
	RuntimeRepository
}

// Ensure the SQLite *Store satisfies Repository at compile time.
var _ Repository = (*Store)(nil)

// OpenFromConfig opens the storage backend selected by cfg, defaulting to zero-ops SQLite
// when cfg.Driver is empty or "sqlite".
func OpenFromConfig(cfg config.StorageConfig) (Repository, error) {
	driver := strings.ToLower(strings.TrimSpace(cfg.Driver))
	switch driver {
	case "", DriverSQLite:
		path := strings.TrimSpace(cfg.SQLitePath)
		if path == "" {
			path = config.Default().Storage.SQLitePath
		}
		return Open(path)
	case "postgres", "postgresql":
		return nil, fmt.Errorf("%w %q: Postgres backend is planned (see docs/adr/0001-multi-user-and-postgres-storage.md); use driver \"sqlite\" (default)", ErrUnsupportedDriver, driver)
	default:
		return nil, fmt.Errorf("%w %q (supported: %q)", ErrUnsupportedDriver, driver, DriverSQLite)
	}
}
