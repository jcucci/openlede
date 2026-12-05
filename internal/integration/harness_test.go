package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/summarize"
)

const (
	defaultOllamaEndpoint      = "http://127.0.0.1:11434"
	defaultOllamaChatModel     = "llama3.2"
	defaultOllamaEmbedModel    = "nomic-embed-text"
	defaultOllamaTimeout       = 120 * time.Second
	defaultOllamaProbeTimeout  = 2 * time.Second
)

type sourceKindExpectation int

const (
	expectStandardPublisher sourceKindExpectation = iota
	expectOpenPublisher
	expectLinkAggregator
)

func (e sourceKindExpectation) String() string {
	switch e {
	case expectOpenPublisher:
		return "open-publisher"
	case expectLinkAggregator:
		return "link-aggregator"
	default:
		return "standard-publisher"
	}
}

// findRepoRoot locates the module root containing go.mod.
func findRepoRoot() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("unable to determine caller path")
	}
	dir := filepath.Dir(file)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("could not find go.mod in parent directories")
		}
		dir = parent
	}
}

func resolveConfigPath(getenv func(string) string) (string, error) {
	if custom := strings.TrimSpace(getenv("OPENLEDE_INTEGRATION_CONFIG")); custom != "" {
		return custom, nil
	}
	root, err := findRepoRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "config.example.yaml"), nil
}

func loadIntegrationConfig(t *testing.T, getenv func(string) string) (*config.Config, string) {
	t.Helper()
	path, err := resolveConfigPath(getenv)
	if err != nil {
		t.Fatalf("resolve integration config path: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load config %q: %v", path, err)
	}
	return cfg, path
}

// filterSources returns enabled sources matching a comma-separated list of case-insensitive substrings.
// An empty filter returns all enabled sources.
func filterSources(sources []config.SourceConfig, rawFilter string) []config.SourceConfig {
	enabled := make([]config.SourceConfig, 0, len(sources))
	for _, src := range sources {
		if src.Enabled != nil && !*src.Enabled {
			continue
		}
		enabled = append(enabled, src)
	}
	rawFilter = strings.TrimSpace(rawFilter)
	if rawFilter == "" {
		return enabled
	}
	var terms []string
	for _, part := range strings.Split(rawFilter, ",") {
		if p := strings.ToLower(strings.TrimSpace(part)); p != "" {
			terms = append(terms, p)
		}
	}
	if len(terms) == 0 {
		return enabled
	}
	var out []config.SourceConfig
	for _, src := range enabled {
		nameLower := strings.ToLower(src.Name)
		urlLower := strings.ToLower(src.URL)
		for _, term := range terms {
			if strings.Contains(nameLower, term) || strings.Contains(urlLower, term) {
				out = append(out, src)
				break
			}
		}
	}
	return out
}

func timeoutSecondsCeil(d time.Duration) int {
	if d <= 0 {
		return 1
	}
	return int((d + time.Second - 1) / time.Second)
}

// classifySource determines the expected paywall/license/extraction behavior for a starter source.
func classifySource(src config.SourceConfig) sourceKindExpectation {
	if src.AllowFullCopy || strings.TrimSpace(src.License) != "" {
		return expectOpenPublisher
	}
	if u, err := url.Parse(strings.TrimSpace(src.URL)); err == nil {
		host := strings.ToLower(strings.TrimPrefix(u.Hostname(), "www."))
		switch host {
		case "lobste.rs", "hnrss.org", "news.ycombinator.com":
			return expectLinkAggregator
		}
	}
	return expectStandardPublisher
}

type ollamaTarget struct {
	Endpoint   string
	Model      string
	Timeout    time.Duration
	Explicit   bool
	SkipReason string
}

type ollamaTagsResponse struct {
	Models []struct {
		Name string `json:"name"`
	} `json:"models"`
}

func fetchOllamaModels(ctx context.Context, client *http.Client, endpoint string) ([]string, error) {
	if client == nil {
		client = &http.Client{Timeout: defaultOllamaProbeTimeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(endpoint, "/")+"/api/tags", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("http %d from /api/tags: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed ollamaTagsResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode /api/tags: %w", err)
	}
	models := make([]string, 0, len(parsed.Models))
	for _, m := range parsed.Models {
		if name := strings.TrimSpace(m.Name); name != "" {
			models = append(models, name)
		}
	}
	return models, nil
}

func parseOllamaTimeout(getenv func(string) string) time.Duration {
	raw := strings.TrimSpace(getenv("OPENLEDE_OLLAMA_TIMEOUT"))
	if raw == "" {
		return defaultOllamaTimeout
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return defaultOllamaTimeout
}

func parseEnvBool(raw string) bool {
	b, err := strconv.ParseBool(strings.TrimSpace(raw))
	return err == nil && b
}

func isEmbeddingModelName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, marker := range []string{"embed", "minilm", "bge-", "e5-", "gte-"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func findInstalledModel(models []string, preferred string) string {
	prefLower := strings.ToLower(strings.TrimSpace(preferred))
	for _, m := range models {
		ml := strings.ToLower(m)
		if ml == prefLower || strings.HasPrefix(ml, prefLower+":") {
			return m
		}
	}
	return ""
}

func pickChatModel(models []string) string {
	if found := findInstalledModel(models, defaultOllamaChatModel); found != "" {
		return found
	}
	for _, m := range models {
		if !isEmbeddingModelName(m) {
			return m
		}
	}
	return ""
}

func pickEmbedModel(models []string) string {
	if found := findInstalledModel(models, defaultOllamaEmbedModel); found != "" {
		return found
	}
	for _, m := range models {
		if isEmbeddingModelName(m) {
			return m
		}
	}
	return ""
}

// resolveOllamaSummarizerTarget determines whether and how to exercise Ollama summarization.
// When explicitly configured via env vars, reachability/model errors are returned as errors.
// When unconfigured, it probes localhost and returns SkipReason if Ollama or a chat model is unavailable.
func resolveOllamaSummarizerTarget(ctx context.Context, getenv func(string) string, client *http.Client) (ollamaTarget, error) {
	timeout := parseOllamaTimeout(getenv)

	endpoint := strings.TrimSpace(getenv("OPENLEDE_OLLAMA_ENDPOINT"))
	explicit := endpoint != ""
	if endpoint == "" {
		if v := strings.TrimSpace(getenv("OPENLEDE_AI_ENDPOINT")); v != "" {
			endpoint = v
			explicit = true
		}
	}
	model := strings.TrimSpace(getenv("OPENLEDE_OLLAMA_MODEL"))
	if model != "" {
		explicit = true
	} else if v := strings.TrimSpace(getenv("OPENLEDE_AI_MODEL")); v != "" {
		model = v
		explicit = true
	}
	if strings.EqualFold(strings.TrimSpace(getenv("OPENLEDE_AI_PROVIDER")), "ollama") ||
		parseEnvBool(getenv("OPENLEDE_INTEGRATION_REQUIRE_OLLAMA")) {
		explicit = true
	}

	if endpoint == "" {
		endpoint = defaultOllamaEndpoint
	}
	endpoint = strings.TrimRight(endpoint, "/")

	probeCtx, cancel := context.WithTimeout(ctx, defaultOllamaProbeTimeout)
	defer cancel()
	models, err := fetchOllamaModels(probeCtx, client, endpoint)
	if err != nil {
		if explicit {
			return ollamaTarget{Endpoint: endpoint, Model: model, Timeout: timeout, Explicit: true},
				fmt.Errorf("configured Ollama endpoint %s unreachable: %w", endpoint, err)
		}
		return ollamaTarget{
			Endpoint:   endpoint,
			Timeout:    timeout,
			SkipReason: fmt.Sprintf("Ollama not reachable at %s (%v); set OPENLEDE_AI_ENDPOINT / OPENLEDE_AI_MODEL to enable", endpoint, err),
		}, nil
	}

	if model != "" {
		if len(models) > 0 && findInstalledModel(models, model) == "" {
			return ollamaTarget{Endpoint: endpoint, Model: model, Timeout: timeout, Explicit: explicit},
				fmt.Errorf("configured Ollama model %q not found at %s (installed: %s)", model, endpoint, strings.Join(models, ", "))
		}
		return ollamaTarget{Endpoint: endpoint, Model: model, Timeout: timeout, Explicit: explicit}, nil
	}

	picked := pickChatModel(models)
	if picked == "" {
		msg := fmt.Sprintf("no chat model installed at Ollama endpoint %s (installed: %v); run `ollama pull %s` or set OPENLEDE_AI_MODEL", endpoint, models, defaultOllamaChatModel)
		if explicit {
			return ollamaTarget{Endpoint: endpoint, Timeout: timeout, Explicit: true}, errors.New(msg)
		}
		return ollamaTarget{Endpoint: endpoint, Timeout: timeout, SkipReason: msg}, nil
	}
	return ollamaTarget{Endpoint: endpoint, Model: picked, Timeout: timeout, Explicit: explicit}, nil
}

// resolveOllamaEmbedTarget determines whether and how to exercise Ollama embeddings.
func resolveOllamaEmbedTarget(ctx context.Context, getenv func(string) string, client *http.Client) (ollamaTarget, error) {
	timeout := parseOllamaTimeout(getenv)

	endpoint := strings.TrimSpace(getenv("OPENLEDE_EMBED_ENDPOINT"))
	explicit := endpoint != ""
	if endpoint == "" {
		if v := strings.TrimSpace(getenv("OPENLEDE_OLLAMA_ENDPOINT")); v != "" {
			endpoint = v
		}
	}
	model := strings.TrimSpace(getenv("OPENLEDE_EMBED_MODEL"))
	if model != "" {
		explicit = true
	}
	if strings.EqualFold(strings.TrimSpace(getenv("OPENLEDE_EMBED_PROVIDER")), "ollama") {
		explicit = true
	}

	if endpoint == "" {
		endpoint = defaultOllamaEndpoint
	}
	endpoint = strings.TrimRight(endpoint, "/")

	probeCtx, cancel := context.WithTimeout(ctx, defaultOllamaProbeTimeout)
	defer cancel()
	models, err := fetchOllamaModels(probeCtx, client, endpoint)
	if err != nil {
		if explicit {
			return ollamaTarget{Endpoint: endpoint, Model: model, Timeout: timeout, Explicit: true},
				fmt.Errorf("configured Ollama embed endpoint %s unreachable: %w", endpoint, err)
		}
		return ollamaTarget{
			Endpoint:   endpoint,
			Timeout:    timeout,
			SkipReason: fmt.Sprintf("Ollama not reachable at %s (%v); set OPENLEDE_EMBED_ENDPOINT / OPENLEDE_EMBED_MODEL to enable", endpoint, err),
		}, nil
	}

	if model != "" {
		if len(models) > 0 && findInstalledModel(models, model) == "" {
			return ollamaTarget{Endpoint: endpoint, Model: model, Timeout: timeout, Explicit: explicit},
				fmt.Errorf("configured Ollama embedding model %q not found at %s (installed: %s)", model, endpoint, strings.Join(models, ", "))
		}
		return ollamaTarget{Endpoint: endpoint, Model: model, Timeout: timeout, Explicit: explicit}, nil
	}

	picked := pickEmbedModel(models)
	if picked == "" {
		msg := fmt.Sprintf("no embedding model installed at Ollama endpoint %s (installed: %v); run `ollama pull %s` or set OPENLEDE_EMBED_MODEL", endpoint, models, defaultOllamaEmbedModel)
		if explicit {
			return ollamaTarget{Endpoint: endpoint, Timeout: timeout, Explicit: true}, errors.New(msg)
		}
		return ollamaTarget{Endpoint: endpoint, Timeout: timeout, SkipReason: msg}, nil
	}
	return ollamaTarget{Endpoint: endpoint, Model: picked, Timeout: timeout, Explicit: explicit}, nil
}

// validateSummaryQuality checks basic structural and editorial quality of a generated Summary.
func validateSummaryQuality(sum summarize.Summary, expectedProvider string) error {
	if expectedProvider != "" && sum.Provider != expectedProvider {
		return fmt.Errorf("provider = %q, want %q", sum.Provider, expectedProvider)
	}
	title := strings.TrimSpace(sum.Title)
	brief := strings.TrimSpace(sum.Brief)
	detailed := strings.TrimSpace(sum.Detailed)

	if len(title) < 5 {
		return fmt.Errorf("title too short: %q", title)
	}
	if len(brief) < 20 {
		return fmt.Errorf("brief too short (%d chars): %q", len(brief), brief)
	}
	if len(detailed) < 40 {
		return fmt.Errorf("detailed summary too short (%d chars): %q", len(detailed), detailed)
	}
	for field, val := range map[string]string{
		"title":    title,
		"brief":    brief,
		"detailed": detailed,
	} {
		if strings.Contains(val, "```") {
			return fmt.Errorf("%s contains leaked markdown code fence: %q", field, val)
		}
		if strings.HasPrefix(val, "{") && strings.HasSuffix(val, "}") {
			return fmt.Errorf("%s appears to contain raw JSON instead of prose: %q", field, val)
		}
	}
	return nil
}

// --- Offline Unit Tests for Integration Harness Helpers ---

func TestLoadExampleConfigStarterFeeds(t *testing.T) {
	cfg, path := loadIntegrationConfig(t, func(string) string { return "" })
	if !strings.HasSuffix(path, "config.example.yaml") {
		t.Fatalf("expected config.example.yaml path, got %q", path)
	}
	if len(cfg.Sources) < 7 {
		t.Fatalf("expected at least 7 starter sources in config.example.yaml, got %d", len(cfg.Sources))
	}

	expectedNames := []string{
		"Wikinews",
		"RNZ Sport",
		"BBC Sport Rugby Union",
		"NPR News",
		"The Conversation (Global)",
		"Lobste.rs",
		"Hacker News (Frontpage)",
	}
	seen := make(map[string]config.SourceConfig, len(cfg.Sources))
	for _, s := range cfg.Sources {
		seen[s.Name] = s
	}
	for _, name := range expectedNames {
		if _, ok := seen[name]; !ok {
			t.Errorf("missing expected starter source %q in config.example.yaml", name)
		}
	}

	if len(cfg.Paywall.EffectiveBlockedDomains()) == 0 {
		t.Error("expected non-empty default paywall blocked domains")
	}
	if len(cfg.Paywall.AllowedCopyLicenses) == 0 {
		t.Error("expected non-empty allowed copy licenses")
	}
}

func TestFilterSourcesAndClassifySource(t *testing.T) {
	cfg, _ := loadIntegrationConfig(t, func(string) string { return "" })

	if got := filterSources(cfg.Sources, ""); len(got) != len(cfg.Sources) {
		t.Fatalf("empty filter returned %d sources, want %d", len(got), len(cfg.Sources))
	}
	filtered := filterSources(cfg.Sources, "wikinews, bbc")
	if len(filtered) != 2 {
		t.Fatalf("filtered count = %d, want 2 (%+v)", len(filtered), filtered)
	}

	disabled := false
	withDisabled := append([]config.SourceConfig{{Name: "Disabled Feed", URL: "https://example.org/rss", Enabled: &disabled}}, cfg.Sources...)
	if got := filterSources(withDisabled, ""); len(got) != len(cfg.Sources) {
		t.Fatalf("disabled source should be excluded: got %d, want %d", len(got), len(cfg.Sources))
	}
	if secs := timeoutSecondsCeil(500 * time.Millisecond); secs != 1 {
		t.Errorf("timeoutSecondsCeil(500ms) = %d, want 1", secs)
	}

	wantClass := map[string]sourceKindExpectation{
		"Wikinews":                  expectOpenPublisher,
		"The Conversation (Global)": expectOpenPublisher,
		"RNZ Sport":                 expectStandardPublisher,
		"BBC Sport Rugby Union":     expectStandardPublisher,
		"NPR News":                  expectStandardPublisher,
		"Lobste.rs":                 expectLinkAggregator,
		"Hacker News (Frontpage)":   expectLinkAggregator,
	}
	for _, src := range cfg.Sources {
		if want, ok := wantClass[src.Name]; ok {
			if got := classifySource(src); got != want {
				t.Errorf("classifySource(%q) = %s, want %s", src.Name, got, want)
			}
		}
	}
}

func TestResolveOllamaSummarizerTarget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tags" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"models": []map[string]string{
				{"name": "nomic-embed-text:latest"},
				{"name": "qwen2.5:7b"},
			},
		})
	}))
	defer srv.Close()

	// Explicit endpoint without model selects first non-embedding chat model.
	target, err := resolveOllamaSummarizerTarget(context.Background(), func(k string) string {
		if k == "OPENLEDE_AI_ENDPOINT" {
			return srv.URL
		}
		return ""
	}, srv.Client())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !target.Explicit || target.Model != "qwen2.5:7b" || target.SkipReason != "" {
		t.Errorf("unexpected target: %+v", target)
	}

	// Explicit missing model returns an actionable error.
	_, err = resolveOllamaSummarizerTarget(context.Background(), func(k string) string {
		switch k {
		case "OPENLEDE_AI_ENDPOINT":
			return srv.URL
		case "OPENLEDE_AI_MODEL":
			return "missing-model"
		default:
			return ""
		}
	}, srv.Client())
	if err == nil || !strings.Contains(err.Error(), "missing-model") {
		t.Errorf("expected error for missing model, got %v", err)
	}

	// Unreachable server fails when explicit.
	deadSrv := httptest.NewServer(http.NewServeMux())
	deadURL := deadSrv.URL
	deadSrv.Close()

	_, err = resolveOllamaSummarizerTarget(context.Background(), func(k string) string {
		if k == "OPENLEDE_OLLAMA_ENDPOINT" {
			return deadURL
		}
		return ""
	}, http.DefaultClient)
	if err == nil {
		t.Error("expected error when explicitly configured Ollama endpoint is unreachable")
	}

	// Optional unconfigured probe with unreachable localhost skips instead of failing.
	failingClient := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("connection refused")
		}),
	}
	optTarget, err := resolveOllamaSummarizerTarget(context.Background(), func(string) string { return "" }, failingClient)
	if err != nil {
		t.Fatalf("expected skip (nil error) for unconfigured unreachable Ollama, got %v", err)
	}
	if optTarget.SkipReason == "" {
		t.Error("expected non-empty SkipReason when unconfigured Ollama is unreachable")
	}
}

func TestResolveOllamaEmbedTarget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"models": []map[string]string{
				{"name": "llama3.2:latest"},
				{"name": "nomic-embed-text:latest"},
			},
		})
	}))
	defer srv.Close()

	target, err := resolveOllamaEmbedTarget(context.Background(), func(k string) string {
		if k == "OPENLEDE_EMBED_ENDPOINT" {
			return srv.URL
		}
		return ""
	}, srv.Client())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if target.Model != "nomic-embed-text:latest" || !target.Explicit {
		t.Errorf("unexpected embed target: %+v", target)
	}

	// Server with only a chat model skips when unconfigured.
	chatOnlySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"models": []map[string]string{{"name": "llama3.2:latest"}},
		})
	}))
	defer chatOnlySrv.Close()

	skipTarget, err := resolveOllamaEmbedTarget(context.Background(), func(k string) string {
		if k == "OPENLEDE_OLLAMA_ENDPOINT" {
			return chatOnlySrv.URL
		}
		return ""
	}, chatOnlySrv.Client())
	if err != nil {
		t.Fatalf("expected skip (nil error) when no embed model is installed and unconfigured, got %v", err)
	}
	if skipTarget.SkipReason == "" {
		t.Error("expected SkipReason when no embedding model is installed")
	}
}

func TestValidateSummaryQuality(t *testing.T) {
	good := summarize.Summary{
		Title:    "All Blacks defeat Ireland in Auckland",
		Brief:    "New Zealand held off Ireland 24-21 at Eden Park after a late penalty kick.",
		Detailed: "New Zealand defeated Ireland 24-21 at Eden Park on Saturday night. The forwards controlled possession in the closing ten minutes to seal the test victory.",
		Provider: "ollama:llama3.2",
	}
	if err := validateSummaryQuality(good, "ollama:llama3.2"); err != nil {
		t.Fatalf("expected valid summary, got %v", err)
	}

	badCases := []struct {
		name string
		sum  summarize.Summary
	}{
		{
			name: "wrong provider",
			sum:  summarize.Summary{Title: good.Title, Brief: good.Brief, Detailed: good.Detailed, Provider: "extractive"},
		},
		{
			name: "short brief",
			sum:  summarize.Summary{Title: good.Title, Brief: "Too short.", Detailed: good.Detailed, Provider: "ollama:llama3.2"},
		},
		{
			name: "leaked code fence",
			sum:  summarize.Summary{Title: good.Title, Brief: "```json summary text here```", Detailed: good.Detailed, Provider: "ollama:llama3.2"},
		},
		{
			name: "raw json in detailed",
			sum:  summarize.Summary{Title: good.Title, Brief: good.Brief, Detailed: `{"detailed": "wrapped inside raw json text that should have been unwrapped"}`, Provider: "ollama:llama3.2"},
		},
	}
	for _, tc := range badCases {
		if err := validateSummaryQuality(tc.sum, "ollama:llama3.2"); err == nil {
			t.Errorf("case %q: expected validation error, got nil", tc.name)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
