package summarize

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jcucci/openlede/internal/config"
)

const (
	defaultOllamaEndpoint    = "http://127.0.0.1:11434"
	defaultOllamaModel       = "llama3.2"
	defaultOpenAIEndpoint    = "https://api.openai.com/v1"
	defaultOpenAIModel       = "gpt-6-luna"
	defaultGeminiEndpoint    = "https://generativelanguage.googleapis.com/v1beta"
	defaultGeminiModel       = "gemini-3.5-flash-lite"
	defaultAnthropicEndpoint = "https://api.anthropic.com"
	defaultAnthropicModel    = "claude-haiku-5-5"
	anthropicAPIVersion      = "2023-06-01"
)

var defaultLLMHTTPClient = &http.Client{Timeout: 45 * time.Second}

// NormalizeProvider normalizes an LLM provider name and maps aliases (e.g. "claude" -> "anthropic").
func NormalizeProvider(raw string) string {
	return normalizeProviderAlias(raw)
}

// IsSupportedLLMProvider reports whether provider is one of the 4 supported LLM backends
// ("ollama", "openai", "gemini", or "anthropic" / "claude").
func IsSupportedLLMProvider(raw string) bool {
	switch NormalizeProvider(raw) {
	case "ollama", "openai", "gemini", "anthropic":
		return true
	default:
		return false
	}
}

// DefaultEndpoint returns the default API endpoint for a supported LLM provider.
func DefaultEndpoint(provider string) string {
	switch NormalizeProvider(provider) {
	case "ollama":
		return defaultOllamaEndpoint
	case "openai":
		return defaultOpenAIEndpoint
	case "gemini":
		return defaultGeminiEndpoint
	case "anthropic":
		return defaultAnthropicEndpoint
	default:
		return ""
	}
}

func normalizeGeminiModel(raw string) string {
	m := strings.TrimSpace(raw)
	if len(m) >= len("models/") && strings.EqualFold(m[:len("models/")], "models/") {
		m = strings.TrimSpace(m[len("models/"):])
	}
	if m == "" {
		return defaultGeminiModel
	}
	return m
}

func anthropicDisableThinking(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "claude-haiku-5")
}

// DefaultModel returns the default model identifier for a supported LLM provider.
func DefaultModel(provider string) string {
	switch NormalizeProvider(provider) {
	case "ollama":
		return defaultOllamaModel
	case "openai":
		return defaultOpenAIModel
	case "gemini":
		return defaultGeminiModel
	case "anthropic":
		return defaultAnthropicModel
	default:
		return ""
	}
}

// JSONCompletionRequest describes a single system+user LLM call expecting a JSON response.
type JSONCompletionRequest struct {
	SystemPrompt       string
	UserPrompt         string
	AnthropicMaxTokens int // optional; defaults to 2048 when <= 0
}

// JSONCompletionResponse holds the raw text returned by the LLM alongside billed token usage.
type JSONCompletionResponse struct {
	Text             string
	Provider         string
	PromptTokens     int
	CompletionTokens int
	CostUSD          float64
	CostKnown        bool
}

// JSONCompleterConfig configures a shared JSONCompleter across ollama, openai, gemini, and anthropic.
type JSONCompleterConfig struct {
	Provider       string
	Endpoint       string
	Model          string
	APIKeyEnv      string
	TimeoutSeconds int
	Pricing        map[string]config.ModelPricing
}

// JSONCompleter invokes a configured LLM provider for a single structured JSON completion,
// reusing shared HTTP transport, auth headers, URL error sanitization, usage extraction,
// and PricingRegistry cost estimation.
type JSONCompleter struct {
	Provider string
	Endpoint string
	Model    string
	APIKey   string
	Client   *http.Client
	Pricing  *PricingRegistry
}

// NewJSONCompleter creates a JSONCompleter with provider-appropriate defaults.
// Returns nil if cfg.Provider is not a supported LLM provider.
func NewJSONCompleter(cfg JSONCompleterConfig) *JSONCompleter {
	provider := NormalizeProvider(cfg.Provider)
	if !IsSupportedLLMProvider(provider) {
		return nil
	}
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		endpoint = DefaultEndpoint(provider)
	}
	model := strings.TrimSpace(cfg.Model)
	if provider == "gemini" {
		model = normalizeGeminiModel(model)
	} else if model == "" {
		model = DefaultModel(provider)
	}
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	apiKeyEnv := strings.TrimSpace(cfg.APIKeyEnv)
	if apiKeyEnv == "" {
		apiKeyEnv = "OPENLEDE_AI_API_KEY"
	}
	var apiKey string
	if provider != "ollama" {
		apiKey = os.Getenv(apiKeyEnv)
	}
	return &JSONCompleter{
		Provider: provider,
		Endpoint: endpoint,
		Model:    model,
		APIKey:   apiKey,
		Client:   &http.Client{Timeout: timeout},
		Pricing:  NewPricingRegistry(cfg.Pricing),
	}
}

func (c *JSONCompleter) resolvedProvider() string {
	return NormalizeProvider(c.Provider)
}

func (c *JSONCompleter) resolvedModel() string {
	prov := c.resolvedProvider()
	if prov == "gemini" {
		return normalizeGeminiModel(c.Model)
	}
	if model := strings.TrimSpace(c.Model); model != "" {
		return model
	}
	return DefaultModel(prov)
}

// Name returns the normalized "provider:model" identity for this completer.
func (c *JSONCompleter) Name() string {
	prov := c.resolvedProvider()
	if prov == "" {
		return ""
	}
	return prov + ":" + c.resolvedModel()
}

// CompleteJSON sends a single JSON-mode chat/generation request to the configured provider
// and returns the raw text alongside extracted token usage and estimated USD cost.
func (c *JSONCompleter) CompleteJSON(ctx context.Context, req JSONCompletionRequest) (JSONCompletionResponse, error) {
	switch c.resolvedProvider() {
	case "ollama":
		return callOllamaJSON(ctx, c.Client, c.Endpoint, c.resolvedModel(), c.Pricing, req)
	case "openai":
		return callOpenAIJSON(ctx, c.Client, c.Endpoint, c.resolvedModel(), c.APIKey, c.Pricing, req)
	case "gemini":
		return callGeminiJSON(ctx, c.Client, c.Endpoint, c.resolvedModel(), c.APIKey, c.Pricing, req)
	case "anthropic":
		return callAnthropicJSON(ctx, c.Client, c.Endpoint, c.resolvedModel(), c.APIKey, c.Pricing, req)
	default:
		return JSONCompletionResponse{}, fmt.Errorf("unsupported llm provider %q", c.Provider)
	}
}

func effectiveLLMClient(client *http.Client) *http.Client {
	if client != nil {
		return client
	}
	return defaultLLMHTTPClient
}

func callOllamaJSON(ctx context.Context, client *http.Client, endpoint, model string, pricing *PricingRegistry, req JSONCompletionRequest) (JSONCompletionResponse, error) {
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if endpoint == "" {
		endpoint = defaultOllamaEndpoint
	}
	model = strings.TrimSpace(model)
	if model == "" {
		model = defaultOllamaModel
	}
	payload := map[string]any{
		"model":  model,
		"stream": false,
		"format": "json",
		"messages": []map[string]string{
			{"role": "system", "content": req.SystemPrompt},
			{"role": "user", "content": req.UserPrompt},
		},
	}
	body, err := postJSON(ctx, effectiveLLMClient(client), endpoint+"/api/chat", nil, payload)
	if err != nil {
		return JSONCompletionResponse{}, err
	}
	var resp struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		PromptEvalCount *int `json:"prompt_eval_count"`
		EvalCount       *int `json:"eval_count"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return JSONCompletionResponse{}, err
	}
	var promptTokens, completionTokens int
	if resp.PromptEvalCount != nil && *resp.PromptEvalCount > 0 {
		promptTokens = *resp.PromptEvalCount
	}
	if resp.EvalCount != nil && *resp.EvalCount > 0 {
		completionTokens = *resp.EvalCount
	}
	hasUsage := (resp.PromptEvalCount != nil || resp.EvalCount != nil) && (promptTokens > 0 || completionTokens > 0)
	costUSD, costKnown := pricing.EstimateCost("ollama", model, promptTokens, completionTokens, hasUsage)

	return JSONCompletionResponse{
		Text:             resp.Message.Content,
		Provider:         "ollama:" + model,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		CostUSD:          costUSD,
		CostKnown:        costKnown,
	}, nil
}

func callOpenAIJSON(ctx context.Context, client *http.Client, endpoint, model, apiKey string, pricing *PricingRegistry, req JSONCompletionRequest) (JSONCompletionResponse, error) {
	if apiKey == "" {
		return JSONCompletionResponse{}, fmt.Errorf("missing API key env var for openai provider")
	}
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if endpoint == "" {
		endpoint = defaultOpenAIEndpoint
	}
	model = strings.TrimSpace(model)
	if model == "" {
		model = defaultOpenAIModel
	}
	payload := map[string]any{
		"model": model,
		"response_format": map[string]string{
			"type": "json_object",
		},
		"messages": []map[string]string{
			{"role": "system", "content": req.SystemPrompt},
			{"role": "user", "content": req.UserPrompt},
		},
	}
	headers := map[string]string{"Authorization": "Bearer " + apiKey}
	body, err := postJSON(ctx, effectiveLLMClient(client), endpoint+"/chat/completions", headers, payload)
	if err != nil {
		return JSONCompletionResponse{}, err
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return JSONCompletionResponse{}, err
	}
	var promptTokens, completionTokens int
	if resp.Usage != nil {
		if resp.Usage.PromptTokens > 0 {
			promptTokens = resp.Usage.PromptTokens
		}
		if resp.Usage.CompletionTokens > 0 {
			completionTokens = resp.Usage.CompletionTokens
		}
	}
	hasUsage := resp.Usage != nil && (promptTokens > 0 || completionTokens > 0)
	costUSD, costKnown := pricing.EstimateCost("openai", model, promptTokens, completionTokens, hasUsage)

	out := JSONCompletionResponse{
		Provider:         "openai:" + model,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		CostUSD:          costUSD,
		CostKnown:        costKnown,
	}
	if len(resp.Choices) == 0 {
		return out, fmt.Errorf("no choices in openai response")
	}
	out.Text = resp.Choices[0].Message.Content
	return out, nil
}

func callGeminiJSON(ctx context.Context, client *http.Client, endpoint, model, apiKey string, pricing *PricingRegistry, req JSONCompletionRequest) (JSONCompletionResponse, error) {
	if apiKey == "" {
		return JSONCompletionResponse{}, fmt.Errorf("missing API key env var for gemini provider")
	}
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if endpoint == "" {
		endpoint = defaultGeminiEndpoint
	}
	model = normalizeGeminiModel(model)
	// Pass API key via header (never in URL query string) so transport errors never leak secrets.
	reqURL := fmt.Sprintf("%s/models/%s:generateContent", endpoint, url.PathEscape(model))
	payload := map[string]any{
		"systemInstruction": map[string]any{
			"parts": []map[string]string{{"text": req.SystemPrompt}},
		},
		"contents": []map[string]any{
			{"role": "user", "parts": []map[string]string{{"text": req.UserPrompt}}},
		},
		"generationConfig": map[string]any{
			"responseMimeType": "application/json",
		},
	}
	headers := map[string]string{"x-goog-api-key": apiKey}
	body, err := postJSON(ctx, effectiveLLMClient(client), reqURL, headers, payload)
	if err != nil {
		return JSONCompletionResponse{}, err
	}
	var resp struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text    string `json:"text"`
					Thought bool   `json:"thought"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
		UsageMetadata *struct {
			PromptTokenCount     int `json:"promptTokenCount"`
			CandidatesTokenCount int `json:"candidatesTokenCount"`
			ThoughtsTokenCount   int `json:"thoughtsTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return JSONCompletionResponse{}, err
	}
	var promptTokens, completionTokens int
	if resp.UsageMetadata != nil {
		if resp.UsageMetadata.PromptTokenCount > 0 {
			promptTokens = resp.UsageMetadata.PromptTokenCount
		}
		if resp.UsageMetadata.CandidatesTokenCount > 0 {
			completionTokens += resp.UsageMetadata.CandidatesTokenCount
		}
		if resp.UsageMetadata.ThoughtsTokenCount > 0 {
			completionTokens += resp.UsageMetadata.ThoughtsTokenCount
		}
	}
	hasUsage := resp.UsageMetadata != nil && (promptTokens > 0 || completionTokens > 0)
	costUSD, costKnown := pricing.EstimateCost("gemini", model, promptTokens, completionTokens, hasUsage)

	out := JSONCompletionResponse{
		Provider:         "gemini:" + model,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		CostUSD:          costUSD,
		CostKnown:        costKnown,
	}
	if len(resp.Candidates) == 0 || len(resp.Candidates[0].Content.Parts) == 0 {
		return out, fmt.Errorf("empty gemini response")
	}
	var textBuf strings.Builder
	for _, part := range resp.Candidates[0].Content.Parts {
		if part.Thought || part.Text == "" {
			continue
		}
		textBuf.WriteString(part.Text)
	}
	rawText := strings.TrimSpace(textBuf.String())
	if rawText == "" {
		return out, fmt.Errorf("empty gemini response")
	}
	out.Text = rawText
	return out, nil
}

func callAnthropicJSON(ctx context.Context, client *http.Client, endpoint, model, apiKey string, pricing *PricingRegistry, req JSONCompletionRequest) (JSONCompletionResponse, error) {
	if apiKey == "" {
		return JSONCompletionResponse{}, fmt.Errorf("missing API key env var for anthropic provider")
	}
	model = strings.TrimSpace(model)
	if model == "" {
		model = defaultAnthropicModel
	}
	maxTokens := req.AnthropicMaxTokens
	if maxTokens <= 0 {
		maxTokens = 2048
	}
	reqURL := anthropicMessagesURL(endpoint)
	payload := map[string]any{
		"model":      model,
		"max_tokens": maxTokens,
		"system":     req.SystemPrompt,
		"messages": []map[string]string{
			{"role": "user", "content": req.UserPrompt},
		},
	}
	if anthropicDisableThinking(model) {
		payload["thinking"] = map[string]string{"type": "disabled"}
	}
	headers := map[string]string{
		"x-api-key":         apiKey,
		"anthropic-version": anthropicAPIVersion,
	}
	body, err := postJSON(ctx, effectiveLLMClient(client), reqURL, headers, payload)
	if err != nil {
		return JSONCompletionResponse{}, err
	}
	var resp struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage *struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return JSONCompletionResponse{}, err
	}
	var promptTokens, completionTokens int
	if resp.Usage != nil {
		if resp.Usage.InputTokens > 0 {
			promptTokens = resp.Usage.InputTokens
		}
		if resp.Usage.OutputTokens > 0 {
			completionTokens = resp.Usage.OutputTokens
		}
	}
	hasUsage := resp.Usage != nil && (promptTokens > 0 || completionTokens > 0)
	costUSD, costKnown := pricing.EstimateCost("anthropic", model, promptTokens, completionTokens, hasUsage)

	out := JSONCompletionResponse{
		Provider:         "anthropic:" + model,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		CostUSD:          costUSD,
		CostKnown:        costKnown,
	}
	var textBuf strings.Builder
	for _, block := range resp.Content {
		if (block.Type == "text" || block.Type == "") && block.Text != "" {
			textBuf.WriteString(block.Text)
		}
	}
	rawText := strings.TrimSpace(textBuf.String())
	if rawText == "" {
		return out, fmt.Errorf("empty anthropic response")
	}
	out.Text = rawText
	return out, nil
}
