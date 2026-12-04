package topics

import (
	"testing"

	"github.com/jcucci/openlede/internal/store"
)

func TestHierarchicalMatchAndUnicodeSymbols(t *testing.T) {
	tree := []store.Interest{
		{
			Name:     "Sports",
			Path:     "Sports",
			Keywords: []string{"championship", "test match"},
			Weight:   1.0,
			Enabled:  true,
			Children: []store.Interest{
				{
					Name:     "Rugby",
					Path:     "Sports > Rugby",
					Keywords: []string{"rugby", "super rugby"},
					Exclude:  []string{"rugby league", "nrl"},
					Weight:   1.4,
					Enabled:  true,
					Children: []store.Interest{
						{
							Name:     "NZ All Blacks",
							Path:     "Sports > Rugby > NZ All Blacks",
							Keywords: []string{"all blacks", "eden park", "māori"},
							Weight:   2.0,
							Enabled:  true,
						},
					},
				},
			},
		},
		{
			Name:     "Dev",
			Path:     "Dev",
			Keywords: []string{"C++", ".NET"},
			Weight:   1.5,
			Enabled:  true,
		},
	}

	ab := Match("All Blacks defeat Ireland in thrilling rugby test match at Eden Park", "New Zealand dominated the final ten minutes.", tree)
	if ab.PrimaryTopic != "Sports > Rugby > NZ All Blacks" {
		t.Fatalf("expected NZ All Blacks primary topic, got %q", ab.PrimaryTopic)
	}

	// Title match on All Blacks must survive an incidental body mention of "former NRL star".
	crossCode := Match("All Blacks select new wing for Eden Park", "The former NRL player switched codes to rugby union.", tree)
	if crossCode.PrimaryTopic != "Sports > Rugby > NZ All Blacks" {
		t.Errorf("expected title-matched child to survive incidental body exclusion, got %q", crossCode.PrimaryTopic)
	}

	// Actual rugby league headline is vetoed.
	league := Match("NRL rugby league finals kick off this weekend", "Melbourne Storm prepare for clash.", tree)
	if league.PrimaryTopic != "" {
		t.Errorf("expected rugby league headline to be vetoed, got %q", league.PrimaryTopic)
	}

	// Unicode keyword match.
	maori := Match("Māori All Blacks squad named for tour", "Matches scheduled across Japan.", tree)
	if maori.PrimaryTopic != "Sports > Rugby > NZ All Blacks" {
		t.Errorf("expected Unicode keyword Māori to match, got %q", maori.PrimaryTopic)
	}

	// Symbol keywords: "C++" and ".NET" match, but plain "c" or "fishing net" must NOT!
	cpp := Match("Modern C++26 features previewed by committee", "Performance gains for .NET interop.", tree)
	if cpp.PrimaryTopic != "Dev" {
		t.Errorf("expected C++ / .NET to match Dev, got %q", cpp.PrimaryTopic)
	}
	notNet := Match("Vitamin C and fishing net regulations updated", "Coastal fisheries report.", tree)
	if notNet.PrimaryTopic == "Dev" {
		t.Errorf("expected plain 'C' and 'net' NOT to match C++/.NET, got %+v", notNet)
	}
}

func TestDisabledParentSuppressesChildMatching(t *testing.T) {
	// 1. Disabled root suppresses enabled child and grandchild; all-paused tree returns no match (not General).
	allPaused := []store.Interest{
		{
			Name:     "Sports",
			Path:     "Sports",
			Keywords: []string{"test match"},
			Weight:   1.0,
			Enabled:  false,
			Children: []store.Interest{
				{
					Name:     "Rugby",
					Path:     "Sports > Rugby",
					Keywords: []string{"rugby"},
					Weight:   1.4,
					Enabled:  true,
					Children: []store.Interest{
						{
							Name:     "NZ All Blacks",
							Path:     "Sports > Rugby > NZ All Blacks",
							Keywords: []string{"all blacks", "eden park"},
							Weight:   2.0,
							Enabled:  true,
						},
					},
				},
			},
		},
	}

	res := Match("All Blacks defeat Ireland in rugby test match at Eden Park", "Thrilling match in Auckland.", allPaused)
	if res.PrimaryTopic != "" || res.Score != 0 {
		t.Fatalf("expected disabled root to suppress all descendants without General fallback, got %+v", res)
	}

	// 2. Empty (unconfigured) tree still falls back to General.
	unconfigured := Match("Any headline", "Any body", nil)
	if unconfigured.PrimaryTopic != "General" || unconfigured.Score != 1.0 {
		t.Fatalf("expected unconfigured tree to fall back to General, got %+v", unconfigured)
	}

	// 3. Disabled middle node suppresses its enabled grandchild and does NOT rescue parent body exclusions.
	middlePaused := []store.Interest{
		{
			Name:     "Sports",
			Path:     "Sports",
			Keywords: []string{"championship"},
			Exclude:  []string{"nrl"},
			Weight:   1.0,
			Enabled:  true,
			Children: []store.Interest{
				{
					Name:     "Rugby",
					Path:     "Sports > Rugby",
					Keywords: []string{"rugby"},
					Weight:   1.4,
					Enabled:  false,
					Children: []store.Interest{
						{
							Name:     "NZ All Blacks",
							Path:     "Sports > Rugby > NZ All Blacks",
							Keywords: []string{"all blacks"},
							Weight:   2.0,
							Enabled:  true,
						},
					},
				},
			},
		},
	}

	suppressed := Match("All Blacks championship preview", "Former NRL star watches from the stands.", middlePaused)
	if suppressed.PrimaryTopic != "Sports" {
		t.Errorf("expected Sports title match only (not disabled Rugby > NZ All Blacks), got %+v", suppressed)
	}
	bodyVetoed := Match("All Blacks name squad", "Championship coverage mentions NRL.", middlePaused)
	if bodyVetoed.PrimaryTopic != "" || bodyVetoed.Score != 0 {
		t.Errorf("expected disabled descendant not to rescue parent body exclusion, got %+v", bodyVetoed)
	}
}
