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
