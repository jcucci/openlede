package catalog

import (
	"errors"
	"strings"
	"testing"

	"github.com/jcucci/openlede/internal/config"
)

func TestEmbeddedInterestsCatalogIntegrity(t *testing.T) {
	cat, err := LoadInterests()
	if err != nil {
		t.Fatalf("LoadInterests() failed: %v", err)
	}
	roots := cat.Roots()
	if len(roots) < 6 {
		t.Fatalf("expected at least 6 top-level domains, got %d", len(roots))
	}

	flat := cat.Flat()
	if len(flat) < 30 {
		t.Fatalf("expected rich curated catalog (>=30 nodes), got %d", len(flat))
	}

	seenPaths := make(map[string]struct{}, len(flat))
	seenLowerPaths := make(map[string]struct{}, len(flat))
	seenSlugPaths := make(map[string]struct{}, len(flat))
	maxDepthSeen := 0

	for _, node := range flat {
		if strings.TrimSpace(node.Name) == "" {
			t.Errorf("node %q has empty name", node.Path)
		}
		if strings.Contains(node.Name, " > ") {
			t.Errorf("node %q contains forbidden path separator", node.Name)
		}
		if node.Slug == "" || node.Slug != config.Slugify(node.Slug) {
			t.Errorf("node %q has invalid slug %q", node.Path, node.Slug)
		}
		if _, dup := seenPaths[node.Path]; dup {
			t.Errorf("duplicate path %q", node.Path)
		}
		seenPaths[node.Path] = struct{}{}

		lower := strings.ToLower(node.Path)
		if _, dup := seenLowerPaths[lower]; dup {
			t.Errorf("case-insensitive duplicate path %q", node.Path)
		}
		seenLowerPaths[lower] = struct{}{}

		if _, dup := seenSlugPaths[node.SlugPath]; dup {
			t.Errorf("duplicate slug path %q", node.SlugPath)
		}
		seenSlugPaths[node.SlugPath] = struct{}{}

		if node.Weight <= 0 || node.Weight > MaxInterestWeight {
			t.Errorf("node %q has invalid weight %v", node.Path, node.Weight)
		}
		if node.MaxStories < 0 {
			t.Errorf("node %q has invalid max_stories %d", node.Path, node.MaxStories)
		}
		if len(node.Keywords) == 0 {
			t.Errorf("node %q has no keywords", node.Path)
		}
		for _, kw := range node.Keywords {
			if strings.TrimSpace(kw) == "" {
				t.Errorf("node %q has blank keyword", node.Path)
			}
		}
		if node.Depth < 1 || node.Depth > MaxInterestDepth {
			t.Errorf("node %q has invalid depth %d", node.Path, node.Depth)
		}
		if node.Depth > maxDepthSeen {
			maxDepthSeen = node.Depth
		}
		if node.Depth == 1 && node.ParentPath != "" {
			t.Errorf("root node %q should have empty parent path, got %q", node.Path, node.ParentPath)
		}
		if node.Depth > 1 {
			if node.ParentPath == "" {
				t.Errorf("non-root node %q missing parent path", node.Path)
			}
			if _, ok := seenPaths[node.ParentPath]; !ok {
				t.Errorf("parent %q of %q did not precede child in Flat()", node.ParentPath, node.Path)
			}
			if node.Path != node.ParentPath+" > "+node.Name {
				t.Errorf("node path %q != %q + ' > ' + %q", node.Path, node.ParentPath, node.Name)
			}
		}
		// Lookup round-trips.
		if got, ok := cat.ByPath(node.Path); !ok || got.Path != node.Path {
			t.Errorf("ByPath(%q) failed: ok=%v got=%q", node.Path, ok, got.Path)
		}
		if got, ok := cat.BySlugPath(node.SlugPath); !ok || got.Path != node.Path {
			t.Errorf("BySlugPath(%q) failed: ok=%v got=%q", node.SlugPath, ok, got.Path)
		}
	}

	if maxDepthSeen < 3 {
		t.Errorf("expected at least 3-level hierarchy in embedded catalog, max depth was %d", maxDepthSeen)
	}

	// Verify key curated paths and exclusions expected by Issue #41.
	requiredPaths := []string{
		"World News",
		"World News > Elections & Politics",
		"World News > Defense & Conflict",
		"World News > Americas > United States",
		"World News > Americas > Canada",
		"World News > Europe > United Kingdom",
		"Technology",
		"Technology > AI & ML",
		"Technology > Linux & Self-Hosting",
		"Technology > Cybersecurity",
		"Technology > Programming",
		"Technology > Programming > C# & .NET",
		"Technology > Programming > Rust",
		"Technology > Programming > Go & Systems",
		"Technology > Programming > Python",
		"Technology > Programming > TypeScript & JavaScript",
		"Technology > Programming > Web & Frontend",
		"Technology > Programming > Frontend Frameworks",
		"Technology > Programming > Web APIs & Backend",
		"Technology > Programming > Mobile Development",
		"Technology > Cloud & DevOps",
		"Technology > Data & Databases",
		"Technology > Consumer Tech & Gadgets",
		"Finance & Economy",
		"Finance & Economy > Markets",
		"Finance & Economy > Business & Startups",
		"Finance & Economy > Personal Finance",
		"Finance & Economy > Housing",
		"Finance & Economy > Careers & Workplace",
		"Science",
		"Science > Space",
		"Science > Climate & Energy",
		"Science > Environment & Weather",
		"Science > Health & Medicine",
		"Science > Health & Medicine > Nutrition & Longevity",
		"Science > History & Archaeology",
		"Sports",
		"Sports > Rugby",
		"Sports > Rugby > NZ All Blacks",
		"Sports > Football",
		"Sports > MLS",
		"Sports > MLS > San Diego FC",
		"Sports > Formula 1",
		"Sports > Formula 1 > Ferrari",
		"Sports > Formula 1 > McLaren",
		"Sports > NFL",
		"Sports > NFL > Philadelphia Eagles",
		"Sports > NFL > Kansas City Chiefs",
		"Sports > Baseball",
		"Sports > Baseball > New York Yankees",
		"Sports > Baseball > Los Angeles Dodgers",
		"Sports > NBA",
		"Sports > NBA > Boston Celtics",
		"Sports > NHL",
		"Sports > NHL > Utah Mammoth",
		"Sports > Basketball",
		"Sports > Golf",
		"Sports > Cycling",
		"Sports > MMA & Boxing",
		"Arts & Culture",
		"Arts & Culture > Board Games & Tabletop",
		"Lifestyle & Home",
		"Lifestyle & Home > Food & Cooking",
		"Lifestyle & Home > Travel & Aviation",
		"Lifestyle & Home > Home & Garden",
		"Lifestyle & Home > Fitness & Wellness",
		"Lifestyle & Home > Automotive & EVs > Electric Vehicles",
	}
	for _, p := range requiredPaths {
		if _, ok := cat.ByPath(p); !ok {
			t.Errorf("expected curated catalog to include path %q", p)
		}
	}

	// Verify full league team / constructor rosters under NFL, Baseball, NBA, NHL, MLS, and Formula 1.
	leagueCounts := map[string]int{
		"Sports > NFL":       32,
		"Sports > Baseball":  30,
		"Sports > NBA":       30,
		"Sports > NHL":       32,
		"Sports > MLS":       30,
		"Sports > Formula 1": 11,
	}
	for path, wantCount := range leagueCounts {
		node, ok := cat.ByPath(path)
		if !ok {
			t.Fatalf("missing %q", path)
		}
		if len(node.Children) != wantCount {
			t.Errorf("%q has %d teams/constructors, want %d", path, len(node.Children), wantCount)
		}
	}

	rugby, ok := cat.ByPath("Sports > Rugby")
	if !ok {
		t.Fatal("missing Sports > Rugby")
	}
	hasLeagueExclude := false
	for _, ex := range rugby.Exclude {
		if strings.EqualFold(ex, "rugby league") {
			hasLeagueExclude = true
			break
		}
	}
	if !hasLeagueExclude {
		t.Errorf("expected Sports > Rugby to exclude 'rugby league', got %v", rugby.Exclude)
	}

	// Verify ToConfig conversion preserves hierarchy and fields.
	cfgSports := roots[0].ToConfig()
	if cfgSports.Name != roots[0].Name || len(cfgSports.Keywords) != len(roots[0].Keywords) {
		t.Errorf("ToConfig mismatch: got %+v", cfgSports)
	}
}

func TestResolveWithAncestorsAndDefensiveCopies(t *testing.T) {
	cat := DefaultInterests()

	resolved, err := cat.ResolveWithAncestors([]string{
		"Sports > Rugby > NZ All Blacks",
		"Sports > Rugby",
		"Technology > Linux & Self-Hosting > Homelab & Containers",
		"Sports > Rugby > NZ All Blacks", // duplicate selection
		"   ",                            // blank ignored
	})
	if err != nil {
		t.Fatalf("ResolveWithAncestors failed: %v", err)
	}

	var gotPaths []string
	for _, n := range resolved {
		gotPaths = append(gotPaths, n.Path)
	}
	wantPaths := []string{
		"Technology",
		"Technology > Linux & Self-Hosting",
		"Technology > Linux & Self-Hosting > Homelab & Containers",
		"Sports",
		"Sports > Rugby",
		"Sports > Rugby > NZ All Blacks",
	}
	if len(gotPaths) != len(wantPaths) {
		t.Fatalf("got %d paths (%v), want %d (%v)", len(gotPaths), gotPaths, len(wantPaths), wantPaths)
	}
	for i := range wantPaths {
		if gotPaths[i] != wantPaths[i] {
			t.Errorf("resolved[%d] = %q, want %q", i, gotPaths[i], wantPaths[i])
		}
	}

	// Ancestors returns top-down chain excluding self.
	anc := cat.Ancestors("Sports > Rugby > NZ All Blacks")
	if len(anc) != 2 || anc[0].Path != "Sports" || anc[1].Path != "Sports > Rugby" {
		t.Errorf("unexpected ancestors for NZ All Blacks: %+v", anc)
	}

	// Unknown path fails with ErrUnknownInterestPath.
	if _, err := cat.ResolveWithAncestors([]string{"Does Not Exist"}); !errors.Is(err, ErrUnknownInterestPath) {
		t.Errorf("expected ErrUnknownInterestPath, got %v", err)
	}

	// Mutating returned copies must not corrupt cached catalog.
	n, _ := cat.ByPath("Sports > Rugby")
	n.Keywords[0] = "MUTATED"
	n2, _ := cat.ByPath("Sports > Rugby")
	if n2.Keywords[0] == "MUTATED" {
		t.Error("catalog returned aliased keyword slice; defensive copy violated")
	}
}

func TestParseInterestsYAMLValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		yaml string
	}{
		{
			name: "empty catalog",
			yaml: "interests: []\n",
		},
		{
			name: "duplicate path",
			yaml: `interests:
  - name: Tech
    keywords: ["software"]
    weight: 1.0
  - name: tech
    keywords: ["code"]
    weight: 1.0
`,
		},
		{
			name: "duplicate sibling slug",
			yaml: `interests:
  - name: "AI & ML"
    slug: "ai"
    keywords: ["ai"]
    weight: 1.0
  - name: "Artificial Intelligence"
    slug: "ai"
    keywords: ["ml"]
    weight: 1.0
`,
		},
		{
			name: "empty keywords",
			yaml: `interests:
  - name: Tech
    keywords: []
    weight: 1.0
`,
		},
		{
			name: "blank keyword",
			yaml: `interests:
  - name: Tech
    keywords: ["linux", "   "]
    weight: 1.0
`,
		},
		{
			name: "duplicate keyword",
			yaml: `interests:
  - name: Tech
    keywords: ["Linux", "linux"]
    weight: 1.0
`,
		},
		{
			name: "zero weight",
			yaml: `interests:
  - name: Tech
    keywords: ["linux"]
    weight: 0
`,
		},
		{
			name: "weight above max",
			yaml: `interests:
  - name: Tech
    keywords: ["linux"]
    weight: 25
`,
		},
		{
			name: "forbidden path separator in name",
			yaml: `interests:
  - name: "Sports > Rugby"
    keywords: ["rugby"]
    weight: 1.0
`,
		},
		{
			name: "exceeds max depth",
			yaml: `interests:
  - name: L1
    keywords: ["a"]
    weight: 1.0
    children:
      - name: L2
        keywords: ["b"]
        weight: 1.4
        children:
          - name: L3
            keywords: ["c"]
            weight: 1.8
            children:
              - name: L4
                keywords: ["d"]
                weight: 2.0
`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseInterestsYAML([]byte(tc.yaml)); err == nil {
				t.Errorf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}
