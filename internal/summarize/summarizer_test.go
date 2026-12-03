package summarize

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/store"
)

func TestProviderDefaults(t *testing.T) {
	t.Setenv("TEST_API_KEY", "secret-123")

	oa := New(config.SummarizerConfig{Provider: "openai", APIKeyEnv: "TEST_API_KEY", FallbackToLocal: false}).(*OpenAISummarizer)
	if oa.Endpoint != "https://api.openai.com/v1" || oa.Model != "gpt-4o-mini" {
		t.Errorf("unexpected openai defaults: endpoint=%q model=%q", oa.Endpoint, oa.Model)
	}

	gm := New(config.SummarizerConfig{Provider: "gemini", APIKeyEnv: "TEST_API_KEY", FallbackToLocal: false}).(*GeminiSummarizer)
	if gm.Endpoint != "https://generativelanguage.googleapis.com/v1beta" || gm.Model != "gemini-2.5-flash" {
		t.Errorf("unexpected gemini defaults: endpoint=%q model=%q", gm.Endpoint, gm.Model)
	}

	ol := New(config.SummarizerConfig{Provider: "ollama", FallbackToLocal: false}).(*OllamaSummarizer)
	if ol.Endpoint != "http://127.0.0.1:11434" || ol.Model != "llama3.2" {
		t.Errorf("unexpected ollama defaults: endpoint=%q model=%q", ol.Endpoint, ol.Model)
	}
}

func TestGeminiHeaderAuthAndNoQueryLeak(t *testing.T) {
	var seenHeader, seenQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHeader = r.Header.Get("x-goog-api-key")
		seenQuery = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{
				{"content": map[string]any{"parts": []map[string]string{
					{"text": "```JSON\n{\"title\":\"Clean Headline\",\"brief\":\"Short lede.\",\"detailed\":\"More detail.\"}\n```"},
				}}},
			},
		})
	}))
	defer srv.Close()

	g := &GeminiSummarizer{
		Endpoint: srv.URL,
		Model:    "gemini-2.5-flash",
		APIKey:   "super-secret-key",
		Client:   srv.Client(),
	}
	res, err := g.Summarize(context.Background(), "Sports", []store.Article{{
		SourceName:   "RNZ",
		CanonicalURL: "https://rnz.co.nz/1",
		Title:        "Raw Title",
		Excerpt:      "Match summary.",
	}})
	if err != nil {
		t.Fatalf("Gemini Summarize failed: %v", err)
	}
	if seenHeader != "super-secret-key" {
		t.Errorf("expected x-goog-api-key header, got %q", seenHeader)
	}
	if seenQuery != "" {
		t.Errorf("expected empty query string (no ?key= leak), got %q", seenQuery)
	}
	if res.Title != "Clean Headline" || res.Brief != "Short lede." {
		t.Errorf("unexpected summary: %+v", res)
	}
}

func TestFallbackRespectsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	f := &FallbackSummarizer{
		Primary:  &OllamaSummarizer{Endpoint: "http://127.0.0.1:1", Model: "test", Client: http.DefaultClient},
		Fallback: &ExtractiveSummarizer{},
	}
	if _, err := f.Summarize(ctx, "Tech", []store.Article{{Title: "T", Excerpt: "E"}}); err == nil {
		t.Fatal("expected context.Canceled error instead of running fallback")
	}
}

func TestExtractiveHandlesAbbreviations(t *testing.T) {
	e := &ExtractiveSummarizer{}
	res, err := e.Summarize(context.Background(), "Science", []store.Article{{
		Title:   "Dr. Smith announces U.S. fusion milestone",
		Excerpt: "Dr. Smith confirmed the U.S. laboratory reached net energy gain during overnight testing. Engineers expect follow-up experiments next spring.",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Brief, "Dr. Smith confirmed the U.S. laboratory") {
		t.Errorf("abbreviations should not break sentence splitting: %q", res.Brief)
	}
}

func TestTargetProviderUnwrapsFallback(t *testing.T) {
	if got := TargetProvider(nil); got != "" {
		t.Errorf("TargetProvider(nil) = %q, want empty", got)
	}
	ext := &ExtractiveSummarizer{}
	if got := TargetProvider(ext); got != "extractive" {
		t.Errorf("TargetProvider(extractive) = %q, want extractive", got)
	}
	ol := &OllamaSummarizer{Model: "qwen2.5"}
	if got := TargetProvider(ol); got != "ollama:qwen2.5" {
		t.Errorf("TargetProvider(ollama) = %q, want ollama:qwen2.5", got)
	}
	fb := &FallbackSummarizer{Primary: ol, Fallback: ext}
	if got := TargetProvider(fb); got != "ollama:qwen2.5" {
		t.Errorf("TargetProvider(fallback) = %q, want ollama:qwen2.5", got)
	}
}

func TestSummaryInputHashStabilityAndInvalidation(t *testing.T) {
	art1 := store.Article{
		CanonicalURL: "https://a.example/1",
		SourceName:   "Feed A",
		Title:        "Linux 6.19 released",
		ContentHash:  "hash-1",
		Excerpt:      "Linux 6.19 ships with scheduler improvements.",
		FullText:     "",
	}
	art2 := store.Article{
		CanonicalURL: "https://b.example/2",
		SourceName:   "Feed B",
		Title:        "Linux 6.19 kernel highlights",
		ContentHash:  "hash-2",
		Excerpt:      "Desktop frame pacing improved in 6.19.",
		FullText:     "Full open-licensed article text.",
	}

	base := SummaryInputHash("Technology", []store.Article{art1, art2})
	sameOrder := SummaryInputHash("Technology", []store.Article{art1, art2})
	if base == "" {
		t.Fatal("expected non-empty SummaryInputHash")
	}
	if base != sameOrder {
		t.Errorf("expected identical SummaryInputHash for identical ordered inputs: %q vs %q", base, sameOrder)
	}

	cases := []struct {
		name     string
		topic    string
		articles []store.Article
	}{
		{"article order changed", "Technology", []store.Article{art2, art1}},
		{"topic changed", "Technology > Linux", []store.Article{art1, art2}},
		{"article removed", "Technology", []store.Article{art1}},
		{"title changed", "Technology", []store.Article{{
			CanonicalURL: art1.CanonicalURL, SourceName: art1.SourceName, Title: "Linux 6.19.1 released",
			ContentHash: art1.ContentHash, Excerpt: art1.Excerpt, FullText: art1.FullText,
		}, art2}},
		{"excerpt changed", "Technology", []store.Article{{
			CanonicalURL: art1.CanonicalURL, SourceName: art1.SourceName, Title: art1.Title,
			ContentHash: art1.ContentHash, Excerpt: "Updated excerpt.", FullText: art1.FullText,
		}, art2}},
		{"full text changed", "Technology", []store.Article{art1, {
			CanonicalURL: art2.CanonicalURL, SourceName: art2.SourceName, Title: art2.Title,
			ContentHash: art2.ContentHash, Excerpt: art2.Excerpt, FullText: "Expanded open text.",
		}}},
		{"content hash changed", "Technology", []store.Article{{
			CanonicalURL: art1.CanonicalURL, SourceName: art1.SourceName, Title: art1.Title,
			ContentHash: "hash-1-revised", Excerpt: art1.Excerpt, FullText: art1.FullText,
		}, art2}},
		{"source name changed", "Technology", []store.Article{{
			CanonicalURL: art1.CanonicalURL, SourceName: "Feed A Renamed", Title: art1.Title,
			ContentHash: art1.ContentHash, Excerpt: art1.Excerpt, FullText: art1.FullText,
		}, art2}},
	}
	for _, tc := range cases {
		if got := SummaryInputHash(tc.topic, tc.articles); got == base {
			t.Errorf("case %q: expected SummaryInputHash to change, still %q", tc.name, got)
		}
	}
}
