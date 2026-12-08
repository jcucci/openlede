package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildTokenFileFromRepoStyleCSS(t *testing.T) {
	cssPath := filepath.Join("..", "..", "internal", "web", "static", "style.css")
	cssBytes, err := os.ReadFile(cssPath)
	if err != nil {
		t.Fatalf("read %s: %v", cssPath, err)
	}

	tf, err := BuildTokenFile(string(cssBytes))
	if err != nil {
		t.Fatalf("BuildTokenFile failed: %v", err)
	}

	if len(tf.Themes) != 2 {
		t.Fatalf("expected 2 themes (Light, Dark), got %d", len(tf.Themes))
	}

	lightColorMap, ok := tf.Light["color"].(map[string]any)
	if !ok {
		t.Fatalf("expected Light.color map")
	}
	darkColorMap, ok := tf.Dark["color"].(map[string]any)
	if !ok {
		t.Fatalf("expected Dark.color map")
	}

	bgLight, ok := lightColorMap["bg"].(Token)
	if !ok || bgLight.Value != "#F7F4EE" || bgLight.Type != "color" {
		t.Fatalf("unexpected Light color.bg token: %+v", bgLight)
	}
	bgDark, ok := darkColorMap["bg"].(Token)
	if !ok || bgDark.Value != "#181C22" || bgDark.Type != "color" {
		t.Fatalf("unexpected Dark color.bg token: %+v", bgDark)
	}

	lightBadges, ok := lightColorMap["badge"].(map[string]any)
	if !ok || len(lightBadges) < 10 {
		t.Fatalf("expected grouped Light badge tokens, got %d", len(lightBadges))
	}

	// Verify JSON serialization is deterministic and valid.
	out1, err := json.MarshalIndent(tf, "", "  ")
	if err != nil {
		t.Fatalf("marshal 1: %v", err)
	}
	out2, err := json.MarshalIndent(tf, "", "  ")
	if err != nil {
		t.Fatalf("marshal 2: %v", err)
	}
	if string(out1) != string(out2) {
		t.Fatalf("expected deterministic JSON output")
	}
	if !strings.Contains(string(out1), `"$themes"`) || !strings.Contains(string(out1), `"$metadata"`) {
		t.Fatalf("expected $themes and $metadata in exported JSON")
	}
}

func TestBuildTokenFileDetectsParityMismatch(t *testing.T) {
	css := `
:root,
:root[data-theme="light"] {
  --bg: #ffffff;
  --only-light: #111111;
}
:root[data-theme="dark"] {
  --bg: #000000;
}
`
	if _, err := BuildTokenFile(css); err == nil {
		t.Fatalf("expected parity error when a variable is missing from dark theme")
	}
}
