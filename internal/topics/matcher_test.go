package topics

import (
	"math"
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

func TestMatchWithEmbeddingsSupplementsKeywordsAndHonorsExclusions(t *testing.T) {
	tree := []store.Interest{
		{
			Name:     "Sports",
			Path:     "Sports",
			Keywords: []string{"championship"},
			Weight:   1.0,
			Enabled:  true,
			Children: []store.Interest{
				{
					Name:     "Rugby",
					Path:     "Sports > Rugby",
					Keywords: []string{"rugby"},
					Exclude:  []string{"nrl", "rugby league"},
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
		{
			Name:     "Technology",
			Path:     "Technology",
			Keywords: []string{"linux", "kernel"},
			Weight:   1.0,
			Enabled:  true,
		},
		{
			Name:     "Paused",
			Path:     "Paused",
			Keywords: []string{"space"},
			Weight:   2.0,
			Enabled:  false,
		},
	}

	intVecs := map[string][]float32{
		"Sports":                         {0.8, 0.2, 0, 0},
		"Sports > Rugby":                 {0.9, 0.1, 0, 0},
		"Sports > Rugby > NZ All Blacks": {1.0, 0, 0, 0},
		"Technology":                     {0, 0, 1.0, 0},
		"Paused":                         {0, 0, 0, 1.0},
	}

	// 1. Article omits all exact keywords ("New Zealand squad prepares for Auckland match"),
	// so keyword-only Match returns 0, while semantic matching finds the deepest specific child.
	title := "New Zealand national squad prepares for Auckland test"
	body := "Coaches finalized the starting fifteen ahead of Saturday night."
	if kw := Match(title, body, tree); kw.Score != 0 {
		t.Fatalf("expected keyword-only Match to miss, got %+v", kw)
	}
	semRes := MatchWithEmbeddings(title, body, tree, &SemanticOptions{
		ArticleEmbedding:   []float32{0.98, 0.05, 0, 0},
		InterestEmbeddings: intVecs,
		Threshold:          0.65,
	})
	if semRes.PrimaryTopic != "Sports > Rugby > NZ All Blacks" {
		t.Fatalf("expected semantic match to pick deepest specific child, got %+v", semRes)
	}
	if semRes.Score < 1.0 {
		t.Errorf("expected semantic match score >= 1.0, got %v", semRes.Score)
	}

	// 2. Semantic score supplements keyword score when both agree.
	kwOnly := Match("Linux 6.20 released", "New kernel scheduler improvements.", tree)
	both := MatchWithEmbeddings("Linux 6.20 released", "New kernel scheduler improvements.", tree, &SemanticOptions{
		ArticleEmbedding:   []float32{0, 0, 0.95, 0},
		InterestEmbeddings: intVecs,
		Threshold:          0.65,
	})
	if both.Score <= kwOnly.Score {
		t.Errorf("expected semantic similarity to boost keyword score (%v <= %v)", both.Score, kwOnly.Score)
	}

	// 3. Exclusions still veto semantically similar branches.
	vetoed := MatchWithEmbeddings("NRL finals preview", "Auckland derby excitement builds.", tree, &SemanticOptions{
		ArticleEmbedding:   []float32{1.0, 0, 0, 0},
		InterestEmbeddings: intVecs,
		Threshold:          0.65,
	})
	if vetoed.PrimaryTopic == "Sports > Rugby" || vetoed.PrimaryTopic == "Sports > Rugby > NZ All Blacks" {
		t.Errorf("expected exclusion to veto semantic match on Rugby branch, got %+v", vetoed)
	}

	// 4. Disabled nodes never match semantically, and below-threshold vectors do not match.
	paused := MatchWithEmbeddings("Orbital launch update", "Rocket reaches orbit.", tree, &SemanticOptions{
		ArticleEmbedding:   []float32{0, 0, 0, 1.0},
		InterestEmbeddings: intVecs,
		Threshold:          0.65,
	})
	if paused.Score != 0 {
		t.Errorf("expected disabled interest not to match semantically, got %+v", paused)
	}
	below := MatchWithEmbeddings("Local bake sale", "Community event downtown.", tree, &SemanticOptions{
		ArticleEmbedding:   []float32{0.3, 0.3, 0.3, 0.3},
		InterestEmbeddings: intVecs,
		Threshold:          0.80,
	})
	if below.Score != 0 {
		t.Errorf("expected below-threshold vector not to match, got %+v", below)
	}

	// 5. NaN threshold falls back cleanly to default instead of silently disabling semantic matching.
	nanRes := MatchWithEmbeddings(title, body, tree, &SemanticOptions{
		ArticleEmbedding:   []float32{0.98, 0.05, 0, 0},
		InterestEmbeddings: intVecs,
		Threshold:          math.NaN(),
	})
	if nanRes.PrimaryTopic != "Sports > Rugby > NZ All Blacks" {
		t.Errorf("expected NaN threshold to fall back to default semantic threshold, got %+v", nanRes)
	}
}

func TestFilterActiveMatchedPaths(t *testing.T) {
	tree := []store.Interest{
		{
			Name:    "Sports",
			Path:    "Sports",
			Enabled: true,
			Children: []store.Interest{
				{
					Name:     "NFL",
					Path:     "Sports > NFL",
					Keywords: []string{"nfl", "quarterback"},
					Exclude:  []string{"soccer"},
					Enabled:  true,
					Children: []store.Interest{
						{
							Name:     "Cincinnati Bengals",
							Path:     "Sports > NFL > Cincinnati Bengals",
							Keywords: []string{"bengals"},
							Enabled:  true,
						},
					},
				},
				{
					Name:    "Rugby",
					Path:    "Sports > Rugby",
					Enabled: false,
					Children: []store.Interest{
						{
							Name:    "NZ All Blacks",
							Path:    "Sports > Rugby > NZ All Blacks",
							Enabled: true,
						},
					},
				},
			},
		},
	}

	got := FilterActiveMatchedPaths("Sunday matchup recap", "Bengals win late.", []string{
		"Sports > NFL > Cincinnati Bengals",
		"Sports > Rugby > NZ All Blacks",
		"Sports > Deleted",
		"Sports > NFL > Cincinnati Bengals",
	}, tree)
	if len(got) != 1 || got[0] != "Sports > NFL > Cincinnati Bengals" {
		t.Fatalf("expected only active Bengals path, got %+v", got)
	}

	// Title exclusion on parent vetoes both parent and descendant.
	vetoed := FilterActiveMatchedPaths("Soccer match recap", "", []string{
		"Sports > NFL > Cincinnati Bengals",
		"Sports > NFL",
		"Sports",
	}, tree)
	if len(vetoed) != 1 || vetoed[0] != "Sports" {
		t.Fatalf("expected title exclusion to veto NFL subtree leaving Sports, got %+v", vetoed)
	}

	// Body/excerpt exclusion vetoes branch when neither node nor descendant hits title.
	bodyVetoed := FilterActiveMatchedPaths("Sunday matchup recap", "Premier League soccer highlights.", []string{
		"Sports > NFL > Cincinnati Bengals",
		"Sports > NFL",
		"Sports",
	}, tree)
	if len(bodyVetoed) != 1 || bodyVetoed[0] != "Sports" {
		t.Fatalf("expected body exclusion to veto NFL subtree leaving Sports, got %+v", bodyVetoed)
	}

	// Explicit descendant title hit rescues body exclusion (mirroring evalNode).
	rescued := FilterActiveMatchedPaths("Bengals win Sunday thriller", "Soccer fans also watched.", []string{
		"Sports > NFL > Cincinnati Bengals",
		"Sports > NFL",
	}, tree)
	if len(rescued) != 2 || rescued[0] != "Sports > NFL > Cincinnati Bengals" {
		t.Fatalf("expected descendant title hit to rescue body exclusion, got %+v", rescued)
	}
}
