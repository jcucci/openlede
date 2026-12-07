package catalog

import (
	_ "embed"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/ingest"
	"github.com/jcucci/openlede/internal/paywall"
)

//go:embed sources.yaml
var embeddedSourcesYAML []byte

// ErrUnknownSourceID is returned when a requested curated source ID does not exist in the catalog.
var ErrUnknownSourceID = errors.New("unknown catalog source id")

// SourceEntry represents a curated, paywall-free news source in OpenLede's embedded directory.
type SourceEntry struct {
	ID            string   `yaml:"id" json:"id"`
	Name          string   `yaml:"name" json:"name"`
	URL           string   `yaml:"url" json:"url"`
	Kind          string   `yaml:"kind,omitempty" json:"kind"`
	Category      string   `yaml:"category" json:"category"`
	Topics        []string `yaml:"topics" json:"topics"`
	Region        string   `yaml:"region" json:"region"`
	License       string   `yaml:"license,omitempty" json:"license,omitempty"`
	AllowFullCopy bool     `yaml:"allow_full_copy,omitempty" json:"allow_full_copy,omitempty"`
	Description   string   `yaml:"description" json:"description"`

	// Computed on load (never stored directly in YAML).
	NormalizedURL string   `yaml:"-" json:"normalized_url"`
	TopicPaths    []string `yaml:"-" json:"topic_paths"`
}

// IsOpenLicense reports whether the source publishes under an explicit open/Creative Commons/Public Domain license.
func (e SourceEntry) IsOpenLicense() bool {
	return strings.TrimSpace(e.License) != ""
}

// ToConfig converts the curated source into config.SourceConfig.
func (e SourceEntry) ToConfig() config.SourceConfig {
	enabled := true
	return config.SourceConfig{
		Name:          e.Name,
		URL:           e.URL,
		Kind:          e.Kind,
		License:       e.License,
		AllowFullCopy: e.AllowFullCopy,
		Enabled:       &enabled,
	}
}

func (e SourceEntry) clone() SourceEntry {
	cp := e
	cp.Topics = cloneStrings(e.Topics)
	cp.TopicPaths = cloneStrings(e.TopicPaths)
	return cp
}

type sourcesFile struct {
	Sources []SourceEntry `yaml:"sources"`
}

// SourceRecommendation pairs a curated source with the user interest topics it matches.
type SourceRecommendation struct {
	Source        SourceEntry
	MatchedTopics []string // human-readable topic paths (e.g. "Sports > Rugby")
	Score         int
}

// SourceCatalog holds the validated, indexed curated paywall-free source directory.
type SourceCatalog struct {
	entries         []SourceEntry
	byID            map[string]int
	byNormalizedURL map[string]int
	categories      []string
	regions         []string
}

var (
	defaultSourcesOnce sync.Once
	defaultSourcesCat  *SourceCatalog
	defaultSourcesErr  error
)

// DefaultSources returns the embedded curated paywall-free source catalog, panicking only if
// the compiled-in YAML were somehow malformed (covered by unit tests).
func DefaultSources() *SourceCatalog {
	cat, err := LoadSources()
	if err != nil {
		panic(fmt.Sprintf("catalog: invalid embedded sources.yaml: %v", err))
	}
	return cat
}

// LoadSources parses and validates the embedded sources.yaml directory once and caches it.
func LoadSources() (*SourceCatalog, error) {
	defaultSourcesOnce.Do(func() {
		interests, err := LoadInterests()
		if err != nil {
			defaultSourcesErr = err
			return
		}
		defaultSourcesCat, defaultSourcesErr = ParseSourcesYAML(embeddedSourcesYAML, interests)
	})
	return defaultSourcesCat, defaultSourcesErr
}

// ParseSourcesYAML parses, normalizes, and validates a curated sources catalog YAML document
// against the given InterestCatalog (defaulting to DefaultInterests() when nil).
func ParseSourcesYAML(data []byte, interests *InterestCatalog) (*SourceCatalog, error) {
	if interests == nil {
		interests = DefaultInterests()
	}

	var doc sourcesFile
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse sources catalog YAML: %w", err)
	}
	if len(doc.Sources) == 0 {
		return nil, errors.New("sources catalog must contain at least one source")
	}

	defPaywall := config.Default().Paywall
	detector := paywall.NewDetector(defPaywall.EffectiveBlockedDomains(), defPaywall.AllowedCopyLicenses)

	cat := &SourceCatalog{
		entries:         make([]SourceEntry, 0, len(doc.Sources)),
		byID:            make(map[string]int, len(doc.Sources)),
		byNormalizedURL: make(map[string]int, len(doc.Sources)),
	}
	seenCategories := make(map[string]struct{})
	seenRegions := make(map[string]struct{})

	for i, raw := range doc.Sources {
		entry, err := validateSourceEntry(raw, interests, detector)
		if err != nil {
			return nil, fmt.Errorf("source[%d] (%q): %w", i, strings.TrimSpace(raw.ID), err)
		}
		if _, dup := cat.byID[entry.ID]; dup {
			return nil, fmt.Errorf("duplicate catalog source id %q", entry.ID)
		}
		if prevIdx, dup := cat.byNormalizedURL[entry.NormalizedURL]; dup {
			return nil, fmt.Errorf("duplicate normalized source URL %q for %q (conflicts with %q)",
				entry.NormalizedURL, entry.ID, cat.entries[prevIdx].ID)
		}

		idx := len(cat.entries)
		cat.entries = append(cat.entries, entry)
		cat.byID[entry.ID] = idx
		cat.byNormalizedURL[entry.NormalizedURL] = idx

		if _, ok := seenCategories[entry.Category]; !ok {
			seenCategories[entry.Category] = struct{}{}
			cat.categories = append(cat.categories, entry.Category)
		}
		if _, ok := seenRegions[entry.Region]; !ok {
			seenRegions[entry.Region] = struct{}{}
			cat.regions = append(cat.regions, entry.Region)
		}
	}

	return cat, nil
}

func validateSourceEntry(raw SourceEntry, interests *InterestCatalog, detector *paywall.Detector) (SourceEntry, error) {
	id := strings.TrimSpace(raw.ID)
	if id == "" {
		return SourceEntry{}, errors.New("empty id")
	}
	if id != config.Slugify(id) {
		return SourceEntry{}, fmt.Errorf("id %q must be a lowercase slug (e.g. %q)", id, config.Slugify(id))
	}

	name := strings.TrimSpace(raw.Name)
	if name == "" {
		return SourceEntry{}, errors.New("empty name")
	}

	rawURL := strings.TrimSpace(raw.URL)
	if _, err := ingest.ValidateHTTPURL(rawURL); err != nil {
		return SourceEntry{}, fmt.Errorf("invalid URL %q: %w", rawURL, err)
	}
	if detector.IsBlockedURL(rawURL) {
		return SourceEntry{}, fmt.Errorf("URL %q matches blocked paywall domain", rawURL)
	}
	normURL := ingest.CanonicalizeURL(rawURL)

	kind := ingest.NormalizeSourceKind(raw.Kind)
	if !isSupportedSourceKind(kind) {
		return SourceEntry{}, fmt.Errorf("unsupported source kind %q", raw.Kind)
	}

	category := strings.TrimSpace(raw.Category)
	if category == "" {
		return SourceEntry{}, errors.New("empty category")
	}

	region := strings.TrimSpace(raw.Region)
	if region == "" {
		return SourceEntry{}, errors.New("empty region")
	}

	desc := strings.TrimSpace(raw.Description)
	if desc == "" {
		return SourceEntry{}, errors.New("empty description")
	}

	if len(raw.Topics) == 0 {
		return SourceEntry{}, errors.New("must reference at least one topic from interests.yaml")
	}
	topics := make([]string, 0, len(raw.Topics))
	topicPaths := make([]string, 0, len(raw.Topics))
	seenTopic := make(map[string]struct{}, len(raw.Topics))
	for _, ref := range raw.Topics {
		trimmed := strings.TrimSpace(ref)
		if trimmed == "" {
			return SourceEntry{}, errors.New("blank topic reference")
		}
		node, ok := interests.BySlugPath(trimmed)
		if !ok {
			node, ok = interests.ByPath(trimmed)
		}
		if !ok {
			return SourceEntry{}, fmt.Errorf("unknown topic reference %q (must match interests.yaml slug path or canonical path)", trimmed)
		}
		if _, dup := seenTopic[node.SlugPath]; dup {
			return SourceEntry{}, fmt.Errorf("duplicate topic reference %q", trimmed)
		}
		seenTopic[node.SlugPath] = struct{}{}
		topics = append(topics, node.SlugPath)
		topicPaths = append(topicPaths, node.Path)
	}

	license := strings.TrimSpace(raw.License)
	if raw.AllowFullCopy {
		if license == "" {
			return SourceEntry{}, errors.New("allow_full_copy=true requires an explicit open license")
		}
		if !detector.IsCopyAllowed(license) {
			return SourceEntry{}, fmt.Errorf("allow_full_copy=true is not permitted for license %q", license)
		}
	}

	return SourceEntry{
		ID:            id,
		Name:          name,
		URL:           rawURL,
		Kind:          kind,
		Category:      category,
		Topics:        topics,
		Region:        region,
		License:       license,
		AllowFullCopy: raw.AllowFullCopy,
		Description:   desc,
		NormalizedURL: normURL,
		TopicPaths:    topicPaths,
	}, nil
}

func isSupportedSourceKind(kind string) bool {
	switch kind {
	case ingest.SourceKindAuto,
		ingest.SourceKindRSS,
		ingest.SourceKindAtom,
		ingest.SourceKindJSONFeed,
		ingest.SourceKindReddit,
		ingest.SourceKindLemmy,
		ingest.SourceKindGitHubReleases,
		ingest.SourceKindMastodon,
		ingest.SourceKindBluesky:
		return true
	default:
		return false
	}
}

// All returns a deep copy of all curated sources in catalog order.
func (c *SourceCatalog) All() []SourceEntry {
	if c == nil {
		return nil
	}
	out := make([]SourceEntry, len(c.entries))
	for i, e := range c.entries {
		out[i] = e.clone()
	}
	return out
}

// Categories returns the distinct catalog categories in catalog order.
func (c *SourceCatalog) Categories() []string {
	if c == nil {
		return nil
	}
	return cloneStrings(c.categories)
}

// Regions returns the distinct catalog regions in catalog order.
func (c *SourceCatalog) Regions() []string {
	if c == nil {
		return nil
	}
	return cloneStrings(c.regions)
}

// ByID looks up a curated source by its unique slug ID.
func (c *SourceCatalog) ByID(id string) (SourceEntry, bool) {
	if c == nil {
		return SourceEntry{}, false
	}
	idx, ok := c.byID[strings.TrimSpace(id)]
	if !ok {
		return SourceEntry{}, false
	}
	return c.entries[idx].clone(), true
}

// ByNormalizedURL looks up a curated source matching rawURL after canonical URL normalization.
func (c *SourceCatalog) ByNormalizedURL(rawURL string) (SourceEntry, bool) {
	if c == nil {
		return SourceEntry{}, false
	}
	norm := ingest.CanonicalizeURL(rawURL)
	idx, ok := c.byNormalizedURL[norm]
	if !ok {
		return SourceEntry{}, false
	}
	return c.entries[idx].clone(), true
}

// Recommend returns curated sources matching any of the user's configured interest paths
// (e.g. "Sports > Rugby > NZ All Blacks", "Technology > Linux & Self-Hosting"), ranked by
// topic specificity and number of matched interests.
func (c *SourceCatalog) Recommend(interestPaths []string, interests *InterestCatalog) []SourceRecommendation {
	if c == nil || len(interestPaths) == 0 {
		return nil
	}
	if interests == nil {
		interests = DefaultInterests()
	}

	// Collect exact user slug paths and ancestor slug paths so selecting a deep leaf
	// (e.g. "sports/rugby/nz-all-blacks") matches sources tagged with "sports/rugby" or "sports",
	// and selecting a broad parent ("technology") matches sources tagged with "technology/linux-self-hosting".
	exactSlugs := make(map[string]string)    // slugPath -> canonical display path
	ancestorSlugs := make(map[string]string) // ancestor slugPath -> canonical display path

	for _, rawPath := range interestPaths {
		p := strings.TrimSpace(rawPath)
		if p == "" {
			continue
		}
		if node, ok := interests.ByPath(p); ok {
			exactSlugs[node.SlugPath] = node.Path
			for _, anc := range interests.Ancestors(node.Path) {
				ancestorSlugs[anc.SlugPath] = anc.Path
			}
			continue
		}
		if node, ok := interests.BySlugPath(p); ok {
			exactSlugs[node.SlugPath] = node.Path
			for _, anc := range interests.Ancestors(node.Path) {
				ancestorSlugs[anc.SlugPath] = anc.Path
			}
			continue
		}
		// Custom child under a catalog ancestor (e.g. "Technology > Linux & Self-Hosting > Home Assistant"):
		// walk up " > " segments to find the closest catalog ancestor.
		parts := strings.Split(p, " > ")
		for n := len(parts) - 1; n >= 1; n-- {
			prefix := strings.Join(parts[:n], " > ")
			if node, ok := interests.ByPath(prefix); ok {
				exactSlugs[node.SlugPath] = node.Path
				for _, anc := range interests.Ancestors(node.Path) {
					ancestorSlugs[anc.SlugPath] = anc.Path
				}
				break
			}
		}
	}
	if len(exactSlugs) == 0 && len(ancestorSlugs) == 0 {
		return nil
	}

	type scoredRec struct {
		rec   SourceRecommendation
		index int
	}
	var ranked []scoredRec

	for idx, entry := range c.entries {
		score := 0
		matched := make([]string, 0, len(entry.Topics))
		seenMatch := make(map[string]struct{}, len(entry.Topics))
		addMatch := func(label string) {
			if _, ok := seenMatch[label]; !ok {
				seenMatch[label] = struct{}{}
				matched = append(matched, label)
			}
		}

		for i, srcSlug := range entry.Topics {
			srcPath := entry.TopicPaths[i]
			depth := strings.Count(srcSlug, "/") + 1

			if _, ok := exactSlugs[srcSlug]; ok {
				// Direct match on user's selected topic: reward deeper specificity.
				score += 4 + depth*2
				addMatch(srcPath)
				continue
			}

			// Source covers a broader topic that is an ancestor of a specific user selection.
			if _, ok := ancestorSlugs[srcSlug]; ok {
				score += 2 + depth
				addMatch(srcPath)
				continue
			}

			// User selected a broad parent topic (e.g. "technology") and source covers a specific child ("technology/linux-self-hosting").
			prefix := srcSlug
			for {
				slash := strings.LastIndex(prefix, "/")
				if slash <= 0 {
					break
				}
				prefix = prefix[:slash]
				if _, ok := exactSlugs[prefix]; ok {
					score += 3
					addMatch(srcPath)
					break
				}
			}
		}

		if score == 0 {
			continue
		}
		if entry.AllowFullCopy {
			// Gentle preference for open-licensed full-copy sources on ties.
			score++
		}
		ranked = append(ranked, scoredRec{
			rec: SourceRecommendation{
				Source:        entry.clone(),
				MatchedTopics: matched,
				Score:         score,
			},
			index: idx,
		})
	}

	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].rec.Score != ranked[j].rec.Score {
			return ranked[i].rec.Score > ranked[j].rec.Score
		}
		return ranked[i].index < ranked[j].index
	})

	out := make([]SourceRecommendation, len(ranked))
	for i, item := range ranked {
		out[i] = item.rec
	}
	return out
}
