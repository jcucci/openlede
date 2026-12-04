package ingest

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
)

// Built-in source adapter kind identifiers.
const (
	SourceKindAuto           = "auto"
	SourceKindRSS            = "rss"
	SourceKindAtom           = "atom"
	SourceKindJSONFeed       = "jsonfeed"
	SourceKindReddit         = "reddit"
	SourceKindLemmy          = "lemmy"
	SourceKindGitHubReleases = "github-releases"
	SourceKindMastodon       = "mastodon"
	SourceKindBluesky        = "bluesky"
)

// ErrUnknownSourceKind is returned when a source references an unregistered adapter kind.
var ErrUnknownSourceKind = errors.New("unknown source adapter kind")

// SourceSpec describes a configured source passed to a SourceAdapter.
type SourceSpec struct {
	Name         string
	URL          string
	Kind         string
	MaxItems     int
	ETag         string
	LastModified string
}

// SourceAdapter fetches and normalizes items from a particular source kind.
type SourceAdapter interface {
	Kind() string
	Fetch(ctx context.Context, source SourceSpec) ([]FeedItem, error)
}

// ConditionalSourceAdapter is optionally implemented by SourceAdapter implementations
// that support conditional HTTP GET validators (ETag / Last-Modified -> HTTP 304).
type ConditionalSourceAdapter interface {
	SourceAdapter
	FetchConditional(ctx context.Context, source SourceSpec) (FeedFetchResult, error)
}

// SourceKindOption describes a selectable source adapter kind for UI and CLI surfaces.
type SourceKindOption struct {
	Kind        string
	Label       string
	Placeholder string
}

// BuiltinSourceKindOptions returns the user-facing list of built-in source adapter kinds.
func BuiltinSourceKindOptions() []SourceKindOption {
	return []SourceKindOption{
		{
			Kind:        SourceKindAuto,
			Label:       "Auto-detect (RSS / Atom / JSON Feed)",
			Placeholder: "https://example.org or https://example.org/rss.xml",
		},
		{
			Kind:        SourceKindReddit,
			Label:       "Reddit JSON",
			Placeholder: "https://www.reddit.com/r/golang/.json",
		},
		{
			Kind:        SourceKindLemmy,
			Label:       "Lemmy JSON",
			Placeholder: "https://lemmy.world/c/linux",
		},
		{
			Kind:        SourceKindGitHubReleases,
			Label:       "GitHub Releases",
			Placeholder: "https://github.com/owner/repo/releases",
		},
		{
			Kind:        SourceKindMastodon,
			Label:       "Mastodon (Public)",
			Placeholder: "https://mastodon.social/@account or /tags/golang",
		},
		{
			Kind:        SourceKindBluesky,
			Label:       "Bluesky (Public)",
			Placeholder: "https://bsky.app/profile/handle.bsky.social",
		},
	}
}

// SourceKindLabel returns a human-readable display label for a stored source kind.
func SourceKindLabel(kind string) string {
	switch NormalizeSourceKind(kind) {
	case SourceKindRSS:
		return "RSS"
	case SourceKindAtom:
		return "Atom"
	case SourceKindJSONFeed:
		return "JSON Feed"
	case SourceKindReddit:
		return "Reddit"
	case SourceKindLemmy:
		return "Lemmy"
	case SourceKindGitHubReleases:
		return "GitHub Releases"
	case SourceKindMastodon:
		return "Mastodon"
	case SourceKindBluesky:
		return "Bluesky"
	case SourceKindAuto:
		return "Auto"
	default:
		return strings.TrimSpace(kind)
	}
}

// NormalizeSourceKind canonicalizes user-provided source kind names and aliases.
func NormalizeSourceKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", SourceKindAuto:
		return SourceKindAuto
	case SourceKindRSS:
		return SourceKindRSS
	case SourceKindAtom:
		return SourceKindAtom
	case SourceKindJSONFeed, "json":
		return SourceKindJSONFeed
	case SourceKindReddit:
		return SourceKindReddit
	case SourceKindLemmy:
		return SourceKindLemmy
	case SourceKindGitHubReleases, "github_releases", "github":
		return SourceKindGitHubReleases
	case SourceKindMastodon:
		return SourceKindMastodon
	case SourceKindBluesky, "bsky":
		return SourceKindBluesky
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// IsStandardFeedKind reports whether kind uses the standard RSS/Atom/JSON Feed parser.
func IsStandardFeedKind(kind string) bool {
	switch NormalizeSourceKind(kind) {
	case SourceKindAuto, SourceKindRSS, SourceKindAtom, SourceKindJSONFeed:
		return true
	default:
		return false
	}
}

// AdapterRegistry dispatches source fetches by normalized SourceSpec.Kind.
type AdapterRegistry struct {
	mu       sync.RWMutex
	adapters map[string]SourceAdapter
	fallback SourceAdapter
}

// NewAdapterRegistry creates a registry pre-populated with all built-in adapters
// sharing the given SSRF-safe Fetcher.
func NewAdapterRegistry(fetcher *Fetcher) *AdapterRegistry {
	feedAdapter := &FeedAdapter{Fetcher: fetcher}
	r := &AdapterRegistry{
		adapters: make(map[string]SourceAdapter),
		fallback: feedAdapter,
	}
	r.Register(feedAdapter)
	r.Register(&RedditAdapter{Fetcher: fetcher})
	r.Register(&LemmyAdapter{Fetcher: fetcher})
	r.Register(&GitHubReleasesAdapter{Fetcher: fetcher})
	r.Register(&MastodonAdapter{Fetcher: fetcher})
	r.Register(&BlueskyAdapter{Fetcher: fetcher})
	return r
}

// Register binds adapter to its normalized Kind() name, replacing any prior registration.
func (r *AdapterRegistry) Register(adapter SourceAdapter) {
	if r == nil || adapter == nil {
		return
	}
	kind := NormalizeSourceKind(adapter.Kind())
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.adapters == nil {
		r.adapters = make(map[string]SourceAdapter)
	}
	r.adapters[kind] = adapter
	if kind == SourceKindAuto {
		r.fallback = adapter
	}
}

// Lookup resolves the adapter registered for kind, falling back to the standard
// RSS/Atom/JSON Feed adapter for auto, rss, atom, and jsonfeed kinds.
func (r *AdapterRegistry) Lookup(kind string) (SourceAdapter, bool) {
	if r == nil {
		return nil, false
	}
	norm := NormalizeSourceKind(kind)
	r.mu.RLock()
	defer r.mu.RUnlock()

	if adapter, ok := r.adapters[norm]; ok {
		return adapter, true
	}
	if IsStandardFeedKind(norm) && r.fallback != nil {
		return r.fallback, true
	}
	return nil, false
}

// Kinds returns the sorted list of explicitly registered adapter kinds.
func (r *AdapterRegistry) Kinds() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.adapters))
	for k := range r.adapters {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Fetch dispatches to the registered SourceAdapter for source.Kind.
func (r *AdapterRegistry) Fetch(ctx context.Context, source SourceSpec) ([]FeedItem, error) {
	res, err := r.FetchConditional(ctx, source)
	if err != nil {
		return nil, err
	}
	return res.Items, nil
}

// FetchConditional dispatches to the registered SourceAdapter for source.Kind,
// using ConditionalSourceAdapter when implemented to preserve HTTP 304 support.
func (r *AdapterRegistry) FetchConditional(ctx context.Context, source SourceSpec) (FeedFetchResult, error) {
	adapter, ok := r.Lookup(source.Kind)
	if !ok {
		return FeedFetchResult{}, fmt.Errorf("%w: %q", ErrUnknownSourceKind, source.Kind)
	}
	if ca, ok := adapter.(ConditionalSourceAdapter); ok {
		res, err := ca.FetchConditional(ctx, source)
		if err != nil {
			return res, err
		}
		if source.MaxItems > 0 && len(res.Items) > source.MaxItems {
			res.Items = res.Items[:source.MaxItems]
		}
		return res, nil
	}
	items, err := adapter.Fetch(ctx, source)
	if err != nil {
		return FeedFetchResult{}, err
	}
	if source.MaxItems > 0 && len(items) > source.MaxItems {
		items = items[:source.MaxItems]
	}
	return FeedFetchResult{
		Items:    items,
		FinalURL: source.URL,
	}, nil
}

// adapterRegistry returns f.Adapters, lazily initializing and caching a default registry if nil.
func (f *Fetcher) adapterRegistry() *AdapterRegistry {
	if f == nil {
		return nil
	}
	if f.Adapters != nil {
		return f.Adapters
	}
	f.defaultAdaptersOnce.Do(func() {
		f.defaultAdapters = NewAdapterRegistry(f)
	})
	return f.defaultAdapters
}

// FetchSource dispatches a source fetch through f's SSRF-safe AdapterRegistry.
func (f *Fetcher) FetchSource(ctx context.Context, source SourceSpec) ([]FeedItem, error) {
	if f == nil {
		return nil, errors.New("fetcher is nil")
	}
	return f.adapterRegistry().Fetch(ctx, source)
}

// FetchSourceConditional dispatches a conditional source fetch through f's SSRF-safe AdapterRegistry.
func (f *Fetcher) FetchSourceConditional(ctx context.Context, source SourceSpec) (FeedFetchResult, error) {
	if f == nil {
		return FeedFetchResult{}, errors.New("fetcher is nil")
	}
	return f.adapterRegistry().FetchConditional(ctx, source)
}

// ValidateSource validates rawURL for the requested source kind using the SSRF-safe Fetcher.
// For standard feed kinds (auto, rss, atom, jsonfeed), it runs DiscoverFeed (supporting HTML auto-discovery).
// For explicit non-RSS adapter kinds, it verifies the adapter is registered and can fetch & parse the endpoint.
func (f *Fetcher) ValidateSource(ctx context.Context, rawURL, kind string) (DiscoveredFeed, error) {
	if f == nil {
		return DiscoveredFeed{}, errors.New("fetcher is nil")
	}
	if _, err := ValidateHTTPURL(rawURL); err != nil {
		return DiscoveredFeed{}, err
	}
	normKind := NormalizeSourceKind(kind)
	if IsStandardFeedKind(normKind) {
		return f.DiscoverFeed(ctx, rawURL)
	}
	reg := f.adapterRegistry()
	if _, ok := reg.Lookup(normKind); !ok {
		return DiscoveredFeed{}, fmt.Errorf("%w: %q", ErrUnknownSourceKind, kind)
	}
	if _, err := reg.FetchConditional(ctx, SourceSpec{
		URL:      rawURL,
		Kind:     normKind,
		MaxItems: 1,
	}); err != nil {
		return DiscoveredFeed{}, err
	}
	return DiscoveredFeed{
		URL:        strings.TrimSpace(rawURL),
		Title:      inferSourceTitle(rawURL, normKind),
		Kind:       normKind,
		Discovered: false,
	}, nil
}

// FeedAdapter implements SourceAdapter and ConditionalSourceAdapter for standard
// RSS 2.0/RDF, Atom 1.0, and JSON Feed 1.1 feeds.
type FeedAdapter struct {
	Fetcher *Fetcher
}

func (a *FeedAdapter) Kind() string {
	return SourceKindAuto
}

func (a *FeedAdapter) Fetch(ctx context.Context, source SourceSpec) ([]FeedItem, error) {
	res, err := a.FetchConditional(ctx, source)
	if err != nil {
		return nil, err
	}
	return res.Items, nil
}

func (a *FeedAdapter) FetchConditional(ctx context.Context, source SourceSpec) (FeedFetchResult, error) {
	if a.Fetcher == nil {
		return FeedFetchResult{}, errors.New("feed adapter missing fetcher")
	}
	return a.Fetcher.FetchFeedConditional(ctx, source.URL, source.MaxItems, ConditionalHeaders{
		ETag:         source.ETag,
		LastModified: source.LastModified,
	})
}

// inferSourceTitle derives a friendly default display name for non-RSS sources when omitted.
func inferSourceTitle(rawURL, kind string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" {
		return strings.TrimSpace(rawURL)
	}
	path := strings.Trim(u.Path, "/")
	parts := strings.Split(path, "/")
	switch kind {
	case SourceKindReddit:
		if len(parts) >= 2 && strings.EqualFold(parts[0], "r") && parts[1] != "" {
			sub := strings.TrimSuffix(parts[1], ".json")
			if sub != "" {
				return "r/" + sub
			}
		}
	case SourceKindLemmy:
		if len(parts) >= 2 && strings.EqualFold(parts[0], "c") && parts[1] != "" {
			return fmt.Sprintf("!%s@%s", parts[1], u.Hostname())
		}
		if comm := strings.TrimSpace(u.Query().Get("community_name")); comm != "" {
			return fmt.Sprintf("!%s@%s", comm, u.Hostname())
		}
	case SourceKindGitHubReleases:
		if len(parts) >= 2 && strings.EqualFold(parts[0], "repos") && len(parts) >= 3 {
			return parts[1] + "/" + parts[2] + " Releases"
		}
		if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
			return parts[0] + "/" + parts[1] + " Releases"
		}
	case SourceKindMastodon:
		if len(parts) >= 1 && strings.HasPrefix(parts[0], "@") && len(parts[0]) > 1 {
			return fmt.Sprintf("%s@%s", parts[0], u.Hostname())
		}
		if len(parts) >= 2 && strings.EqualFold(parts[0], "tags") && parts[1] != "" {
			return fmt.Sprintf("#%s (%s)", parts[1], u.Hostname())
		}
	case SourceKindBluesky:
		if len(parts) >= 2 && strings.EqualFold(parts[0], "profile") && parts[1] != "" {
			return "@" + parts[1]
		}
		if actor := strings.TrimSpace(u.Query().Get("actor")); actor != "" {
			return "@" + actor
		}
	}
	return u.Hostname()
}
