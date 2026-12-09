package embed

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/ingest"
)

const (
	defaultBatchSize    = 32
	defaultArticleRunes = 1600
	maxResponseBytes    = 16 << 20 // 16 MiB cap for batched embedding responses
)

// Embedder computes dense vector embeddings for input texts.
type Embedder interface {
	Name() string
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// New creates the configured Embedder, or returns nil when embeddings are disabled.
func New(cfg config.EmbeddingsConfig) Embedder {
	if !cfg.Enabled {
		return nil
	}

	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	client := &http.Client{Timeout: timeout}

	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	model := strings.TrimSpace(cfg.Model)
	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))

	switch provider {
	case "", "ollama":
		if endpoint == "" {
			endpoint = "http://127.0.0.1:11434"
		}
		if model == "" {
			model = "nomic-embed-text"
		}
		return &OllamaEmbedder{
			Endpoint:  endpoint,
			Model:     model,
			Client:    client,
			BatchSize: defaultBatchSize,
		}
	case "openai":
		if endpoint == "" {
			endpoint = "https://api.openai.com/v1"
		}
		if model == "" {
			model = "text-embedding-3-small"
		}
		apiKeyEnv := strings.TrimSpace(cfg.APIKeyEnv)
		if apiKeyEnv == "" {
			apiKeyEnv = "OPENLEDE_EMBED_API_KEY"
		}
		apiKey := os.Getenv(apiKeyEnv)
		// Only fall back to OPENLEDE_AI_API_KEY for the official OpenAI HTTPS endpoint when
		// using the default env var name, avoiding leaking a cloud summarizer key to local/other hosts.
		if apiKey == "" && apiKeyEnv == "OPENLEDE_EMBED_API_KEY" && isOfficialOpenAIEndpoint(endpoint) {
			apiKey = os.Getenv("OPENLEDE_AI_API_KEY")
		}
		return &OpenAIEmbedder{
			Endpoint:  endpoint,
			Model:     model,
			APIKey:    apiKey,
			Client:    client,
			BatchSize: defaultBatchSize,
		}
	case "none", "off", "disabled":
		return nil
	default:
		log.Printf("warning: unknown embeddings provider %q; embeddings disabled", cfg.Provider)
		return nil
	}
}

// --- Ollama (/api/embed) ---

// OllamaEmbedder calls Ollama's /api/embed endpoint.
type OllamaEmbedder struct {
	Endpoint  string
	Model     string
	Client    *http.Client
	BatchSize int
}

func (o *OllamaEmbedder) Name() string {
	model := strings.TrimSpace(o.Model)
	if model == "" {
		model = "nomic-embed-text"
	}
	return "ollama:" + model
}

func (o *OllamaEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	endpoint := strings.TrimRight(strings.TrimSpace(o.Endpoint), "/")
	if endpoint == "" {
		endpoint = "http://127.0.0.1:11434"
	}
	model := strings.TrimSpace(o.Model)
	if model == "" {
		model = "nomic-embed-text"
	}
	client := o.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	batchSize := o.BatchSize
	if batchSize <= 0 {
		batchSize = defaultBatchSize
	}

	out := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += batchSize {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		end := start + batchSize
		if end > len(texts) {
			end = len(texts)
		}
		batch := sanitizeInputs(texts[start:end])
		payload := map[string]any{
			"model": model,
			"input": batch,
		}
		body, err := postJSON(ctx, client, endpoint+"/api/embed", nil, payload)
		if err != nil {
			return nil, err
		}
		var resp struct {
			Embeddings [][]float32 `json:"embeddings"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, fmt.Errorf("decode ollama embed response: %w", err)
		}
		if len(resp.Embeddings) != len(batch) {
			return nil, fmt.Errorf("ollama embed returned %d vectors for %d inputs", len(resp.Embeddings), len(batch))
		}
		for i, vec := range resp.Embeddings {
			if err := validateVector(vec); err != nil {
				return nil, fmt.Errorf("ollama embed vector %d: %w", start+i, err)
			}
			out = append(out, vec)
		}
	}
	return out, nil
}

// --- OpenAI-Compatible (/v1/embeddings) ---

// OpenAIEmbedder calls an OpenAI-compatible /embeddings endpoint (e.g. https://api.openai.com/v1/embeddings).
type OpenAIEmbedder struct {
	Endpoint  string
	Model     string
	APIKey    string
	Client    *http.Client
	BatchSize int
}

func (o *OpenAIEmbedder) Name() string {
	model := strings.TrimSpace(o.Model)
	if model == "" {
		model = "text-embedding-3-small"
	}
	return "openai:" + model
}

func (o *OpenAIEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	endpoint := strings.TrimRight(strings.TrimSpace(o.Endpoint), "/")
	if endpoint == "" {
		endpoint = "https://api.openai.com/v1"
	}
	if o.APIKey == "" && isOfficialOpenAIEndpoint(endpoint) {
		return nil, fmt.Errorf("missing API key env var for openai embeddings provider")
	}
	model := strings.TrimSpace(o.Model)
	if model == "" {
		model = "text-embedding-3-small"
	}
	client := o.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	batchSize := o.BatchSize
	if batchSize <= 0 {
		batchSize = defaultBatchSize
	}

	var headers map[string]string
	if o.APIKey != "" {
		headers = map[string]string{"Authorization": "Bearer " + o.APIKey}
	}

	out := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += batchSize {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		end := start + batchSize
		if end > len(texts) {
			end = len(texts)
		}
		batch := sanitizeInputs(texts[start:end])
		payload := map[string]any{
			"model": model,
			"input": batch,
		}
		body, err := postJSON(ctx, client, endpoint+"/embeddings", headers, payload)
		if err != nil {
			return nil, err
		}
		var resp struct {
			Data []struct {
				Index     int       `json:"index"`
				Embedding []float32 `json:"embedding"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, fmt.Errorf("decode openai embeddings response: %w", err)
		}
		if len(resp.Data) != len(batch) {
			return nil, fmt.Errorf("openai embeddings returned %d vectors for %d inputs", len(resp.Data), len(batch))
		}
		ordered := make([][]float32, len(batch))
		seen := make([]bool, len(batch))
		for _, item := range resp.Data {
			if item.Index < 0 || item.Index >= len(batch) {
				return nil, fmt.Errorf("openai embeddings returned out-of-range index %d", item.Index)
			}
			if seen[item.Index] {
				return nil, fmt.Errorf("openai embeddings returned duplicate index %d", item.Index)
			}
			if err := validateVector(item.Embedding); err != nil {
				return nil, fmt.Errorf("openai embeddings vector %d: %w", start+item.Index, err)
			}
			seen[item.Index] = true
			ordered[item.Index] = item.Embedding
		}
		out = append(out, ordered...)
	}
	return out, nil
}

func isOfficialOpenAIEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Hostname(), "api.openai.com")
}

func sanitizeInputs(texts []string) []string {
	out := make([]string, len(texts))
	for i, t := range texts {
		clean := ingest.CleanWhitespace(t)
		if clean == "" {
			clean = " "
		}
		out[i] = ingest.Truncate(clean, defaultArticleRunes)
	}
	return out
}

func validateVector(v []float32) error {
	if len(v) == 0 {
		return errors.New("empty embedding vector")
	}
	for _, f := range v {
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			return errors.New("non-finite value in embedding vector")
		}
	}
	return nil
}

func postJSON(ctx context.Context, client *http.Client, endpoint string, headers map[string]string, payload any) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, sanitizeURLError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, sanitizeURLError(err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		body := redactHeaderSecrets(string(data), headers)
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, ingest.Truncate(body, 200))
	}
	return data, nil
}

func redactHeaderSecrets(body string, headers map[string]string) string {
	for k, v := range headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk != "authorization" && !strings.Contains(lk, "key") && !strings.Contains(lk, "token") && !strings.Contains(lk, "secret") {
			continue
		}
		val := strings.TrimSpace(v)
		if strings.HasPrefix(strings.ToLower(val), "bearer ") {
			val = strings.TrimSpace(val[len("bearer "):])
		} else if strings.HasPrefix(strings.ToLower(val), "basic ") {
			val = strings.TrimSpace(val[len("basic "):])
		}
		if len(val) >= 6 {
			body = strings.ReplaceAll(body, val, "[REDACTED]")
		}
	}
	return body
}

// sanitizeURLError strips userinfo and query strings from *url.Error so credentials can never leak into logs.
func sanitizeURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		if u, parseErr := url.Parse(ue.URL); parseErr == nil {
			changed := false
			if u.User != nil {
				u.User = nil
				changed = true
			}
			if u.RawQuery != "" {
				u.RawQuery = "REDACTED"
				changed = true
			}
			if changed {
				ue.URL = u.String()
			}
		}
	}
	return err
}

// --- Vector Math, Compact Float32 Blob Encoding & Text Builders ---

// CosineSimilarity computes the cosine similarity between two equal-length vectors in [-1, 1].
// Returns 0 for empty, mismatched-length, zero-norm, or non-finite inputs.
func CosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		fa := float64(a[i])
		fb := float64(b[i])
		dot += fa * fb
		normA += fa * fa
		normB += fb * fb
	}
	if normA <= 0 || normB <= 0 {
		return 0
	}
	sim := dot / (math.Sqrt(normA) * math.Sqrt(normB))
	if math.IsNaN(sim) || math.IsInf(sim, 0) {
		return 0
	}
	if sim > 1 {
		return 1
	}
	if sim < -1 {
		return -1
	}
	return sim
}

// EncodeVector serializes a float32 slice as a compact little-endian IEEE 754 byte slice (4 bytes/element).
func EncodeVector(v []float32) []byte {
	if len(v) == 0 {
		return nil
	}
	buf := make([]byte, len(v)*4)
	for i, f := range v {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(f))
	}
	return buf
}

// DecodeVector deserializes a compact little-endian float32 byte slice produced by EncodeVector.
func DecodeVector(b []byte) ([]float32, error) {
	if len(b) == 0 {
		return nil, nil
	}
	if len(b)%4 != 0 {
		return nil, fmt.Errorf("invalid float32 blob length %d (not divisible by 4)", len(b))
	}
	n := len(b) / 4
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		f := math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
		if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
			return nil, fmt.Errorf("invalid non-finite float32 at index %d", i)
		}
		out[i] = f
	}
	return out, nil
}

// AverageVectors computes the L2-normalized centroid of vectors sharing the first non-empty vector's dimension.
func AverageVectors(vecs [][]float32) []float32 {
	var dim int
	for _, v := range vecs {
		if len(v) > 0 {
			dim = len(v)
			break
		}
	}
	if dim == 0 {
		return nil
	}
	sum := make([]float64, dim)
	count := 0
	for _, v := range vecs {
		if len(v) != dim {
			continue
		}
		for i, f := range v {
			sum[i] += float64(f)
		}
		count++
	}
	if count == 0 {
		return nil
	}
	var normSq float64
	for i := range sum {
		sum[i] /= float64(count)
		normSq += sum[i] * sum[i]
	}
	norm := math.Sqrt(normSq)
	out := make([]float32, dim)
	if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
		return nil
	}
	for i := range sum {
		out[i] = float32(sum[i] / norm)
	}
	return out
}

// ArticleText builds a bounded semantic representation of an article for embedding.
func ArticleText(title, excerpt, fullText string) string {
	title = ingest.CleanWhitespace(title)
	body := ingest.CleanWhitespace(fullText)
	cleanExcerpt := ingest.CleanWhitespace(excerpt)
	if len(body) < len(cleanExcerpt) {
		body = cleanExcerpt
	}
	switch {
	case title == "":
		return ingest.Truncate(body, defaultArticleRunes)
	case body == "":
		return ingest.Truncate(title, defaultArticleRunes)
	default:
		return ingest.Truncate(title+"\n\n"+body, defaultArticleRunes)
	}
}

// InterestText builds a concise semantic description of an interest node for embedding.
func InterestText(path string, keywords []string) string {
	path = ingest.CleanWhitespace(path)
	clean := make([]string, 0, len(keywords))
	for _, kw := range keywords {
		if s := ingest.CleanWhitespace(kw); s != "" {
			clean = append(clean, s)
		}
	}
	if len(clean) == 0 {
		return path
	}
	if path == "" {
		return strings.Join(clean, ", ")
	}
	return path + ": " + strings.Join(clean, ", ")
}

// TextHash returns a deterministic SHA-256 hex digest of s for cache invalidation.
func TextHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
