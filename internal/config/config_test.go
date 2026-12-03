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
