package summarize

import (
	"math"
	"regexp"
	"strings"

	"github.com/jcucci/openlede/internal/config"
)

// defaultModelPricing holds built-in USD-per-1M-token rates for common cloud LLM models.
// Local providers ("ollama" and "extractive") are handled separately as $0.00.
var defaultModelPricing = map[string]config.ModelPricing{
	// OpenAI (current)
	"gpt-6-luna":    {InputPer1M: 0.10, OutputPer1M: 0.50},
	"gpt-6.1-terra": {InputPer1M: 1.00, OutputPer1M: 5.00},
	"gpt-6.2-sol":   {InputPer1M: 2.00, OutputPer1M: 10.00},
	"gpt-6.3-astra": {InputPer1M: 8.00, OutputPer1M: 40.00},
	"gpt-5.4-nano":  {InputPer1M: 0.20, OutputPer1M: 1.25},
	"gpt-5.4-mini":  {InputPer1M: 0.75, OutputPer1M: 4.50},
	"gpt-5.4":       {InputPer1M: 2.50, OutputPer1M: 15.00},
	// OpenAI (legacy / deprecated)
	"gpt-5-nano":   {InputPer1M: 0.05, OutputPer1M: 0.40},
	"gpt-5-mini":   {InputPer1M: 0.25, OutputPer1M: 2.00},
	"gpt-5":        {InputPer1M: 1.25, OutputPer1M: 10.00},
	"gpt-4.1-nano": {InputPer1M: 0.10, OutputPer1M: 0.40},
	"gpt-4.1-mini": {InputPer1M: 0.40, OutputPer1M: 1.60},
	"gpt-4.1":      {InputPer1M: 2.00, OutputPer1M: 8.00},
	"gpt-4o-mini":  {InputPer1M: 0.15, OutputPer1M: 0.60},
	"gpt-4o":       {InputPer1M: 2.50, OutputPer1M: 10.00},
	"o4-mini":      {InputPer1M: 1.10, OutputPer1M: 4.40},
	"o3-mini":      {InputPer1M: 1.10, OutputPer1M: 4.40},

	// Google Gemini (current)
	"gemini-3.5-flash-lite": {InputPer1M: 0.30, OutputPer1M: 2.50},
	"gemini-3.1-flash-lite": {InputPer1M: 0.25, OutputPer1M: 1.50},
	"gemini-3-flash":        {InputPer1M: 0.50, OutputPer1M: 3.00},
	"gemini-3.8-flash":      {InputPer1M: 1.50, OutputPer1M: 7.50}, // standard rate ($0.75/$3.75 intro through 2026-12-31)
	"gemini-3-pro":          {InputPer1M: 2.00, OutputPer1M: 12.00},
	"gemini-3.1-pro":        {InputPer1M: 2.00, OutputPer1M: 12.00},
	"gemini-4-hydrogen":     {InputPer1M: 1.50, OutputPer1M: 7.50},
	"gemini-4-neon":         {InputPer1M: 3.00, OutputPer1M: 15.00},
	"gemini-4-carbon":       {InputPer1M: 4.00, OutputPer1M: 20.00},
	// Google Gemini (legacy / deprecated)
	"gemini-2.5-flash":      {InputPer1M: 0.30, OutputPer1M: 2.50},
	"gemini-2.5-flash-lite": {InputPer1M: 0.10, OutputPer1M: 0.40},
	"gemini-2.5-pro":        {InputPer1M: 1.25, OutputPer1M: 10.00},
	"gemini-2.0-flash":      {InputPer1M: 0.10, OutputPer1M: 0.40},
	"gemini-2.0-flash-lite": {InputPer1M: 0.075, OutputPer1M: 0.30},
	"gemini-1.5-flash":      {InputPer1M: 0.075, OutputPer1M: 0.30},
	"gemini-1.5-pro":        {InputPer1M: 1.25, OutputPer1M: 5.00},

	// Anthropic Claude (current)
	"claude-haiku-5-5":  {InputPer1M: 0.10, OutputPer1M: 0.50},
	"claude-sonnet-5-5": {InputPer1M: 2.00, OutputPer1M: 10.00},
	"claude-opus-5-5":   {InputPer1M: 4.00, OutputPer1M: 20.00},
	"claude-fable-5-2":  {InputPer1M: 8.00, OutputPer1M: 40.00},
	// Anthropic Claude (legacy)
	"claude-opus-4-7":   {InputPer1M: 5.00, OutputPer1M: 25.00},
	"claude-haiku-4-5":  {InputPer1M: 1.00, OutputPer1M: 5.00},
	"claude-sonnet-4-6": {InputPer1M: 3.00, OutputPer1M: 15.00},
	"claude-sonnet-4-5": {InputPer1M: 3.00, OutputPer1M: 15.00},
	"claude-sonnet-4-0": {InputPer1M: 3.00, OutputPer1M: 15.00},
	"claude-sonnet-4":   {InputPer1M: 3.00, OutputPer1M: 15.00},
	"claude-opus-4-6":   {InputPer1M: 5.00, OutputPer1M: 25.00},
	"claude-opus-4-5":   {InputPer1M: 5.00, OutputPer1M: 25.00},
	"claude-opus-4-1":   {InputPer1M: 15.00, OutputPer1M: 75.00},
	"claude-opus-4-0":   {InputPer1M: 15.00, OutputPer1M: 75.00},
	"claude-opus-4":     {InputPer1M: 15.00, OutputPer1M: 75.00},
	"claude-3-7-sonnet": {InputPer1M: 3.00, OutputPer1M: 15.00},
	"claude-3-5-sonnet": {InputPer1M: 3.00, OutputPer1M: 15.00},
	"claude-3-5-haiku":  {InputPer1M: 0.80, OutputPer1M: 4.00},
	"claude-3-haiku":    {InputPer1M: 0.25, OutputPer1M: 1.25},
}

var reModelSnapshotSuffix = regexp.MustCompile(`(?:-(?:latest|exp|preview)|-(?:preview-)?\d{4}-\d{2}-\d{2}|-preview-\d{2}-\d{2}|-\d{8})$`)

// SplitProviderModel splits a summarizer provider identity such as "gemini:gemini-3.5-flash-lite"
// or "ollama:llama3.2:latest" into its normalized provider name and model identifier.
func SplitProviderModel(providerSpec string) (provider, model string) {
	s := strings.TrimSpace(providerSpec)
	if s == "" {
		return "", ""
	}
	prov, mod, ok := strings.Cut(s, ":")
	if !ok {
		return strings.ToLower(s), ""
	}
	return strings.ToLower(strings.TrimSpace(prov)), strings.TrimSpace(mod)
}

// PricingRegistry resolves USD-per-1M-token rates using user overrides first,
// then built-in defaults (including $0 for ollama and extractive).
type PricingRegistry struct {
	overrides map[string]config.ModelPricing
}

var defaultPricingRegistry = &PricingRegistry{}

// DefaultPricingRegistry returns a registry backed solely by built-in model rates.
func DefaultPricingRegistry() *PricingRegistry {
	return defaultPricingRegistry
}

func normalizeProviderAlias(provider string) string {
	prov := strings.ToLower(strings.TrimSpace(provider))
	if prov == "claude" {
		return "anthropic"
	}
	return prov
}

func normalizePricingKey(raw string) (string, bool) {
	key := strings.ToLower(strings.TrimSpace(raw))
	if key == "" {
		return "", false
	}
	if prov, mod, ok := strings.Cut(key, ":"); ok {
		rawProv := strings.TrimSpace(prov)
		prov = normalizeProviderAlias(rawProv)
		mod = strings.TrimPrefix(strings.TrimSpace(mod), "models/")
		if mod == "" {
			return "", false
		}
		if prov == "" {
			return mod, false
		}
		return prov + ":" + mod, prov != rawProv
	}
	return strings.TrimPrefix(key, "models/"), false
}

// NewPricingRegistry creates a PricingRegistry layered with optional config overrides.
// Keys may be "provider:model" or "model" (case-insensitive). Invalid negative/NaN/Inf
// entries are ignored.
func NewPricingRegistry(overrides map[string]config.ModelPricing) *PricingRegistry {
	if len(overrides) == 0 {
		return defaultPricingRegistry
	}
	cleaned := make(map[string]config.ModelPricing, len(overrides))
	canonicalSet := make(map[string]bool, len(overrides))
	for rawKey, p := range overrides {
		key, isAlias := normalizePricingKey(rawKey)
		if key == "" || !isValidModelPricing(p) {
			continue
		}
		if isAlias && canonicalSet[key] {
			continue
		}
		cleaned[key] = p
		if !isAlias {
			canonicalSet[key] = true
		}
	}
	if len(cleaned) == 0 {
		return defaultPricingRegistry
	}
	return &PricingRegistry{overrides: cleaned}
}

func isValidModelPricing(p config.ModelPricing) bool {
	if math.IsNaN(p.InputPer1M) || math.IsInf(p.InputPer1M, 0) || p.InputPer1M < 0 {
		return false
	}
	if math.IsNaN(p.OutputPer1M) || math.IsInf(p.OutputPer1M, 0) || p.OutputPer1M < 0 {
		return false
	}
	return true
}

// Lookup returns the USD-per-1M-token pricing for (provider, model) and whether a rate is known.
func (r *PricingRegistry) Lookup(provider, model string) (config.ModelPricing, bool) {
	prov := normalizeProviderAlias(provider)
	mod := strings.ToLower(strings.TrimSpace(model))
	mod = strings.TrimPrefix(mod, "models/")

	if r != nil && len(r.overrides) > 0 {
		if prov != "" && mod != "" {
			if p, ok := r.overrides[prov+":"+mod]; ok {
				return p, true
			}
		}
		if mod != "" {
			if p, ok := r.overrides[mod]; ok {
				return p, true
			}
		}
	}

	if prov == "extractive" || prov == "ollama" {
		return config.ModelPricing{InputPer1M: 0, OutputPer1M: 0}, true
	}

	if mod == "" {
		return config.ModelPricing{}, false
	}
	if p, ok := defaultModelPricing[mod]; ok {
		return p, true
	}
	if base := reModelSnapshotSuffix.ReplaceAllString(mod, ""); base != mod {
		if p, ok := defaultModelPricing[base]; ok {
			return p, true
		}
	}
	return config.ModelPricing{}, false
}

// EstimateCost calculates the estimated USD cost for a single LLM call.
// For zero-cost models (such as ollama, extractive, or $0 user overrides), costKnown is true
// even when token counts were not reported. For paid models, costKnown is true only when
// both a rate and provider token usage are available.
func (r *PricingRegistry) EstimateCost(provider, model string, promptTokens, completionTokens int, hasUsage bool) (float64, bool) {
	reg := r
	if reg == nil {
		reg = defaultPricingRegistry
	}
	price, ok := reg.Lookup(provider, model)
	if !ok {
		return 0, false
	}
	if promptTokens < 0 {
		promptTokens = 0
	}
	if completionTokens < 0 {
		completionTokens = 0
	}
	if price.InputPer1M == 0 && price.OutputPer1M == 0 {
		return 0, true
	}
	if !hasUsage {
		return 0, false
	}
	cost := (float64(promptTokens)*price.InputPer1M + float64(completionTokens)*price.OutputPer1M) / 1_000_000.0
	return cost, true
}
