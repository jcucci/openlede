package catalog

import (
	"strings"
	"testing"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/ingest"
	"github.com/jcucci/openlede/internal/paywall"
)

func TestEmbeddedSourcesCatalogIntegrity(t *testing.T) {
	interests, err := LoadInterests()
	if err != nil {
		t.Fatalf("LoadInterests() failed: %v", err)
	}
	cat, err := LoadSources()
	if err != nil {
		t.Fatalf("LoadSources() failed: %v", err)
	}

	entries := cat.All()
	if len(entries) < 20 {
		t.Fatalf("expected rich curated source catalog (>=20 sources), got %d", len(entries))
	}

	defPaywall := config.Default().Paywall
	detector := paywall.NewDetector(defPaywall.EffectiveBlockedDomains(), defPaywall.AllowedCopyLicenses)

	seenIDs := make(map[string]struct{}, len(entries))
	seenNormURLs := make(map[string]struct{}, len(entries))
	openLicenseCount := 0
	fullCopyCount := 0

	for _, e := range entries {
		if e.ID == "" || e.ID != config.Slugify(e.ID) {
			t.Errorf("source %q has invalid slug id %q", e.Name, e.ID)
		}
		if _, dup := seenIDs[e.ID]; dup {
			t.Errorf("duplicate source id %q", e.ID)
		}
		seenIDs[e.ID] = struct{}{}

		if strings.TrimSpace(e.Name) == "" {
			t.Errorf("source %q has empty name", e.ID)
		}
		if _, err := ingest.ValidateHTTPURL(e.URL); err != nil {
			t.Errorf("source %q has invalid URL %q: %v", e.ID, e.URL, err)
		}
		if detector.IsBlockedURL(e.URL) {
			t.Errorf("source %q URL %q matches blocked paywall domain", e.ID, e.URL)
		}
		norm := ingest.CanonicalizeURL(e.URL)
		if e.NormalizedURL != norm {
			t.Errorf("source %q NormalizedURL = %q, want %q", e.ID, e.NormalizedURL, norm)
		}
		if _, dup := seenNormURLs[norm]; dup {
			t.Errorf("duplicate normalized URL %q for source %q", norm, e.ID)
		}
		seenNormURLs[norm] = struct{}{}

		if !isSupportedSourceKind(e.Kind) {
			t.Errorf("source %q has unsupported kind %q", e.ID, e.Kind)
		}
		if strings.TrimSpace(e.Category) == "" {
			t.Errorf("source %q has empty category", e.ID)
		}
		if strings.TrimSpace(e.Region) == "" {
			t.Errorf("source %q has empty region", e.ID)
		}
		if strings.TrimSpace(e.Description) == "" {
			t.Errorf("source %q has empty description", e.ID)
		}
		if len(e.Topics) == 0 || len(e.Topics) != len(e.TopicPaths) {
			t.Errorf("source %q has invalid topics (%v) / topicPaths (%v)", e.ID, e.Topics, e.TopicPaths)
		}
		for i, slugPath := range e.Topics {
			node, ok := interests.BySlugPath(slugPath)
			if !ok {
				t.Errorf("source %q references unknown interest topic %q", e.ID, slugPath)
				continue
			}
			if e.TopicPaths[i] != node.Path {
				t.Errorf("source %q topicPath[%d] = %q, want %q", e.ID, i, e.TopicPaths[i], node.Path)
			}
		}

		// Strict license & allow_full_copy alignment.
		if e.AllowFullCopy {
			fullCopyCount++
			if strings.TrimSpace(e.License) == "" {
				t.Errorf("source %q sets allow_full_copy=true without a license", e.ID)
			} else if !detector.IsCopyAllowed(e.License) {
				t.Errorf("source %q sets allow_full_copy=true with disallowed license %q", e.ID, e.License)
			}
		}
		if e.IsOpenLicense() {
			openLicenseCount++
		}

		// AP News and Reuters must remain excluded per audit (deprecated official RSS / Reuters paywall).
		lowerURL := strings.ToLower(e.URL)
		if strings.Contains(lowerURL, "apnews.com") || strings.Contains(lowerURL, "reuters.com") {
			t.Errorf("source %q unexpectedly includes audited-out wire domain %q", e.ID, e.URL)
		}

		// Lookup round-trips.
		if got, ok := cat.ByID(e.ID); !ok || got.ID != e.ID {
			t.Errorf("ByID(%q) failed: ok=%v got=%q", e.ID, ok, got.ID)
		}
		if got, ok := cat.ByNormalizedURL(e.URL); !ok || got.ID != e.ID {
			t.Errorf("ByNormalizedURL(%q) failed: ok=%v got=%q", e.URL, ok, got.ID)
		}
	}

	if openLicenseCount < 5 || fullCopyCount < 4 {
		t.Errorf("expected multiple open-licensed sources (open=%d, allow_full_copy=%d)", openLicenseCount, fullCopyCount)
	}

	// Verify key curated outlets across categories and regions are present.
	requiredIDs := []string{
		"the-conversation-global",
		"our-world-in-data",
		"public-domain-review",
		"propublica",
		"global-voices",
		"wikimedia-diff",
		"eff-deeplinks",
		"fedora-magazine",
		"npr-news",
		"pbs-newshour",
		"bbc-news-world",
		"dw-world",
		"france24-en",
		"al-jazeera",
		"global-news-canada",
		"the-tyee",
		"abc-australia",
		"rnz-national",
		"the-guardian-world",
		"ars-technica",
		"lobsters",
		"hacker-news",
		"lwn-headlines",
		"phoronix",
		"selfh-st",
		"krebs-on-security",
		"sciencedaily",
		"phys-org",
		"nasa-news",
		"bbc-sport",
		"rnz-sport",
		"cbs-sports",
		"cbs-sports-mlb",
		"espn-top-news",
		"espn-nfl",
		"espn-nba",
		"espn-mlb",
		"espn-nhl",
		"espn-soccer",
		"espn-ncf",
	}
	for _, id := range requiredIDs {
		if _, ok := cat.ByID(id); !ok {
			t.Errorf("expected embedded sources catalog to include %q", id)
		}
	}

	// ProPublica must not enable allow_full_copy (CC-BY-NC-ND / no automated full-feed copying).
	if pp, ok := cat.ByID("propublica"); ok && pp.AllowFullCopy {
		t.Error("propublica must have allow_full_copy=false")
	}

	// Normalized URL lookup handles http/https, www, and trailing slash variants.
	if got, ok := cat.ByNormalizedURL("http://rnz.co.nz/rss/sport.xml/"); !ok || got.ID != "rnz-sport" {
		t.Errorf("ByNormalizedURL failed for normalized variant: ok=%v got=%+v", ok, got)
	}

	// Defensive copy check.
	got, _ := cat.ByID("npr-news")
	got.Topics[0] = "MUTATED"
	got2, _ := cat.ByID("npr-news")
	if got2.Topics[0] == "MUTATED" {
		t.Error("SourceCatalog returned aliased Topics slice; defensive copy violated")
	}

	// Categories and Regions are populated.
	if len(cat.Categories()) < 5 {
		t.Errorf("expected >=5 categories, got %v", cat.Categories())
	}
	if len(cat.Regions()) < 4 {
		t.Errorf("expected >=4 regions, got %v", cat.Regions())
	}
}

func TestSourceCatalogRecommend(t *testing.T) {
	interests := DefaultInterests()
	sources := DefaultSources()

	// Deep leaf selection ("Sports > Rugby > NZ All Blacks") should prioritize RNZ Sport & BBC Sport Rugby Union.
	recs := sources.Recommend([]string{"Sports > Rugby > NZ All Blacks"}, interests)
	if len(recs) == 0 {
		t.Fatal("expected recommendations for NZ All Blacks, got none")
	}
	if recs[0].Source.ID != "rnz-sport" {
		t.Errorf("expected top recommendation for NZ All Blacks to be rnz-sport, got %q (score=%d, matched=%v)",
			recs[0].Source.ID, recs[0].Score, recs[0].MatchedTopics)
	}

	foundBBC := false
	for _, rec := range recs {
		if rec.Source.ID == "bbc-sport-rugby-union" {
			foundBBC = true
			break
		}
	}
	if !foundBBC {
		t.Errorf("expected bbc-sport-rugby-union in recommendations for NZ All Blacks")
	}

	// Custom child under a catalog parent ("Technology > Linux & Self-Hosting > Home Assistant") still recommends Linux/tech sources.
	customRecs := sources.Recommend([]string{"Technology > Linux & Self-Hosting > Home Assistant"}, interests)
	if len(customRecs) == 0 {
		t.Fatal("expected recommendations for custom child under Technology > Linux & Self-Hosting")
	}
	foundTech := false
	for _, rec := range customRecs {
		if rec.Source.ID == "lobsters" || rec.Source.ID == "lwn-headlines" {
			foundTech = true
			break
		}
	}
	if !foundTech {
		t.Errorf("expected lobsters or lwn-headlines in custom Linux child recommendations, got %+v", customRecs)
	}

	// Broad parent ("Science") matches child-tagged science sources such as NASA News Releases.
	sciRecs := sources.Recommend([]string{"Science"}, interests)
	foundNASA := false
	for _, rec := range sciRecs {
		if rec.Source.ID == "nasa-news" {
			foundNASA = true
			break
		}
	}
	if !foundNASA {
		t.Error("expected nasa-news to be recommended for broad Science interest")
	}

	// Unrecognized top-level custom topic returns empty slice cleanly.
	if empty := sources.Recommend([]string{"Completely Custom Unmatched Topic"}, interests); len(empty) != 0 {
		t.Errorf("expected 0 recommendations for unmatched custom topic, got %d", len(empty))
	}
}

func TestParseSourcesYAMLValidationErrors(t *testing.T) {
	interests := DefaultInterests()

	tests := []struct {
		name string
		yaml string
	}{
		{
			name: "empty sources",
			yaml: "sources: []\n",
		},
		{
			name: "invalid id format",
			yaml: `sources:
  - id: "Bad ID!"
    name: "Test"
    url: "https://example.org/rss.xml"
    category: "Tech"
    topics: ["technology"]
    region: "Global"
    description: "Desc"
`,
		},
		{
			name: "duplicate id",
			yaml: `sources:
  - id: "feed-a"
    name: "Feed A"
    url: "https://example.org/a.xml"
    category: "Tech"
    topics: ["technology"]
    region: "Global"
    description: "Desc A"
  - id: "feed-a"
    name: "Feed B"
    url: "https://example.org/b.xml"
    category: "Tech"
    topics: ["technology"]
    region: "Global"
    description: "Desc B"
`,
		},
		{
			name: "duplicate normalized URL",
			yaml: `sources:
  - id: "feed-a"
    name: "Feed A"
    url: "https://www.example.org/rss.xml"
    category: "Tech"
    topics: ["technology"]
    region: "Global"
    description: "Desc A"
  - id: "feed-b"
    name: "Feed B"
    url: "http://example.org/rss.xml/"
    category: "Tech"
    topics: ["technology"]
    region: "Global"
    description: "Desc B"
`,
		},
		{
			name: "invalid URL scheme",
			yaml: `sources:
  - id: "feed-a"
    name: "Feed A"
    url: "ftp://example.org/rss.xml"
    category: "Tech"
    topics: ["technology"]
    region: "Global"
    description: "Desc"
`,
		},
		{
			name: "blocked paywall domain",
			yaml: `sources:
  - id: "nytimes"
    name: "NYT"
    url: "https://rss.nytimes.com/services/xml/rss/nyt/HomePage.xml"
    category: "World"
    topics: ["world-news"]
    region: "US"
    description: "Paywalled"
`,
		},
		{
			name: "unknown topic reference",
			yaml: `sources:
  - id: "feed-a"
    name: "Feed A"
    url: "https://example.org/rss.xml"
    category: "Tech"
    topics: ["does-not-exist/topic"]
    region: "Global"
    description: "Desc"
`,
		},
		{
			name: "allow_full_copy without license",
			yaml: `sources:
  - id: "feed-a"
    name: "Feed A"
    url: "https://example.org/rss.xml"
    category: "Tech"
    topics: ["technology"]
    region: "Global"
    allow_full_copy: true
    description: "Desc"
`,
		},
		{
			name: "allow_full_copy with non-permitted license",
			yaml: `sources:
  - id: "feed-a"
    name: "Feed A"
    url: "https://example.org/rss.xml"
    category: "Tech"
    topics: ["technology"]
    region: "Global"
    license: "CC-BY-NC-ND-3.0"
    allow_full_copy: true
    description: "Desc"
`,
		},
		{
			name: "unsupported source kind",
			yaml: `sources:
  - id: "feed-a"
    name: "Feed A"
    url: "https://example.org/rss.xml"
    kind: "gopher"
    category: "Tech"
    topics: ["technology"]
    region: "Global"
    description: "Desc"
`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseSourcesYAML([]byte(tc.yaml), interests); err == nil {
				t.Errorf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}
