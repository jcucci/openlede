package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadEmptyAppliesEnvOverrides(t *testing.T) {
	t.Setenv("OPENLEDE_ADDR", "127.0.0.1:9090")
	t.Setenv("OPENLEDE_TITLE", "Homelab Daily")
	t.Setenv("OPENLEDE_DB", "/tmp/test.db")
	t.Setenv("OPENLEDE_INTERVAL", "12h")
	t.Setenv("OPENLEDE_AI_PROVIDER", "gemini")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load(\"\") failed: %v", err)
	}
	if cfg.Server.Addr != "127.0.0.1:9090" {
		t.Errorf("expected OPENLEDE_ADDR override, got %q", cfg.Server.Addr)
	}
	if cfg.Server.Title != "Homelab Daily" {
		t.Errorf("expected OPENLEDE_TITLE override, got %q", cfg.Server.Title)
	}
	if cfg.Storage.SQLitePath != "/tmp/test.db" {
		t.Errorf("expected OPENLEDE_DB override, got %q", cfg.Storage.SQLitePath)
	}
	if cfg.Schedule.Interval != "12h" || cfg.ScheduleDuration() != 12*time.Hour {
		t.Errorf("expected OPENLEDE_INTERVAL override 12h, got %q (%s)", cfg.Schedule.Interval, cfg.ScheduleDuration())
	}
	if cfg.Summarizer.Provider != "gemini" {
		t.Errorf("expected OPENLEDE_AI_PROVIDER override, got %q", cfg.Summarizer.Provider)
	}
	// Endpoint and Model must stay empty in Default so summarize.New picks provider defaults.
	if cfg.Summarizer.Endpoint != "" || cfg.Summarizer.Model != "" {
		t.Errorf("expected empty default endpoint/model, got endpoint=%q model=%q", cfg.Summarizer.Endpoint, cfg.Summarizer.Model)
	}
}

func TestEnvOverridesTrimWhitespace(t *testing.T) {
	t.Setenv("OPENLEDE_TITLE", "   ")
	t.Setenv("OPENLEDE_INTERVAL", "  8h  ")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load(\"\") failed: %v", err)
	}
	if cfg.Server.Title != "OpenLede Daily" {
		t.Errorf("expected whitespace-only OPENLEDE_TITLE to preserve default, got %q", cfg.Server.Title)
	}
	if cfg.Schedule.Interval != "8h" || cfg.ScheduleDuration() != 8*time.Hour {
		t.Errorf("expected trimmed OPENLEDE_INTERVAL 8h, got %q (%s)", cfg.Schedule.Interval, cfg.ScheduleDuration())
	}
}

func TestExtraBlockedDomainsAndSchedule(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	yaml := `
schedule:
  interval: "invalid-duration"
paywall:
  extra_blocked_domains:
    - "example-paywall.test"
`
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if got := cfg.ScheduleDuration(); got != 6*time.Hour {
		t.Errorf("expected 6h fallback on invalid schedule, got %s", got)
	}
	domains := cfg.Paywall.EffectiveBlockedDomains()
	foundDefault := false
	foundExtra := false
	for _, d := range domains {
		if d == "nytimes.com" {
			foundDefault = true
		}
		if d == "example-paywall.test" {
			foundExtra = true
		}
	}
	if !foundDefault || !foundExtra {
		t.Errorf("expected both default and extra blocked domains, got %v", domains)
	}
}

func TestSlugifyUnicode(t *testing.T) {
	if got := Slugify("NZ All Blacks — Māori Rugby"); got != "nz-all-blacks-māori-rugby" {
		t.Errorf("unexpected unicode slug: %q", got)
	}
}

func TestRunAtYAMLListAndStringAndEnvOverride(t *testing.T) {
	dir := t.TempDir()

	// YAML sequence form.
	listPath := filepath.Join(dir, "list.yaml")
	if err := os.WriteFile(listPath, []byte("schedule:\n  run_at:\n    - \"06:30\"\n    - \"18:00\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(listPath)
	if err != nil {
		t.Fatalf("Load(list.yaml) failed: %v", err)
	}
	if len(cfg.Schedule.RunAt) != 2 || cfg.Schedule.RunAt[0] != "06:30" || cfg.Schedule.RunAt[1] != "18:00" {
		t.Fatalf("expected [06:30 18:00], got %v", cfg.Schedule.RunAt)
	}

	// YAML comma-separated string form.
	strPath := filepath.Join(dir, "str.yaml")
	if err := os.WriteFile(strPath, []byte("schedule:\n  run_at: \"06:30, 18:00\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(strPath)
	if err != nil {
		t.Fatalf("Load(str.yaml) failed: %v", err)
	}
	if len(cfg.Schedule.RunAt) != 2 || cfg.Schedule.RunAt[0] != "06:30" || cfg.Schedule.RunAt[1] != "18:00" {
		t.Fatalf("expected [06:30 18:00], got %v", cfg.Schedule.RunAt)
	}

	// Empty OPENLEDE_RUN_AT must not clobber YAML config.
	t.Setenv("OPENLEDE_RUN_AT", "")
	cfg, err = Load(listPath)
	if err != nil {
		t.Fatalf("Load with empty env failed: %v", err)
	}
	if len(cfg.Schedule.RunAt) != 2 {
		t.Fatalf("expected YAML run_at preserved on empty OPENLEDE_RUN_AT, got %v", cfg.Schedule.RunAt)
	}

	// Non-empty OPENLEDE_RUN_AT overrides YAML config.
	t.Setenv("OPENLEDE_RUN_AT", "07:15, 19:45")
	cfg, err = Load(listPath)
	if err != nil {
		t.Fatalf("Load with OPENLEDE_RUN_AT failed: %v", err)
	}
	if len(cfg.Schedule.RunAt) != 2 || cfg.Schedule.RunAt[0] != "07:15" || cfg.Schedule.RunAt[1] != "19:45" {
		t.Fatalf("expected env override [07:15 19:45], got %v", cfg.Schedule.RunAt)
	}

	// Punctuation-only YAML scalar and sequence values must remain non-empty for validation.
	for _, tc := range []struct {
		name string
		yaml string
	}{
		{"scalar", "schedule:\n  run_at: \",,\"\n"},
		{"sequence", "schedule:\n  run_at:\n    - \",,\"\n"},
	} {
		p := filepath.Join(dir, "bad-"+tc.name+".yaml")
		if err := os.WriteFile(p, []byte(tc.yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OPENLEDE_RUN_AT", "")
		cfg, err = Load(p)
		if err != nil {
			t.Fatalf("Load(%s) failed: %v", tc.name, err)
		}
		if len(cfg.Schedule.RunAt) == 0 {
			t.Fatalf("expected punctuation-only YAML %s run_at to remain non-empty for validation", tc.name)
		}
	}

	// Punctuation-only OPENLEDE_RUN_AT must not silently clear run_at to empty.
	t.Setenv("OPENLEDE_RUN_AT", " , , ")
	cfg, err = Load(listPath)
	if err != nil {
		t.Fatalf("Load with punctuation OPENLEDE_RUN_AT failed: %v", err)
	}
	if len(cfg.Schedule.RunAt) == 0 {
		t.Fatalf("expected punctuation-only OPENLEDE_RUN_AT to remain non-empty for validation, got empty")
	}
}

func TestCrossDayEditionConfigDefaultsAndNormalization(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	yaml := `
edition:
  cross_day_lookback_days: 0
  min_update_articles: -1
`
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Edition.CrossDayLookbackDays != 7 {
		t.Errorf("expected default cross_day_lookback_days=7, got %d", cfg.Edition.CrossDayLookbackDays)
	}
	if cfg.Edition.MinUpdateArticles != 2 {
		t.Errorf("expected default min_update_articles=2, got %d", cfg.Edition.MinUpdateArticles)
	}
}

func TestEmbeddingsConfigDefaultsNormalizationAndEnvOverrides(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load(\"\") failed: %v", err)
	}
	if cfg.Embeddings.Enabled {
		t.Error("expected embeddings disabled by default")
	}
	if cfg.Embeddings.Endpoint != "" || cfg.Embeddings.Model != "" {
		t.Errorf("expected empty default embedding endpoint/model, got endpoint=%q model=%q", cfg.Embeddings.Endpoint, cfg.Embeddings.Model)
	}
	if cfg.Embeddings.DedupThreshold != 0.82 || cfg.Embeddings.TopicThreshold != 0.62 {
		t.Errorf("unexpected default embedding thresholds: dedup=%v topic=%v", cfg.Embeddings.DedupThreshold, cfg.Embeddings.TopicThreshold)
	}
	if cfg.Embeddings.TimeoutSeconds != 30 || cfg.Embeddings.APIKeyEnv != "OPENLEDE_EMBED_API_KEY" {
		t.Errorf("unexpected default embedding timeout/key env: %+v", cfg.Embeddings)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	yaml := `
embeddings:
  enabled: true
  provider: "ollama"
  timeout_seconds: 0
  dedup_threshold: 1.5
  topic_threshold: -0.2
`
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("Load(yaml) failed: %v", err)
	}
	if !cfg.Embeddings.Enabled || cfg.Embeddings.Provider != "ollama" {
		t.Errorf("unexpected YAML embeddings config: %+v", cfg.Embeddings)
	}
	if cfg.Embeddings.TimeoutSeconds != 30 || cfg.Embeddings.DedupThreshold != 0.82 || cfg.Embeddings.TopicThreshold != 0.62 {
		t.Errorf("expected out-of-range embedding settings normalized, got %+v", cfg.Embeddings)
	}

	// OPENLEDE_EMBED_PROVIDER enables embeddings when OPENLEDE_EMBED_ENABLED is unset.
	t.Setenv("OPENLEDE_EMBED_PROVIDER", "openai")
	t.Setenv("OPENLEDE_EMBED_ENDPOINT", "http://127.0.0.1:8000/v1")
	t.Setenv("OPENLEDE_EMBED_MODEL", "custom-embed")
	cfg, err = Load("")
	if err != nil {
		t.Fatalf("Load with env overrides failed: %v", err)
	}
	if !cfg.Embeddings.Enabled || cfg.Embeddings.Provider != "openai" || cfg.Embeddings.Endpoint != "http://127.0.0.1:8000/v1" || cfg.Embeddings.Model != "custom-embed" {
		t.Errorf("unexpected env override embeddings config: %+v", cfg.Embeddings)
	}

	// Explicit OPENLEDE_EMBED_ENABLED=false overrides OPENLEDE_EMBED_PROVIDER auto-enable.
	t.Setenv("OPENLEDE_EMBED_ENABLED", "false")
	cfg, err = Load("")
	if err != nil {
		t.Fatalf("Load with OPENLEDE_EMBED_ENABLED=false failed: %v", err)
	}
	if cfg.Embeddings.Enabled {
		t.Errorf("expected OPENLEDE_EMBED_ENABLED=false to keep embeddings disabled")
	}

	// OPENLEDE_EMBED_PROVIDER=none must keep embeddings disabled even when OPENLEDE_EMBED_ENABLED=true.
	t.Setenv("OPENLEDE_EMBED_ENABLED", "true")
	t.Setenv("OPENLEDE_EMBED_PROVIDER", "none")
	cfg, err = Load("")
	if err != nil {
		t.Fatalf("Load with OPENLEDE_EMBED_PROVIDER=none failed: %v", err)
	}
	if cfg.Embeddings.Enabled || cfg.Embeddings.Provider != "none" {
		t.Errorf("expected provider=none to disable embeddings without falling back to ollama, got %+v", cfg.Embeddings)
	}

	// NaN YAML thresholds normalize cleanly to defaults.
	nanPath := filepath.Join(dir, "nan.yaml")
	if err := os.WriteFile(nanPath, []byte("embeddings:\n  dedup_threshold: .nan\n  topic_threshold: .nan\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENLEDE_EMBED_ENABLED", "")
	t.Setenv("OPENLEDE_EMBED_PROVIDER", "")
	cfg, err = Load(nanPath)
	if err != nil {
		t.Fatalf("Load(nan.yaml) failed: %v", err)
	}
	if cfg.Embeddings.DedupThreshold != 0.82 || cfg.Embeddings.TopicThreshold != 0.62 {
		t.Errorf("expected NaN thresholds normalized to defaults, got dedup=%v topic=%v", cfg.Embeddings.DedupThreshold, cfg.Embeddings.TopicThreshold)
	}
}

func TestStorageDriverDefaultsAndOverrides(t *testing.T) {
	// Zero-config Load("") defaults cleanly to SQLite with no extra settings required.
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load(\"\") failed: %v", err)
	}
	if cfg.Storage.Driver != "sqlite" || cfg.Storage.SQLitePath != "data/openlede.db" {
		t.Fatalf("unexpected default storage config: %+v", cfg.Storage)
	}

	// Existing YAML without storage.driver preserves sqlite default.
	dir := t.TempDir()
	path := filepath.Join(dir, "legacy.yaml")
	if err := os.WriteFile(path, []byte("storage:\n  sqlite_path: \"/tmp/legacy.db\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("Load(legacy.yaml) failed: %v", err)
	}
	if cfg.Storage.Driver != "sqlite" || cfg.Storage.SQLitePath != "/tmp/legacy.db" {
		t.Fatalf("expected sqlite default for legacy YAML, got %+v", cfg.Storage)
	}

	// OPENLEDE_STORAGE_DRIVER overrides and normalizes casing/whitespace.
	t.Setenv("OPENLEDE_STORAGE_DRIVER", "  SQLite  ")
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("Load with OPENLEDE_STORAGE_DRIVER failed: %v", err)
	}
	if cfg.Storage.Driver != "sqlite" {
		t.Errorf("expected normalized driver \"sqlite\", got %q", cfg.Storage.Driver)
	}
}

func TestSummarizerDetailLevelDefaultsYAMLAndEnvOverride(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load(\"\") failed: %v", err)
	}
	if cfg.Summarizer.DetailLevel != DetailLevelStandard {
		t.Fatalf("expected default detail_level=%q, got %q", DetailLevelStandard, cfg.Summarizer.DetailLevel)
	}

	dir := t.TempDir()
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"concise", "concise", DetailLevelConcise},
		{"standard", "standard", DetailLevelStandard},
		{"comprehensive", "comprehensive", DetailLevelComprehensive},
		{"uppercase trimmed", "  COMPREHENSIVE  ", DetailLevelComprehensive},
		{"empty falls back", "", DetailLevelStandard},
		{"invalid falls back", "ultra-verbose", DetailLevelStandard},
	}
	for _, tc := range cases {
		path := filepath.Join(dir, tc.name+".yaml")
		if err := os.WriteFile(path, []byte("summarizer:\n  detail_level: \""+tc.raw+"\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(path)
		if err != nil {
			t.Fatalf("Load(%s) failed: %v", tc.name, err)
		}
		if loaded.Summarizer.DetailLevel != tc.want {
			t.Errorf("case %q: got detail_level=%q, want %q", tc.name, loaded.Summarizer.DetailLevel, tc.want)
		}
	}

	// OPENLEDE_AI_DETAIL_LEVEL overrides YAML and normalizes casing/whitespace.
	yamlPath := filepath.Join(dir, "concise.yaml")
	t.Setenv("OPENLEDE_AI_DETAIL_LEVEL", "  Comprehensive ")
	loaded, err := Load(yamlPath)
	if err != nil {
		t.Fatalf("Load with OPENLEDE_AI_DETAIL_LEVEL failed: %v", err)
	}
	if loaded.Summarizer.DetailLevel != DetailLevelComprehensive {
		t.Errorf("expected env override %q, got %q", DetailLevelComprehensive, loaded.Summarizer.DetailLevel)
	}

	// Whitespace-only env var preserves YAML value.
	t.Setenv("OPENLEDE_AI_DETAIL_LEVEL", "   ")
	loaded, err = Load(yamlPath)
	if err != nil {
		t.Fatalf("Load with blank OPENLEDE_AI_DETAIL_LEVEL failed: %v", err)
	}
	if loaded.Summarizer.DetailLevel != DetailLevelConcise {
		t.Errorf("expected YAML value %q preserved on blank env, got %q", DetailLevelConcise, loaded.Summarizer.DetailLevel)
	}

	// ParseDetailLevel distinguishes recognized vs unrecognized inputs cleanly.
	if lvl, ok := ParseDetailLevel(""); !ok || lvl != DetailLevelStandard {
		t.Errorf("ParseDetailLevel(\"\") = (%q, %v), want (%q, true)", lvl, ok, DetailLevelStandard)
	}
	if lvl, ok := ParseDetailLevel("unknown-mode"); ok || lvl != DetailLevelStandard {
		t.Errorf("ParseDetailLevel(\"unknown-mode\") = (%q, %v), want (%q, false)", lvl, ok, DetailLevelStandard)
	}
}

func TestSummarizerPricingConfigLoadAndValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pricing.yaml")
	raw := `
summarizer:
  provider: "openai"
  model: "my-custom-model"
  pricing:
    " OpenAI:My-Custom-Model ":
      input_per_1m: 0.50
      output_per_1m: 1.50
    "free-proxy":
      input_per_1m: 0
      output_per_1m: 0
    "bad-negative":
      input_per_1m: -0.10
      output_per_1m: 0.20
    "   ":
      input_per_1m: 1.0
      output_per_1m: 2.0
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if len(cfg.Summarizer.Pricing) != 2 {
		t.Fatalf("expected 2 valid pricing entries, got %+v", cfg.Summarizer.Pricing)
	}
	custom, ok := cfg.Summarizer.Pricing["openai:my-custom-model"]
	if !ok || custom.InputPer1M != 0.50 || custom.OutputPer1M != 1.50 {
		t.Errorf("expected normalized openai:my-custom-model pricing, got (%+v, %v)", custom, ok)
	}
	freeProxy, ok := cfg.Summarizer.Pricing["free-proxy"]
	if !ok || freeProxy.InputPer1M != 0 || freeProxy.OutputPer1M != 0 {
		t.Errorf("expected zero-cost free-proxy pricing preserved, got (%+v, %v)", freeProxy, ok)
	}
	if _, exists := cfg.Summarizer.Pricing["bad-negative"]; exists {
		t.Errorf("expected negative pricing entry to be ignored")
	}
}

func TestMaxStoriesPerInterestDefaultsYAMLAndEnvOverride(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load(\"\") failed: %v", err)
	}
	if cfg.Edition.MaxStoriesPerInterest != 0 {
		t.Fatalf("expected default max_stories_per_interest=0 (unlimited), got %d", cfg.Edition.MaxStoriesPerInterest)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "limits.yaml")
	raw := `
edition:
  max_stories_per_day: 20
  max_stories_per_interest: 4
interests:
  - name: "Finance"
    keywords: ["markets"]
    max_stories: 3
  - name: "Sports"
    keywords: ["championship"]
    max_stories: -2
    children:
      - name: "NZ All Blacks"
        keywords: ["all blacks"]
        max_stories: 8
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load(limits.yaml) failed: %v", err)
	}
	if loaded.Edition.MaxStoriesPerInterest != 4 {
		t.Errorf("expected YAML max_stories_per_interest=4, got %d", loaded.Edition.MaxStoriesPerInterest)
	}
	if len(loaded.Interests) != 2 || loaded.Interests[0].MaxStories != 3 {
		t.Fatalf("expected Finance max_stories=3, got %+v", loaded.Interests)
	}
	if loaded.Interests[1].MaxStories != 0 {
		t.Errorf("expected negative Sports max_stories clamped to 0, got %d", loaded.Interests[1].MaxStories)
	}
	if len(loaded.Interests[1].Children) != 1 || loaded.Interests[1].Children[0].MaxStories != 8 {
		t.Errorf("expected NZ All Blacks max_stories=8, got %+v", loaded.Interests[1].Children)
	}

	// Negative edition.max_stories_per_interest normalizes to 0.
	negPath := filepath.Join(dir, "neg.yaml")
	if err := os.WriteFile(negPath, []byte("edition:\n  max_stories_per_interest: -5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	negCfg, err := Load(negPath)
	if err != nil {
		t.Fatalf("Load(neg.yaml) failed: %v", err)
	}
	if negCfg.Edition.MaxStoriesPerInterest != 0 {
		t.Errorf("expected negative max_stories_per_interest clamped to 0, got %d", negCfg.Edition.MaxStoriesPerInterest)
	}

	// OPENLEDE_MAX_STORIES_PER_INTEREST overrides YAML (including 0 to unset cap).
	t.Setenv("OPENLEDE_MAX_STORIES_PER_INTEREST", "6")
	envCfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load with OPENLEDE_MAX_STORIES_PER_INTEREST=6 failed: %v", err)
	}
	if envCfg.Edition.MaxStoriesPerInterest != 6 {
		t.Errorf("expected env override 6, got %d", envCfg.Edition.MaxStoriesPerInterest)
	}

	t.Setenv("OPENLEDE_MAX_STORIES_PER_INTEREST", "0")
	envCfg, err = Load(path)
	if err != nil {
		t.Fatalf("Load with OPENLEDE_MAX_STORIES_PER_INTEREST=0 failed: %v", err)
	}
	if envCfg.Edition.MaxStoriesPerInterest != 0 {
		t.Errorf("expected env override 0, got %d", envCfg.Edition.MaxStoriesPerInterest)
	}

	// Invalid / negative env values are ignored, preserving YAML value.
	for _, bad := range []string{"-1", "abc", "   "} {
		t.Setenv("OPENLEDE_MAX_STORIES_PER_INTEREST", bad)
		envCfg, err = Load(path)
		if err != nil {
			t.Fatalf("Load with OPENLEDE_MAX_STORIES_PER_INTEREST=%q failed: %v", bad, err)
		}
		if envCfg.Edition.MaxStoriesPerInterest != 4 {
			t.Errorf("OPENLEDE_MAX_STORIES_PER_INTEREST=%q: expected YAML value 4 preserved, got %d", bad, envCfg.Edition.MaxStoriesPerInterest)
		}
	}
}

func TestAIRankingConfigDefaultsNormalizationAndEnvOverrides(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load(\"\") failed: %v", err)
	}
	if cfg.Edition.AIRanking.Enabled {
		t.Error("expected edition.ai_ranking disabled by default")
	}
	if cfg.Edition.AIRanking.MaxCandidatesPerInterest != 20 {
		t.Errorf("expected default max_candidates_per_interest=20, got %d", cfg.Edition.AIRanking.MaxCandidatesPerInterest)
	}
	if cfg.Edition.AIRanking.Provider != "" || cfg.Edition.AIRanking.Endpoint != "" || cfg.Edition.AIRanking.Model != "" || cfg.Edition.AIRanking.APIKeyEnv != "" || cfg.Edition.AIRanking.TimeoutSeconds != 0 {
		t.Errorf("expected empty/zero default ai_ranking overrides so summarizer settings are inherited, got %+v", cfg.Edition.AIRanking)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "rank.yaml")
	raw := `
edition:
  ai_ranking:
    enabled: true
    provider: "anthropic"
    endpoint: "https://proxy.example.test"
    model: "claude-haiku-4-5"
    api_key_env: "CUSTOM_RANK_KEY"
    timeout_seconds: -5
    max_candidates_per_interest: 0
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load(rank.yaml) failed: %v", err)
	}
	if !loaded.Edition.AIRanking.Enabled || loaded.Edition.AIRanking.Provider != "anthropic" ||
		loaded.Edition.AIRanking.Endpoint != "https://proxy.example.test" ||
		loaded.Edition.AIRanking.Model != "claude-haiku-4-5" ||
		loaded.Edition.AIRanking.APIKeyEnv != "CUSTOM_RANK_KEY" {
		t.Errorf("unexpected loaded ai_ranking config: %+v", loaded.Edition.AIRanking)
	}
	if loaded.Edition.AIRanking.TimeoutSeconds != 0 {
		t.Errorf("expected negative timeout_seconds clamped to 0, got %d", loaded.Edition.AIRanking.TimeoutSeconds)
	}
	if loaded.Edition.AIRanking.MaxCandidatesPerInterest != 20 {
		t.Errorf("expected non-positive max_candidates_per_interest normalized to 20, got %d", loaded.Edition.AIRanking.MaxCandidatesPerInterest)
	}

	// OPENLEDE_AI_RANKING_PROVIDER enables ranking when OPENLEDE_AI_RANKING_ENABLED is unset.
	t.Setenv("OPENLEDE_AI_RANKING_PROVIDER", "gemini")
	t.Setenv("OPENLEDE_AI_RANKING_ENDPOINT", "https://gemini.example.test/v1beta")
	t.Setenv("OPENLEDE_AI_RANKING_MODEL", "gemini-2.5-flash")
	t.Setenv("OPENLEDE_AI_RANKING_API_KEY_ENV", "GEMINI_RANK_KEY")
	t.Setenv("OPENLEDE_AI_RANKING_TIMEOUT_SECONDS", "25")
	t.Setenv("OPENLEDE_AI_RANKING_MAX_CANDIDATES", "15")
	envCfg, err := Load("")
	if err != nil {
		t.Fatalf("Load with OPENLEDE_AI_RANKING_* failed: %v", err)
	}
	if !envCfg.Edition.AIRanking.Enabled || envCfg.Edition.AIRanking.Provider != "gemini" ||
		envCfg.Edition.AIRanking.Endpoint != "https://gemini.example.test/v1beta" ||
		envCfg.Edition.AIRanking.Model != "gemini-2.5-flash" ||
		envCfg.Edition.AIRanking.APIKeyEnv != "GEMINI_RANK_KEY" ||
		envCfg.Edition.AIRanking.TimeoutSeconds != 25 ||
		envCfg.Edition.AIRanking.MaxCandidatesPerInterest != 15 {
		t.Errorf("unexpected env override ai_ranking config: %+v", envCfg.Edition.AIRanking)
	}

	// Explicit OPENLEDE_AI_RANKING_ENABLED=false takes precedence over provider env var.
	t.Setenv("OPENLEDE_AI_RANKING_ENABLED", "false")
	disabledCfg, err := Load("")
	if err != nil {
		t.Fatalf("Load with OPENLEDE_AI_RANKING_ENABLED=false failed: %v", err)
	}
	if disabledCfg.Edition.AIRanking.Enabled {
		t.Error("expected OPENLEDE_AI_RANKING_ENABLED=false to keep ranking disabled")
	}

	// OPENLEDE_AI_RANKING_PROVIDER=off disables ranking even when YAML had enabled=true.
	t.Setenv("OPENLEDE_AI_RANKING_ENABLED", "")
	t.Setenv("OPENLEDE_AI_RANKING_PROVIDER", "off")
	offCfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load with OPENLEDE_AI_RANKING_PROVIDER=off failed: %v", err)
	}
	if offCfg.Edition.AIRanking.Enabled {
		t.Error("expected OPENLEDE_AI_RANKING_PROVIDER=off to disable ranking")
	}

	// Invalid numeric/bool env values are ignored safely.
	t.Setenv("OPENLEDE_AI_RANKING_PROVIDER", "")
	t.Setenv("OPENLEDE_AI_RANKING_ENABLED", "not-a-bool")
	t.Setenv("OPENLEDE_AI_RANKING_TIMEOUT_SECONDS", "0")
	t.Setenv("OPENLEDE_AI_RANKING_MAX_CANDIDATES", "-3")
	badCfg, err := Load("")
	if err != nil {
		t.Fatalf("Load with invalid ai_ranking envs failed: %v", err)
	}
	if badCfg.Edition.AIRanking.Enabled || badCfg.Edition.AIRanking.TimeoutSeconds != 0 || badCfg.Edition.AIRanking.MaxCandidatesPerInterest != 20 {
		t.Errorf("expected invalid env vars ignored, got %+v", badCfg.Edition.AIRanking)
	}
}

func TestAuthConfigDefaultsEnvAndValidation(t *testing.T) {
	// Default config uses auth.mode: local and 720h session TTL.
	defCfg, err := Load("")
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if defCfg.Auth.Mode != AuthModeLocal {
		t.Fatalf("expected default auth.mode=local, got %q", defCfg.Auth.Mode)
	}
	if defCfg.Auth.SessionDuration() != 720*time.Hour {
		t.Fatalf("expected default session_ttl=720h, got %s", defCfg.Auth.SessionDuration())
	}

	// Explicit opt-out via auth.mode: none is supported.
	dir := t.TempDir()
	nonePath := filepath.Join(dir, "none.yaml")
	if err := os.WriteFile(nonePath, []byte("auth:\n  mode: none\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	noneCfg, err := Load(nonePath)
	if err != nil {
		t.Fatalf("Load none.yaml: %v", err)
	}
	if noneCfg.Auth.Mode != AuthModeNone {
		t.Fatalf("expected explicit auth.mode=none, got %q", noneCfg.Auth.Mode)
	}

	// YAML local auth config.
	localPath := filepath.Join(dir, "local.yaml")
	if err := os.WriteFile(localPath, []byte(`
auth:
  mode: LOCAL
  session_ttl: 168h
  trusted_proxies:
    - 127.0.0.1/32
    - 172.16.0.0/12
`), 0o600); err != nil {
		t.Fatal(err)
	}
	localCfg, err := Load(localPath)
	if err != nil {
		t.Fatalf("Load local.yaml: %v", err)
	}
	if localCfg.Auth.Mode != AuthModeLocal || localCfg.Auth.SessionDuration() != 168*time.Hour || len(localCfg.Auth.TrustedProxies) != 2 {
		t.Fatalf("unexpected local auth config: %+v", localCfg.Auth)
	}

	// Proxy mode without trusted_proxies must fail closed.
	proxyNoCIDR := filepath.Join(dir, "proxy-bad.yaml")
	if err := os.WriteFile(proxyNoCIDR, []byte("auth:\n  mode: proxy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(proxyNoCIDR); err == nil {
		t.Fatalf("expected error for proxy mode without trusted_proxies")
	}

	// Invalid CIDR must fail closed.
	badCIDR := filepath.Join(dir, "bad-cidr.yaml")
	if err := os.WriteFile(badCIDR, []byte("auth:\n  mode: proxy\n  trusted_proxies: [\"127.0.0.1\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(badCIDR); err == nil {
		t.Fatalf("expected error for bare IP without CIDR mask in trusted_proxies")
	}

	// Unknown auth mode and invalid session_ttl must fail closed.
	badMode := filepath.Join(dir, "bad-mode.yaml")
	if err := os.WriteFile(badMode, []byte("auth:\n  mode: magic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(badMode); err == nil {
		t.Fatalf("expected error for unknown auth.mode")
	}
	badTTL := filepath.Join(dir, "bad-ttl.yaml")
	if err := os.WriteFile(badTTL, []byte("auth:\n  mode: local\n  session_ttl: -5h\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(badTTL); err == nil {
		t.Fatalf("expected error for non-positive session_ttl")
	}

	// Env overrides for proxy mode + custom headers.
	t.Setenv("OPENLEDE_AUTH_MODE", "proxy")
	t.Setenv("OPENLEDE_AUTH_SESSION_TTL", "24h")
	t.Setenv("OPENLEDE_AUTH_TRUSTED_PROXIES", "127.0.0.1/32, ::1/128")
	t.Setenv("OPENLEDE_AUTH_PROXY_USER_HEADER", "Tailscale-User-Login")
	t.Setenv("OPENLEDE_AUTH_PROXY_EMAIL_HEADER", "X-Email")
	t.Setenv("OPENLEDE_AUTH_PROXY_NAME_HEADER", "Tailscale-User-Name")
	envCfg, err := Load("")
	if err != nil {
		t.Fatalf("Load proxy env overrides: %v", err)
	}
	if envCfg.Auth.Mode != AuthModeProxy || envCfg.Auth.SessionDuration() != 24*time.Hour ||
		len(envCfg.Auth.TrustedProxies) != 2 || envCfg.Auth.TrustedProxies[1] != "::1/128" ||
		envCfg.Auth.ProxyHeaders.User != "Tailscale-User-Login" ||
		envCfg.Auth.ProxyHeaders.Email != "X-Email" ||
		envCfg.Auth.ProxyHeaders.Name != "Tailscale-User-Name" {
		t.Fatalf("unexpected env override auth config: %+v", envCfg.Auth)
	}
}

func TestEditionAndIngestCapEnvOverrides(t *testing.T) {
	t.Setenv("OPENLEDE_MAX_STORIES_PER_DAY", "40")
	t.Setenv("OPENLEDE_MAX_STORIES_PER_INTEREST", "4")
	t.Setenv("OPENLEDE_MAX_ITEMS_PER_FEED", "60")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load with cap env overrides failed: %v", err)
	}
	if cfg.Edition.MaxStoriesPerDay != 40 {
		t.Errorf("expected MaxStoriesPerDay=40, got %d", cfg.Edition.MaxStoriesPerDay)
	}
	if cfg.Edition.MaxStoriesPerInterest != 4 {
		t.Errorf("expected MaxStoriesPerInterest=4, got %d", cfg.Edition.MaxStoriesPerInterest)
	}
	if cfg.Ingest.MaxItemsPerFeed != 60 {
		t.Errorf("expected MaxItemsPerFeed=60, got %d", cfg.Ingest.MaxItemsPerFeed)
	}

	// Invalid values are ignored and defaults preserved.
	t.Setenv("OPENLEDE_MAX_STORIES_PER_DAY", "0")
	t.Setenv("OPENLEDE_MAX_ITEMS_PER_FEED", "-5")
	cfgInvalid, err := Load("")
	if err != nil {
		t.Fatalf("Load with invalid cap env failed: %v", err)
	}
	if cfgInvalid.Edition.MaxStoriesPerDay != 25 {
		t.Errorf("expected default MaxStoriesPerDay=25 on invalid override, got %d", cfgInvalid.Edition.MaxStoriesPerDay)
	}
	if cfgInvalid.Ingest.MaxItemsPerFeed != 30 {
		t.Errorf("expected default MaxItemsPerFeed=30 on invalid override, got %d", cfgInvalid.Ingest.MaxItemsPerFeed)
	}
}
