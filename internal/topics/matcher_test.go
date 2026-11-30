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
