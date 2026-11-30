package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadEmptyAppliesEnvOverrides(t *testing.T) {
	t.Setenv("OPENLEDE_ADDR", "127.0.0.1:9090")
	t.Setenv("OPENLEDE_DB", "/tmp/test.db")
	t.Setenv("OPENLEDE_AI_PROVIDER", "gemini")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load(\"\") failed: %v", err)
	}
	if cfg.Server.Addr != "127.0.0.1:9090" {
		t.Errorf("expected OPENLEDE_ADDR override, got %q", cfg.Server.Addr)
	}
	if cfg.Storage.SQLitePath != "/tmp/test.db" {
		t.Errorf("expected OPENLEDE_DB override, got %q", cfg.Storage.SQLitePath)
	}
	if cfg.Summarizer.Provider != "gemini" {
		t.Errorf("expected OPENLEDE_AI_PROVIDER override, got %q", cfg.Summarizer.Provider)
	}
	// Endpoint and Model must stay empty in Default so summarize.New picks provider defaults.
	if cfg.Summarizer.Endpoint != "" || cfg.Summarizer.Model != "" {
		t.Errorf("expected empty default endpoint/model, got endpoint=%q model=%q", cfg.Summarizer.Endpoint, cfg.Summarizer.Model)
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
