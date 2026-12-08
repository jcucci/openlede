package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Token represents a single W3C DTCG / Penpot-compatible design token leaf.
type Token struct {
	Value       string `json:"$value"`
	Type        string `json:"$type"`
	Description string `json:"$description,omitempty"`
}

// Theme represents a Penpot theme preset binding token sets.
type Theme struct {
	ID                string            `json:"id"`
	Name              string            `json:"name"`
	Group             string            `json:"group"`
	SelectedTokenSets map[string]string `json:"selectedTokenSets"`
}

// Metadata defines token set ordering and defaults for Penpot import.
type Metadata struct {
	TokenSetOrder []string `json:"tokenSetOrder"`
	ActiveSets    []string `json:"activeSets"`
	ActiveThemes  []string `json:"activeThemes"`
}

// TokenFile is the top-level JSON structure imported by Penpot's Tokens panel.
type TokenFile struct {
	Global   map[string]any `json:"Global"`
	Light    map[string]any `json:"Light"`
	Dark     map[string]any `json:"Dark"`
	Metadata Metadata       `json:"$metadata"`
	Themes   []Theme        `json:"$themes"`
}

var (
	blockRe   = regexp.MustCompile(`(?s)([^{}]+)\{([^{}]+)\}`)
	varDeclRe = regexp.MustCompile(`(--[a-z0-9-]+)\s*:\s*([^;]+);`)
	hexRe     = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
)

func main() {
	inputPath := flag.String("input", "internal/web/static/style.css", "path to OpenLede style.css")
	outputPath := flag.String("output", "", "optional output path for Penpot tokens JSON (defaults to stdout)")
	flag.Parse()

	cssBytes, err := os.ReadFile(*inputPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read %s: %v\n", *inputPath, err)
		os.Exit(1)
	}

	tf, err := BuildTokenFile(string(cssBytes))
	if err != nil {
		fmt.Fprintf(os.Stderr, "export tokens: %v\n", err)
		os.Exit(1)
	}

	encoded, err := json.MarshalIndent(tf, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "marshal tokens: %v\n", err)
		os.Exit(1)
	}
	encoded = append(encoded, '\n')

	if *outputPath == "" {
		if _, err := os.Stdout.Write(encoded); err != nil {
			fmt.Fprintf(os.Stderr, "write stdout: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if err := os.MkdirAll(filepath.Dir(*outputPath), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "mkdir %s: %v\n", filepath.Dir(*outputPath), err)
		os.Exit(1)
	}
	if err := os.WriteFile(*outputPath, encoded, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write %s: %v\n", *outputPath, err)
		os.Exit(1)
	}
}

// ParseCSSThemeVars extracts light and dark CSS custom property maps from style.css.
func ParseCSSThemeVars(css string) (rootVars, lightVars, darkVars map[string]string, err error) {
	rootVars = map[string]string{}
	lightVars = map[string]string{}
	darkVars = map[string]string{}

	// Strip @media blocks so we only parse top-level :root theme blocks once.
	topLevel := stripMediaBlocks(css)

	matches := blockRe.FindAllStringSubmatch(topLevel, -1)
	for _, m := range matches {
		selector := normalizeSelector(m[1])
		body := m[2]
		vars := parseVarDecls(body)
		if len(vars) == 0 {
			continue
		}

		switch selector {
		case ":root":
			for k, v := range vars {
				rootVars[k] = v
			}
		case `:root, :root[data-theme="light"]`, `:root[data-theme="light"]`:
			for k, v := range vars {
				lightVars[k] = v
			}
		case `:root[data-theme="dark"]`:
			for k, v := range vars {
				darkVars[k] = v
			}
		}
	}

	if len(lightVars) == 0 {
		return nil, nil, nil, errors.New("no light theme CSS variables found")
	}
	if len(darkVars) == 0 {
		return nil, nil, nil, errors.New("no dark theme CSS variables found")
	}
	return rootVars, lightVars, darkVars, nil
}

// BuildTokenFile transforms OpenLede's CSS custom properties into a Penpot-importable TokenFile.
func BuildTokenFile(css string) (TokenFile, error) {
	rootVars, lightVars, darkVars, err := ParseCSSThemeVars(css)
	if err != nil {
		return TokenFile{}, err
	}

	lightColors := extractColorTokens(lightVars)
	darkColors := extractColorTokens(darkVars)

	if err := validateParity(lightColors, darkColors); err != nil {
		return TokenFile{}, err
	}

	global := buildGlobalSet(rootVars)

	return TokenFile{
		Global: global,
		Light:  nestColorTokens(lightColors),
		Dark:   nestColorTokens(darkColors),
		Metadata: Metadata{
			TokenSetOrder: []string{"Global", "Light", "Dark"},
			ActiveSets:    []string{"Global", "Light"},
			ActiveThemes:  []string{"theme-light"},
		},
		Themes: []Theme{
			{
				ID:    "theme-light",
				Name:  "Light",
				Group: "Color Mode",
				SelectedTokenSets: map[string]string{
					"Global": "enabled",
					"Light":  "enabled",
					"Dark":   "disabled",
				},
			},
			{
				ID:    "theme-dark",
				Name:  "Dark",
				Group: "Color Mode",
				SelectedTokenSets: map[string]string{
					"Global": "enabled",
					"Light":  "disabled",
					"Dark":   "enabled",
				},
			},
		},
	}, nil
}

func buildGlobalSet(rootVars map[string]string) map[string]any {
	return map[string]any{
		"font": map[string]any{
			"family": map[string]any{
				"sans":  Token{Value: "Inter", Type: "fontFamilies", Description: rootVars["--font-sans"]},
				"serif": Token{Value: "Source Serif 4", Type: "fontFamilies", Description: rootVars["--font-serif"]},
				"mono":  Token{Value: "JetBrains Mono", Type: "fontFamilies", Description: rootVars["--font-mono"]},
			},
			"size": map[string]any{
				"badge":               Token{Value: "11.5px", Type: "fontSizes", Description: "0.72rem uppercase status badges"},
				"xs":                  Token{Value: "12.5px", Type: "fontSizes", Description: "0.78rem pills & theme buttons"},
				"sm":                  Token{Value: "13.5px", Type: "fontSizes", Description: "0.84rem story metadata & status bar"},
				"nav":                 Token{Value: "14.9px", Type: "fontSizes", Description: "0.93rem main navigation links"},
				"base":                Token{Value: "16px", Type: "fontSizes", Description: "1rem UI body"},
				"reader":              Token{Value: "17px", Type: "fontSizes", Description: "1.06rem Reader View body"},
				"card-title":          Token{Value: "20.8px", Type: "fontSizes", Description: "1.3rem story card title"},
				"detail-title-mobile": Token{Value: "23.2px", Type: "fontSizes", Description: "1.45rem mobile detail H1"},
				"brand-mobile":        Token{Value: "26.4px", Type: "fontSizes", Description: "1.65rem mobile masthead brand"},
				"detail-title":        Token{Value: "28.8px", Type: "fontSizes", Description: "1.8rem desktop detail H1"},
				"brand":               Token{Value: "32.8px", Type: "fontSizes", Description: "2.05rem desktop masthead brand"},
			},
		},
		"radius": map[string]any{
			"xs":   Token{Value: "4px", Type: "borderRadius", Description: "Inline code chips"},
			"sm":   Token{Value: "6px", Type: "borderRadius", Description: "Buttons & form inputs"},
			"md":   Token{Value: "8px", Type: "borderRadius", Description: "Subtle nested panels & stat tiles"},
			"lg":   Token{Value: "10px", Type: "borderRadius", Description: "Cards, edition bar & filter bar"},
			"pill": Token{Value: "999px", Type: "borderRadius", Description: "Pills & badges"},
		},
		"space": map[string]any{
			"1": Token{Value: "4px", Type: "spacing"},
			"2": Token{Value: "8px", Type: "spacing"},
			"3": Token{Value: "12px", Type: "spacing"},
			"4": Token{Value: "16px", Type: "spacing"},
			"5": Token{Value: "20px", Type: "spacing"},
			"6": Token{Value: "24px", Type: "spacing"},
			"8": Token{Value: "32px", Type: "spacing"},
		},
		"layout": map[string]any{
			"wrap-max":  Token{Value: "840px", Type: "sizing", Description: "Current .wrap max-width"},
			"desktop-w": Token{Value: "1440px", Type: "sizing", Description: "Baseline desktop artboard width"},
			"mobile-w":  Token{Value: "390px", Type: "sizing", Description: "Baseline mobile artboard width (<= 640px breakpoint)"},
		},
	}
}

func extractColorTokens(vars map[string]string) map[string]Token {
	out := make(map[string]Token, len(vars))
	for name, val := range vars {
		v := strings.TrimSpace(val)
		if !hexRe.MatchString(v) {
			continue
		}
		out[name] = Token{
			Value:       strings.ToUpper(v),
			Type:        "color",
			Description: fmt.Sprintf("CSS custom property %s", name),
		}
	}
	return out
}

func nestColorTokens(tokens map[string]Token) map[string]any {
	colorGroup := map[string]any{}
	badgeGroup := map[string]any{}

	keys := make([]string, 0, len(tokens))
	for k := range tokens {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, cssVar := range keys {
		tok := tokens[cssVar]
		trimmed := strings.TrimPrefix(cssVar, "--")
		if strings.HasPrefix(trimmed, "badge-") {
			badgeGroup[strings.TrimPrefix(trimmed, "badge-")] = tok
		} else {
			colorGroup[trimmed] = tok
		}
	}

	if len(badgeGroup) > 0 {
		colorGroup["badge"] = badgeGroup
	}
	return map[string]any{"color": colorGroup}
}

func validateParity(light, dark map[string]Token) error {
	var missingDark, missingLight []string
	for k := range light {
		if _, ok := dark[k]; !ok {
			missingDark = append(missingDark, k)
		}
	}
	for k := range dark {
		if _, ok := light[k]; !ok {
			missingLight = append(missingLight, k)
		}
	}
	if len(missingDark) > 0 || len(missingLight) > 0 {
		sort.Strings(missingDark)
		sort.Strings(missingLight)
		return fmt.Errorf("light/dark color token parity mismatch: missing in dark=%v, missing in light=%v", missingDark, missingLight)
	}
	return nil
}

func parseVarDecls(body string) map[string]string {
	vars := map[string]string{}
	for _, m := range varDeclRe.FindAllStringSubmatch(body, -1) {
		vars[m[1]] = strings.TrimSpace(m[2])
	}
	return vars
}

func normalizeSelector(sel string) string {
	fields := strings.Fields(strings.TrimSpace(sel))
	joined := strings.Join(fields, " ")
	joined = strings.ReplaceAll(joined, " , ", ", ")
	joined = strings.ReplaceAll(joined, ",  ", ", ")
	return joined
}

func stripMediaBlocks(css string) string {
	var b strings.Builder
	i := 0
	for i < len(css) {
		idx := strings.Index(css[i:], "@media")
		if idx < 0 {
			b.WriteString(css[i:])
			break
		}
		b.WriteString(css[i : i+idx])
		pos := i + idx
		open := strings.IndexByte(css[pos:], '{')
		if open < 0 {
			break
		}
		depth := 0
		j := pos + open
		for j < len(css) {
			if css[j] == '{' {
				depth++
			} else if css[j] == '}' {
				depth--
				if depth == 0 {
					j++
					break
				}
			}
			j++
		}
		i = j
	}
	return b.String()
}
