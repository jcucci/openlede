package embed

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jcucci/openlede/internal/config"
)

func TestNewProviderDefaultsAndDisabled(t *testing.T) {
	if got := New(config.EmbeddingsConfig{Enabled: false, Provider: "ollama"}); got != nil {
		t.Fatalf("expected nil embedder when disabled, got %T", got)
	}
	if got := New(config.EmbeddingsConfig{Enabled: true, Provider: "none"}); got != nil {
		t.Fatalf("expected nil embedder for provider=none, got %T", got)
	}
	if got := New(config.EmbeddingsConfig{Enabled: true, Provider: "unknown-xyz"}); got != nil {
		t.Fatalf("expected nil embedder for unknown provider, got %T", got)
	}

	ol, ok := New(config.EmbeddingsConfig{Enabled: true}).(*OllamaEmbedder)
	if !ok {
		t.Fatalf("expected default enabled provider to be *OllamaEmbedder")
	}
	if ol.Endpoint != "http://127.0.0.1:11434" || ol.Model != "nomic-embed-text" || ol.Name() != "ollama:nomic-embed-text" {
		t.Errorf("unexpected ollama defaults: endpoint=%q model=%q name=%q", ol.Endpoint, ol.Model, ol.Name())
	}

	t.Setenv("TEST_EMBED_KEY", "sk-test-123")
	oa, ok := New(config.EmbeddingsConfig{Enabled: true, Provider: "openai", APIKeyEnv: "TEST_EMBED_KEY"}).(*OpenAIEmbedder)
	if !ok {
		t.Fatalf("expected *OpenAIEmbedder for provider=openai")
	}
	if oa.Endpoint != "https://api.openai.com/v1" || oa.Model != "text-embedding-3-small" || oa.APIKey != "sk-test-123" || oa.Name() != "openai:text-embedding-3-small" {
		t.Errorf("unexpected openai defaults: %+v", oa)
	}

	// Summarizer OPENLEDE_AI_API_KEY must NOT leak to custom local OpenAI-compatible endpoints,
	// while still working as a fallback for the official https://api.openai.com/v1 endpoint.
	t.Setenv("OPENLEDE_EMBED_API_KEY", "")
	t.Setenv("OPENLEDE_AI_API_KEY", "sk-summarizer-secret")
	localOA := New(config.EmbeddingsConfig{Enabled: true, Provider: "openai", Endpoint: "http://127.0.0.1:8000/v1"}).(*OpenAIEmbedder)
	if localOA.APIKey != "" {
		t.Errorf("expected OPENLEDE_AI_API_KEY not to leak to custom local endpoint, got %q", localOA.APIKey)
	}
	officialOA := New(config.EmbeddingsConfig{Enabled: true, Provider: "openai"}).(*OpenAIEmbedder)
	if officialOA.APIKey != "sk-summarizer-secret" {
		t.Errorf("expected official OpenAI endpoint to fall back to OPENLEDE_AI_API_KEY, got %q", officialOA.APIKey)
	}
}

func TestOllamaEmbedderBatchedRequestAndResponse(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embed" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Model != "nomic-embed-text" {
			t.Errorf("unexpected model: %q", req.Model)
		}
		vecs := make([][]float32, len(req.Input))
		for i, text := range req.Input {
			vecs[i] = []float32{float32(len(text)), float32(i + 1)}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":      req.Model,
			"embeddings": vecs,
		})
	}))
	defer srv.Close()

	e := &OllamaEmbedder{
		Endpoint:  srv.URL,
		Model:     "nomic-embed-text",
		Client:    srv.Client(),
		BatchSize: 2,
	}
	vecs, err := e.Embed(context.Background(), []string{"alpha", "beta-2", "gamma-33"})
	if err != nil {
		t.Fatalf("OllamaEmbedder.Embed failed: %v", err)
	}
	if calls.Load() != 2 {
		t.Errorf("expected 2 batched HTTP calls for 3 inputs with batchSize=2, got %d", calls.Load())
	}
	if len(vecs) != 3 {
		t.Fatalf("expected 3 vectors, got %d", len(vecs))
	}
	if vecs[0][0] != 5 || vecs[1][0] != 6 || vecs[2][0] != 8 {
		t.Errorf("unexpected vectors: %v", vecs)
	}
}

func TestOpenAIEmbedderAuthAndIndexReordering(t *testing.T) {
	var seenAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		seenAuth = r.Header.Get("Authorization")
		// Intentionally return indices out of order to verify index-based reassembly.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"index": 1, "embedding": []float32{0, 1, 0}},
				{"index": 0, "embedding": []float32{1, 0, 0}},
			},
		})
	}))
	defer srv.Close()

	e := &OpenAIEmbedder{
		Endpoint: srv.URL + "/v1",
		Model:    "text-embedding-3-small",
		APIKey:   "secret-token",
		Client:   srv.Client(),
	}
	vecs, err := e.Embed(context.Background(), []string{"first", "second"})
	if err != nil {
		t.Fatalf("OpenAIEmbedder.Embed failed: %v", err)
	}
	if seenAuth != "Bearer secret-token" {
		t.Errorf("expected Bearer auth header, got %q", seenAuth)
	}
	if len(vecs) != 2 || vecs[0][0] != 1 || vecs[1][1] != 1 {
		t.Errorf("expected index-ordered vectors [[1 0 0] [0 1 0]], got %v", vecs)
	}

	// Official api.openai.com endpoint must reject missing API key without making an HTTP call.
	missingKey := &OpenAIEmbedder{Endpoint: "https://api.openai.com/v1", Model: "text-embedding-3-small"}
	if _, err := missingKey.Embed(context.Background(), []string{"hello"}); err == nil {
		t.Error("expected missing API key error for official OpenAI endpoint")
	}
}

func TestEmbedderRespectsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	ol := &OllamaEmbedder{Endpoint: "http://127.0.0.1:1", Model: "nomic-embed-text"}
	if _, err := ol.Embed(ctx, []string{"test"}); err == nil {
		t.Fatal("expected context error from OllamaEmbedder")
	}
	oa := &OpenAIEmbedder{Endpoint: "http://127.0.0.1:1/v1", Model: "embed"}
	if _, err := oa.Embed(ctx, []string{"test"}); err == nil {
		t.Fatal("expected context error from OpenAIEmbedder")
	}
}

func TestCosineSimilarityEncodeDecodeAndAverage(t *testing.T) {
	a := []float32{1, 0, 0}
	b := []float32{0, 1, 0}
	c := []float32{0.8, 0.6, 0}

	if got := CosineSimilarity(a, a); math.Abs(got-1.0) > 1e-6 {
		t.Errorf("expected cosine(a, a) == 1, got %v", got)
	}
	if got := CosineSimilarity(a, b); math.Abs(got) > 1e-6 {
		t.Errorf("expected cosine(a, b) == 0, got %v", got)
	}
	if got := CosineSimilarity(a, c); math.Abs(got-0.8) > 1e-6 {
		t.Errorf("expected cosine(a, c) == 0.8, got %v", got)
	}
	if got := CosineSimilarity(a, []float32{1, 0}); got != 0 {
		t.Errorf("expected 0 for mismatched lengths, got %v", got)
	}
	if got := CosineSimilarity([]float32{0, 0}, []float32{1, 0}); got != 0 {
		t.Errorf("expected 0 for zero-norm vector, got %v", got)
	}

	orig := []float32{-1.25, 0, 0.5, 3.1415927}
	blob := EncodeVector(orig)
	if len(blob) != len(orig)*4 {
		t.Fatalf("expected %d bytes, got %d", len(orig)*4, len(blob))
	}
	decoded, err := DecodeVector(blob)
	if err != nil {
		t.Fatalf("DecodeVector failed: %v", err)
	}
	if len(decoded) != len(orig) {
		t.Fatalf("decoded length mismatch: %d vs %d", len(decoded), len(orig))
	}
	for i := range orig {
		if decoded[i] != orig[i] {
			t.Errorf("decoded[%d] = %v, want %v", i, decoded[i], orig[i])
		}
	}
	if _, err := DecodeVector([]byte{1, 2, 3}); err == nil {
		t.Error("expected error for malformed blob length")
	}

	avg := AverageVectors([][]float32{{1, 0}, {0, 1}})
	want := float32(1 / math.Sqrt(2))
	if len(avg) != 2 || math.Abs(float64(avg[0]-want)) > 1e-5 || math.Abs(float64(avg[1]-want)) > 1e-5 {
		t.Errorf("unexpected normalized average vector: %v", avg)
	}

	// Whitespace-padded short excerpt must not replace a longer cleaned fullText.
	gotText := ArticleText("Headline", "   short\t\n   excerpt   ", "Longer cleaned full article body text.")
	if gotText != "Headline Longer cleaned full article body text." {
		t.Errorf("unexpected ArticleText: %q", gotText)
	}
}

func TestOpenAIEmbedderRedactsSecretsInErrors(t *testing.T) {
	const secretKey = "custom-embed-secret-token-445566"
	padding := strings.Repeat("a", 180)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Echo the secret past the 180-byte mark so truncation at 200 runes would split it if unredacted.
		http.Error(w, fmt.Sprintf(`{"error":{"message":"%s rejected %s"}}`, padding, secretKey), http.StatusUnauthorized)
	}))
	defer srv.Close()

	emb := &OpenAIEmbedder{
		Endpoint: srv.URL,
		Model:    "text-embedding-3-small",
		APIKey:   secretKey,
		Client:   srv.Client(),
	}
	_, err := emb.Embed(context.Background(), []string{"hello"})
	if err == nil {
		t.Fatal("expected HTTP 401 error from OpenAIEmbedder")
	}
	if strings.Contains(err.Error(), secretKey) || strings.Contains(err.Error(), "custom-embed-secret") {
		t.Fatalf("OpenAIEmbedder error leaked secret key: %v", err)
	}

	uErr := sanitizeURLError(&url.Error{
		Op:  "Post",
		URL: "https://alice:topsecret@embed.local:11434/api/embed?key=mysecret",
		Err: fmt.Errorf("connection refused"),
	})
	if strings.Contains(uErr.Error(), "topsecret") || strings.Contains(uErr.Error(), "mysecret") {
		t.Fatalf("sanitizeURLError leaked credentials: %v", uErr)
	}
}
