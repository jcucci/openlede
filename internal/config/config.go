package config

import (
	"fmt"
	"log"
	"math"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

// Config holds all runtime settings for openlede.
type Config struct {
	Server     ServerConfig     `yaml:"server"`
	Storage    StorageConfig    `yaml:"storage"`
	Auth       AuthConfig       `yaml:"auth"`
	Schedule   ScheduleConfig   `yaml:"schedule"`
	Ingest     IngestConfig     `yaml:"ingest"`
	Paywall    PaywallConfig    `yaml:"paywall"`
	Summarizer SummarizerConfig `yaml:"summarizer"`
	Embeddings EmbeddingsConfig `yaml:"embeddings"`
	Edition    EditionConfig    `yaml:"edition"`
	Sources    []SourceConfig   `yaml:"sources"`
	Interests  []InterestConfig `yaml:"interests"`
}

const (
	// AuthModeLocal enables built-in family authentication with Argon2id passwords and DB sessions (default).
	AuthModeLocal = "local"
	// AuthModeProxy trusts identity headers from explicit auth.trusted_proxies CIDRs.
	AuthModeProxy = "proxy"
	// AuthModeNone disables authentication and binds all requests to DefaultUserID = 1 (explicit opt-out).
	AuthModeNone = "none"

	// DefaultSessionTTL is the default lifetime for local login sessions (30 days).
	DefaultSessionTTL = "720h"
)

// AuthConfig controls authentication. Mode defaults to "local" (built-in family accounts with
// first-run /setup), or can be set to "proxy" (trusted reverse-proxy SSO) or "none" (explicit opt-out).
type AuthConfig struct {
	// Mode selects authentication mode: "local" (default), "proxy", or "none".
	Mode string `yaml:"mode"`
	// SessionTTL controls session lifetime for local auth (default "720h" / 30 days).
	SessionTTL string `yaml:"session_ttl,omitempty"`
	// TrustedProxies lists proxy CIDR ranges (e.g. "127.0.0.1/32", "172.16.0.0/12") trusted for
	// proxy auth headers and X-Forwarded-Proto / X-Forwarded-For. Required when Mode == "proxy".
	TrustedProxies StringList `yaml:"trusted_proxies,omitempty"`
	// ProxyHeaders configures the identity header names read in proxy mode.
	ProxyHeaders ProxyHeadersConfig `yaml:"proxy_headers,omitempty"`
}

// ProxyHeadersConfig customizes identity HTTP headers read when auth.mode == "proxy".
// Defaults strictly to Remote-User, Remote-Email, and Remote-Name (no cross-family fallback).
// For Tailscale Serve, explicitly set user: "Tailscale-User-Login" and name: "Tailscale-User-Name".
type ProxyHeadersConfig struct {
	User  string `yaml:"user,omitempty"`
	Email string `yaml:"email,omitempty"`
	Name  string `yaml:"name,omitempty"`
}

// Validate checks auth configuration and fails closed on unknown modes, malformed session TTLs,
// invalid proxy CIDRs, or proxy mode without trusted_proxies.
func (a AuthConfig) Validate() error {
	mode := strings.ToLower(strings.TrimSpace(a.Mode))
	switch mode {
	case "", AuthModeNone, AuthModeLocal, AuthModeProxy:
	default:
		return fmt.Errorf("invalid auth.mode %q (supported: %q, %q, %q)", a.Mode, AuthModeNone, AuthModeLocal, AuthModeProxy)
	}

	if ttl := strings.TrimSpace(a.SessionTTL); ttl != "" {
		d, err := time.ParseDuration(ttl)
		if err != nil {
			return fmt.Errorf("invalid auth.session_ttl %q: %w", a.SessionTTL, err)
		}
		if d <= 0 {
			return fmt.Errorf("invalid auth.session_ttl %q: must be positive", a.SessionTTL)
		}
	}

	for _, raw := range a.TrustedProxies {
		cidr := strings.TrimSpace(raw)
		if cidr == "" {
			return fmt.Errorf("invalid auth.trusted_proxies: empty CIDR entry")
		}
		if _, err := netip.ParsePrefix(cidr); err != nil {
			return fmt.Errorf("invalid auth.trusted_proxies CIDR %q (use CIDR notation like \"127.0.0.1/32\"): %w", cidr, err)
		}
	}

	if mode == AuthModeProxy && len(a.TrustedProxies) == 0 {
		return fmt.Errorf("auth.trusted_proxies is required when auth.mode is %q (fail closed)", AuthModeProxy)
	}
	return nil
}

// SessionDuration returns the configured session lifetime, defaulting to 720h (30 days).
func (a AuthConfig) SessionDuration() time.Duration {
	if ttl := strings.TrimSpace(a.SessionTTL); ttl != "" {
		if d, err := time.ParseDuration(ttl); err == nil && d > 0 {
			return d
		}
	}
	return 720 * time.Hour
}

type ServerConfig struct {
	Addr  string `yaml:"addr"`
	Title string `yaml:"title"`
}

type StorageConfig struct {
	// Driver selects the storage backend ("sqlite" by default; empty defaults to "sqlite").
	Driver     string `yaml:"driver,omitempty"`
	SQLitePath string `yaml:"sqlite_path"`
}

// StringList supports YAML values written either as a sequence (["06:30", "18:00"])
// or as a single comma-separated string ("06:30,18:00").
type StringList []string

func (s *StringList) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case 0:
		*s = nil
		return nil
	case yaml.ScalarNode:
		if value.Tag == "!!null" {
			*s = nil
			return nil
		}
		var raw string
		if err := value.Decode(&raw); err != nil {
			return err
		}
		*s = parseCSVList(raw)
		return nil
	case yaml.SequenceNode:
		var items []string
		if err := value.Decode(&items); err != nil {
			return err
		}
		var out []string
		for _, item := range items {
			out = append(out, parseCSVList(item)...)
		}
		*s = out
		return nil
	default:
		return fmt.Errorf("expected string or list of strings, got YAML kind %d", value.Kind)
	}
}

func parseCSVList(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(trimmed, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		// Retain non-empty punctuation-only input (e.g. ",,") so downstream validation
		// reports an error instead of silently falling back to interval mode.
		return []string{trimmed}
	}
	return out
}

type ScheduleConfig struct {
	// RunAt schedules daily wall-clock runs in HH:MM 24-hour local time (honoring TZ).
	// Accepts either a YAML list (["06:30", "18:00"]) or comma-separated string ("06:30,18:00").
	// When non-empty, RunAt takes precedence over Interval.
	RunAt StringList `yaml:"run_at"`
	// Interval between ingestion runs in daemon/run mode when RunAt is unset (e.g. "6h", "24h").
	Interval string `yaml:"interval"`
	// RunImmediately triggers an ingestion pass right when daemon/run starts.
	RunImmediately bool `yaml:"run_immediately"`
	// MaxConcurrentUsers bounds concurrent per-user pipeline runs when multiple enabled users exist (default 4).
	MaxConcurrentUsers int `yaml:"max_concurrent_users,omitempty"`
}

type IngestConfig struct {
	UserAgent          string `yaml:"user_agent"`
	TimeoutSeconds     int    `yaml:"timeout_seconds"`
	MaxItemsPerFeed    int    `yaml:"max_items_per_feed"`
	MaxArticleAgeHours int    `yaml:"max_article_age_hours"`
	FetchArticlePages  bool   `yaml:"fetch_article_pages"`
	Concurrency        int    `yaml:"concurrency"`
}

type PaywallConfig struct {
	// BlockedDomains overrides the default paywall domain blocklist when set.
	BlockedDomains []string `yaml:"blocked_domains"`
	// ExtraBlockedDomains appends additional domains without replacing BlockedDomains.
	ExtraBlockedDomains []string `yaml:"extra_blocked_domains"`
	// AllowedCopyLicenses lists licenses that permit caching full article text locally.
	AllowedCopyLicenses []string `yaml:"allowed_copy_licenses"`
}

const (
	DetailLevelConcise       = "concise"
	DetailLevelStandard      = "standard"
	DetailLevelComprehensive = "comprehensive"
)

// ParseDetailLevel normalizes a summarizer detail_level value to one of
// "concise", "standard", or "comprehensive". It returns ok=false when a
// non-empty input is unrecognized (defaulting the returned value to "standard").
func ParseDetailLevel(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case DetailLevelConcise:
		return DetailLevelConcise, true
	case DetailLevelStandard, "":
		return DetailLevelStandard, true
	case DetailLevelComprehensive:
		return DetailLevelComprehensive, true
	default:
		return DetailLevelStandard, false
	}
}

// NormalizeDetailLevel normalizes a summarizer detail_level value to one of
// "concise", "standard", or "comprehensive", defaulting to "standard".
func NormalizeDetailLevel(raw string) string {
	lvl, _ := ParseDetailLevel(raw)
	return lvl
}

// ModelPricing specifies token pricing in USD per 1,000,000 tokens.
type ModelPricing struct {
	InputPer1M  float64 `yaml:"input_per_1m"`
	OutputPer1M float64 `yaml:"output_per_1m"`
}

type SummarizerConfig struct {
	// Provider: "extractive", "ollama", "openai", "gemini", or "anthropic".
	Provider        string `yaml:"provider"`
	FallbackToLocal bool   `yaml:"fallback_to_local"`
	// DetailLevel controls summary verbosity: "concise", "standard" (default), or "comprehensive".
	DetailLevel string `yaml:"detail_level"`
	// Endpoint and Model default per provider inside summarize.New() when empty.
	Endpoint       string `yaml:"endpoint"`
	Model          string `yaml:"model"`
	APIKeyEnv      string `yaml:"api_key_env"`
	TimeoutSeconds int    `yaml:"timeout_seconds"`
	// Pricing overrides built-in USD-per-1M-token rates by "provider:model" or "model" key.
	Pricing map[string]ModelPricing `yaml:"pricing,omitempty"`
}

type EmbeddingsConfig struct {
	// Enabled turns on optional embedding-based semantic deduplication and topic matching.
	// Disabled by default so zero-LLM offline mode remains unchanged.
	Enabled bool `yaml:"enabled"`
	// Provider: "ollama" (/api/embed) or "openai" (OpenAI-compatible /v1/embeddings).
	Provider string `yaml:"provider"`
	// Endpoint and Model default per provider inside embed.New() when empty.
	Endpoint       string `yaml:"endpoint"`
	Model          string `yaml:"model"`
	APIKeyEnv      string `yaml:"api_key_env"`
	TimeoutSeconds int    `yaml:"timeout_seconds"`
	// DedupThreshold is the minimum cosine similarity (0, 1] to cluster two articles as the same story.
	DedupThreshold float64 `yaml:"dedup_threshold"`
	// TopicThreshold is the minimum cosine similarity (0, 1] for semantic interest matching.
	TopicThreshold float64 `yaml:"topic_threshold"`
}

type AIRankingConfig struct {
	// Enabled turns on optional LLM editorial grading of candidate story clusters per interest
	// before trimming to per-interest caps and running detailed summarization.
	// Disabled by default so offline/zero-LLM mode remains unchanged.
	Enabled bool `yaml:"enabled"`
	// Optional provider/endpoint/model/api_key_env/timeout_seconds overrides.
	// When empty (or <= 0 for timeout_seconds), they default to summarizer.* settings.
	Provider       string `yaml:"provider"`
	Endpoint       string `yaml:"endpoint"`
	Model          string `yaml:"model"`
	APIKeyEnv      string `yaml:"api_key_env"`
	TimeoutSeconds int    `yaml:"timeout_seconds"`
	// MaxCandidatesPerInterest bounds how many top candidate clusters per interest are sent
	// to the AI ranker in a single batch call (default 20).
	MaxCandidatesPerInterest int `yaml:"max_candidates_per_interest"`
}

type EditionConfig struct {
	MaxStoriesPerDay      int             `yaml:"max_stories_per_day"`
	MaxStoriesPerInterest int             `yaml:"max_stories_per_interest"`
	MinRelevanceScore     float64         `yaml:"min_relevance_score"`
	DedupSimilarity       float64         `yaml:"dedup_similarity"`
	IncludeGeneralMatch   bool            `yaml:"include_general_match"`
	CrossDayLookbackDays  int             `yaml:"cross_day_lookback_days"`
	MinUpdateArticles     int             `yaml:"min_update_articles"`
	AIRanking             AIRankingConfig `yaml:"ai_ranking"`
}

type SourceConfig struct {
	Name          string `yaml:"name"`
	URL           string `yaml:"url"`
	Kind          string `yaml:"kind"` // auto (rss/atom/jsonfeed), reddit, lemmy, github-releases, mastodon, bluesky
	License       string `yaml:"license"`
	AllowFullCopy bool   `yaml:"allow_full_copy"`
	Enabled       *bool  `yaml:"enabled,omitempty"`
}

// InterestConfig represents a node in a general-to-specific interest hierarchy.
// Example: Sports -> Rugby -> NZ All Blacks.
type InterestConfig struct {
	Name       string           `yaml:"name"`
	Slug       string           `yaml:"slug,omitempty"`
	Keywords   []string         `yaml:"keywords"`
	Exclude    []string         `yaml:"exclude,omitempty"`
	Weight     float64          `yaml:"weight,omitempty"`
	MaxStories int              `yaml:"max_stories,omitempty"`
	Children   []InterestConfig `yaml:"children,omitempty"`
}

// Default returns a ready-to-use configuration with conservative, open defaults.
func Default() *Config {
	return &Config{
		Server: ServerConfig{
			Addr:  "127.0.0.1:8080",
			Title: "OpenLede Daily",
		},
		Storage: StorageConfig{
			Driver:     "sqlite",
			SQLitePath: "data/openlede.db",
		},
		Auth: AuthConfig{
			Mode:       AuthModeLocal,
			SessionTTL: DefaultSessionTTL,
		},
		Schedule: ScheduleConfig{
			Interval:           "6h",
			RunImmediately:     true,
			MaxConcurrentUsers: 4,
		},
		Ingest: IngestConfig{
			UserAgent:          "OpenLede/0.1 (+https://github.com/jcucci/openlede; personal news aggregator)",
			TimeoutSeconds:     15,
			MaxItemsPerFeed:    30,
			MaxArticleAgeHours: 48,
			FetchArticlePages:  true,
			Concurrency:        4,
		},
		Paywall: PaywallConfig{
			BlockedDomains: []string{
				"wsj.com",
				"ft.com",
				"nytimes.com",
				"economist.com",
				"bloomberg.com",
				"washingtonpost.com",
				"thetimes.co.uk",
				"telegraph.co.uk",
				"theathletic.com",
				"barrons.com",
				"businessinsider.com",
				"newyorker.com",
				"theatlantic.com",
				"wired.com",
			},
			AllowedCopyLicenses: []string{
				"CC-BY-4.0",
				"CC-BY-3.0",
				"CC-BY-2.5",
				"CC-BY-SA-4.0",
				"CC-BY-SA-3.0",
				"CC-BY-ND-4.0",
				"CC0-1.0",
				"PUBLIC-DOMAIN",
				"MIT",
				"APACHE-2.0",
			},
		},
		Summarizer: SummarizerConfig{
			Provider:        "extractive",
			FallbackToLocal: true,
			DetailLevel:     DetailLevelStandard,
			APIKeyEnv:       "OPENLEDE_AI_API_KEY",
			TimeoutSeconds:  45,
		},
		Embeddings: EmbeddingsConfig{
			Enabled:        false,
			APIKeyEnv:      "OPENLEDE_EMBED_API_KEY",
			TimeoutSeconds: 30,
			DedupThreshold: 0.82,
			TopicThreshold: 0.62,
		},
		Edition: EditionConfig{
			MaxStoriesPerDay:      25,
			MaxStoriesPerInterest: 0,
			MinRelevanceScore:     1.0,
			DedupSimilarity:       0.38,
			IncludeGeneralMatch:   false,
			CrossDayLookbackDays:  7,
			MinUpdateArticles:     2,
			AIRanking: AIRankingConfig{
				Enabled:                  false,
				MaxCandidatesPerInterest: 20,
			},
		},
	}
}

// Load reads a YAML config file, merging it over Default(), and always applies
// environment overrides and normalization (even when path == "").
func Load(path string) (*Config, error) {
	cfg := Default()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config %q: %w", path, err)
		}
		if err := yaml.Unmarshal(raw, cfg); err != nil {
			return nil, fmt.Errorf("parse config %q: %w", path, err)
		}
	}

	applyEnvOverrides(cfg)
	normalizeConfig(cfg)
	if err := cfg.Auth.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// EffectiveBlockedDomains combines BlockedDomains and ExtraBlockedDomains.
func (p PaywallConfig) EffectiveBlockedDomains() []string {
	out := make([]string, 0, len(p.BlockedDomains)+len(p.ExtraBlockedDomains))
	out = append(out, p.BlockedDomains...)
	out = append(out, p.ExtraBlockedDomains...)
	return out
}

func applyEnvOverrides(cfg *Config) {
	if v := os.Getenv("OPENLEDE_ADDR"); v != "" {
		cfg.Server.Addr = v
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_TITLE")); v != "" {
		cfg.Server.Title = v
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_STORAGE_DRIVER")); v != "" {
		cfg.Storage.Driver = v
	}
	if v := os.Getenv("OPENLEDE_DB"); v != "" {
		cfg.Storage.SQLitePath = v
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_AUTH_MODE")); v != "" {
		cfg.Auth.Mode = v
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_AUTH_SESSION_TTL")); v != "" {
		cfg.Auth.SessionTTL = v
	}
	if parsed := parseCSVList(os.Getenv("OPENLEDE_AUTH_TRUSTED_PROXIES")); len(parsed) > 0 {
		cfg.Auth.TrustedProxies = parsed
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_AUTH_PROXY_USER_HEADER")); v != "" {
		cfg.Auth.ProxyHeaders.User = v
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_AUTH_PROXY_EMAIL_HEADER")); v != "" {
		cfg.Auth.ProxyHeaders.Email = v
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_AUTH_PROXY_NAME_HEADER")); v != "" {
		cfg.Auth.ProxyHeaders.Name = v
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_INTERVAL")); v != "" {
		cfg.Schedule.Interval = v
	}
	if parsed := parseCSVList(os.Getenv("OPENLEDE_RUN_AT")); len(parsed) > 0 {
		cfg.Schedule.RunAt = parsed
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_MAX_CONCURRENT_USERS")); v != "" {
		n, err := strconv.Atoi(v)
		if err == nil && n > 0 {
			cfg.Schedule.MaxConcurrentUsers = n
		} else {
			log.Printf("warning: invalid OPENLEDE_MAX_CONCURRENT_USERS %q (must be integer > 0); ignoring", v)
		}
	}
	if v := os.Getenv("OPENLEDE_AI_PROVIDER"); v != "" {
		cfg.Summarizer.Provider = v
	}
	if v := os.Getenv("OPENLEDE_AI_ENDPOINT"); v != "" {
		cfg.Summarizer.Endpoint = v
	}
	if v := os.Getenv("OPENLEDE_AI_MODEL"); v != "" {
		cfg.Summarizer.Model = v
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_AI_DETAIL_LEVEL")); v != "" {
		cfg.Summarizer.DetailLevel = v
	}
	embedEnabledSet := false
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_EMBED_ENABLED")); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.Embeddings.Enabled = b
			embedEnabledSet = true
		} else {
			log.Printf("warning: invalid OPENLEDE_EMBED_ENABLED %q (%v); ignoring", v, err)
		}
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_EMBED_PROVIDER")); v != "" {
		switch strings.ToLower(v) {
		case "none", "off", "disabled":
			cfg.Embeddings.Provider = "none"
			cfg.Embeddings.Enabled = false
		default:
			cfg.Embeddings.Provider = v
			if !embedEnabledSet {
				cfg.Embeddings.Enabled = true
			}
		}
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_EMBED_ENDPOINT")); v != "" {
		cfg.Embeddings.Endpoint = v
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_EMBED_MODEL")); v != "" {
		cfg.Embeddings.Model = v
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_MAX_ITEMS_PER_FEED")); v != "" {
		n, err := strconv.Atoi(v)
		if err == nil && n > 0 {
			cfg.Ingest.MaxItemsPerFeed = n
		} else {
			log.Printf("warning: invalid OPENLEDE_MAX_ITEMS_PER_FEED %q (must be integer > 0); ignoring", v)
		}
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_MAX_STORIES_PER_DAY")); v != "" {
		n, err := strconv.Atoi(v)
		if err == nil && n > 0 {
			cfg.Edition.MaxStoriesPerDay = n
		} else {
			log.Printf("warning: invalid OPENLEDE_MAX_STORIES_PER_DAY %q (must be integer > 0); ignoring", v)
		}
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_MAX_STORIES_PER_INTEREST")); v != "" {
		n, err := strconv.Atoi(v)
		if err == nil && n >= 0 {
			cfg.Edition.MaxStoriesPerInterest = n
		} else {
			log.Printf("warning: invalid OPENLEDE_MAX_STORIES_PER_INTEREST %q (must be integer >= 0); ignoring", v)
		}
	}
	aiRankEnabledSet := false
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_AI_RANKING_ENABLED")); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.Edition.AIRanking.Enabled = b
			aiRankEnabledSet = true
		} else {
			log.Printf("warning: invalid OPENLEDE_AI_RANKING_ENABLED %q (%v); ignoring", v, err)
		}
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_AI_RANKING_PROVIDER")); v != "" {
		switch strings.ToLower(v) {
		case "none", "off", "disabled":
			cfg.Edition.AIRanking.Provider = "none"
			cfg.Edition.AIRanking.Enabled = false
		default:
			cfg.Edition.AIRanking.Provider = v
			if !aiRankEnabledSet {
				cfg.Edition.AIRanking.Enabled = true
			}
		}
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_AI_RANKING_ENDPOINT")); v != "" {
		cfg.Edition.AIRanking.Endpoint = v
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_AI_RANKING_MODEL")); v != "" {
		cfg.Edition.AIRanking.Model = v
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_AI_RANKING_API_KEY_ENV")); v != "" {
		cfg.Edition.AIRanking.APIKeyEnv = v
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_AI_RANKING_TIMEOUT_SECONDS")); v != "" {
		n, err := strconv.Atoi(v)
		if err == nil && n > 0 {
			cfg.Edition.AIRanking.TimeoutSeconds = n
		} else {
			log.Printf("warning: invalid OPENLEDE_AI_RANKING_TIMEOUT_SECONDS %q (must be integer > 0); ignoring", v)
		}
	}
	if v := strings.TrimSpace(os.Getenv("OPENLEDE_AI_RANKING_MAX_CANDIDATES")); v != "" {
		n, err := strconv.Atoi(v)
		if err == nil && n > 0 {
			cfg.Edition.AIRanking.MaxCandidatesPerInterest = n
		} else {
			log.Printf("warning: invalid OPENLEDE_AI_RANKING_MAX_CANDIDATES %q (must be integer > 0); ignoring", v)
		}
	}
}

func normalizeConfig(cfg *Config) {
	if cfg.Server.Addr == "" {
		cfg.Server.Addr = "127.0.0.1:8080"
	}
	if cfg.Server.Title == "" {
		cfg.Server.Title = "OpenLede Daily"
	}
	if strings.TrimSpace(cfg.Storage.Driver) == "" {
		cfg.Storage.Driver = "sqlite"
	} else {
		cfg.Storage.Driver = strings.ToLower(strings.TrimSpace(cfg.Storage.Driver))
	}
	if cfg.Storage.SQLitePath == "" {
		cfg.Storage.SQLitePath = "data/openlede.db"
	}
	if strings.TrimSpace(cfg.Auth.Mode) == "" {
		cfg.Auth.Mode = AuthModeLocal
	} else {
		cfg.Auth.Mode = strings.ToLower(strings.TrimSpace(cfg.Auth.Mode))
	}
	if strings.TrimSpace(cfg.Auth.SessionTTL) == "" {
		cfg.Auth.SessionTTL = DefaultSessionTTL
	} else {
		cfg.Auth.SessionTTL = strings.TrimSpace(cfg.Auth.SessionTTL)
	}
	cfg.Auth.ProxyHeaders.User = strings.TrimSpace(cfg.Auth.ProxyHeaders.User)
	cfg.Auth.ProxyHeaders.Email = strings.TrimSpace(cfg.Auth.ProxyHeaders.Email)
	cfg.Auth.ProxyHeaders.Name = strings.TrimSpace(cfg.Auth.ProxyHeaders.Name)
	if cfg.Schedule.MaxConcurrentUsers <= 0 {
		cfg.Schedule.MaxConcurrentUsers = 4
	}
	if cfg.Ingest.TimeoutSeconds <= 0 {
		cfg.Ingest.TimeoutSeconds = 15
	}
	if cfg.Ingest.MaxItemsPerFeed <= 0 {
		cfg.Ingest.MaxItemsPerFeed = 30
	}
	if cfg.Ingest.MaxArticleAgeHours <= 0 {
		cfg.Ingest.MaxArticleAgeHours = 48
	}
	if cfg.Ingest.Concurrency <= 0 {
		cfg.Ingest.Concurrency = 4
	}
	if cfg.Summarizer.Provider == "" {
		cfg.Summarizer.Provider = "extractive"
	}
	if lvl, ok := ParseDetailLevel(cfg.Summarizer.DetailLevel); !ok {
		log.Printf("warning: unknown summarizer.detail_level %q; defaulting to %q", cfg.Summarizer.DetailLevel, lvl)
		cfg.Summarizer.DetailLevel = lvl
	} else {
		cfg.Summarizer.DetailLevel = lvl
	}
	if cfg.Summarizer.APIKeyEnv == "" {
		cfg.Summarizer.APIKeyEnv = "OPENLEDE_AI_API_KEY"
	}
	if cfg.Summarizer.TimeoutSeconds <= 0 {
		cfg.Summarizer.TimeoutSeconds = 45
	}
	if len(cfg.Summarizer.Pricing) > 0 {
		normalized := make(map[string]ModelPricing, len(cfg.Summarizer.Pricing))
		for rawKey, price := range cfg.Summarizer.Pricing {
			key := strings.ToLower(strings.TrimSpace(rawKey))
			if key == "" {
				log.Printf("warning: ignoring empty summarizer.pricing key")
				continue
			}
			if math.IsNaN(price.InputPer1M) || math.IsInf(price.InputPer1M, 0) || price.InputPer1M < 0 ||
				math.IsNaN(price.OutputPer1M) || math.IsInf(price.OutputPer1M, 0) || price.OutputPer1M < 0 {
				log.Printf("warning: ignoring invalid summarizer.pricing entry for %q (rates must be finite and >= 0)", rawKey)
				continue
			}
			normalized[key] = price
		}
		if len(normalized) == 0 {
			cfg.Summarizer.Pricing = nil
		} else {
			cfg.Summarizer.Pricing = normalized
		}
	}
	if cfg.Embeddings.APIKeyEnv == "" {
		cfg.Embeddings.APIKeyEnv = "OPENLEDE_EMBED_API_KEY"
	}
	if cfg.Embeddings.TimeoutSeconds <= 0 {
		cfg.Embeddings.TimeoutSeconds = 30
	}
	if math.IsNaN(cfg.Embeddings.DedupThreshold) || cfg.Embeddings.DedupThreshold <= 0 || cfg.Embeddings.DedupThreshold > 1 {
		cfg.Embeddings.DedupThreshold = 0.82
	}
	if math.IsNaN(cfg.Embeddings.TopicThreshold) || cfg.Embeddings.TopicThreshold <= 0 || cfg.Embeddings.TopicThreshold > 1 {
		cfg.Embeddings.TopicThreshold = 0.62
	}
	if cfg.Edition.MaxStoriesPerDay <= 0 {
		cfg.Edition.MaxStoriesPerDay = 25
	}
	if cfg.Edition.MaxStoriesPerInterest < 0 {
		cfg.Edition.MaxStoriesPerInterest = 0
	}
	if cfg.Edition.DedupSimilarity <= 0 || cfg.Edition.DedupSimilarity > 1 {
		cfg.Edition.DedupSimilarity = 0.38
	}
	if cfg.Edition.CrossDayLookbackDays <= 0 {
		cfg.Edition.CrossDayLookbackDays = 7
	}
	if cfg.Edition.MinUpdateArticles <= 0 {
		cfg.Edition.MinUpdateArticles = 2
	}
	if cfg.Edition.AIRanking.TimeoutSeconds < 0 {
		cfg.Edition.AIRanking.TimeoutSeconds = 0
	}
	if cfg.Edition.AIRanking.MaxCandidatesPerInterest <= 0 {
		cfg.Edition.AIRanking.MaxCandidatesPerInterest = 20
	}
	for i := range cfg.Interests {
		normalizeInterest(&cfg.Interests[i], 1.0)
	}
}

func normalizeInterest(node *InterestConfig, defaultWeight float64) {
	if node.Slug == "" {
		node.Slug = Slugify(node.Name)
	}
	if node.Weight <= 0 {
		node.Weight = defaultWeight
	}
	if node.MaxStories < 0 {
		node.MaxStories = 0
	}
	for i := range node.Children {
		normalizeInterest(&node.Children[i], node.Weight+0.5)
	}
}

// ScheduleDuration parses Schedule.Interval with a logged fallback of 6h on invalid values.
func (c *Config) ScheduleDuration() time.Duration {
	if strings.TrimSpace(c.Schedule.Interval) == "" {
		return 6 * time.Hour
	}
	d, err := time.ParseDuration(c.Schedule.Interval)
	if err != nil {
		log.Printf("warning: invalid schedule.interval %q (%v); defaulting to 6h", c.Schedule.Interval, err)
		return 6 * time.Hour
	}
	if d < time.Minute {
		log.Printf("warning: schedule.interval %q is under 1m; defaulting to 6h", c.Schedule.Interval)
		return 6 * time.Hour
	}
	return d
}

// Slugify converts a display name to a lowercase Unicode-safe URL-friendly slug.
func Slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.TrimRight(b.String(), "-")
}
