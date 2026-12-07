package pipeline

import (
	"fmt"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/dedup"
	"github.com/jcucci/openlede/internal/store"
)

func makeTestCluster(key, topic string, score float64, publishedAt time.Time, title string) dedup.Cluster {
	return dedup.Cluster{
		Key:          key,
		PrimaryTopic: topic,
		Score:        score,
		Articles: []store.Article{
			{
				CanonicalURL: "https://example.org/" + key,
				Title:        title,
				PublishedAt:  publishedAt,
			},
		},
	}
}

func TestResolveEffectiveTopicLimitHierarchyAndFallback(t *testing.T) {
	tree := []store.Interest{
		{
			Name:       "Sports",
			Path:       "Sports",
			MaxStories: 4,
			Children: []store.Interest{
				{
					Name:       "Rugby",
					Path:       "Sports > Rugby",
					MaxStories: 0, // inherits Sports (4)
					Children: []store.Interest{
						{
							Name:       "NZ All Blacks",
							Path:       "Sports > Rugby > NZ All Blacks",
							MaxStories: 8, // explicit child override looser than parent & global
						},
						{
							Name:       "Six Nations",
							Path:       "Sports > Rugby > Six Nations",
							MaxStories: 0, // skips zero parent Rugby -> inherits Sports (4)
						},
					},
				},
				{
					Name:       "Cricket",
					Path:       "Sports > Cricket",
					MaxStories: 2, // explicit override tighter than Sports (4)
					Children: []store.Interest{
						{
							Name:       "Black Caps",
							Path:       "Sports > Cricket > Black Caps",
							MaxStories: 0, // inherits nearest ancestor Cricket (2), not Sports (4)
						},
					},
				},
			},
		},
		{
			Name:       "Finance",
			Path:       "Finance",
			MaxStories: 3,
		},
		{
			Name:       "Technology",
			Path:       "Technology",
			MaxStories: 0,
			Children: []store.Interest{
				{
					Name:       "Linux",
					Path:       "Technology > Linux",
					MaxStories: 0,
				},
			},
		},
	}

	limits := buildTopicLimitsMap(tree)

	cases := []struct {
		topic       string
		globalLimit int
		want        int
	}{
		{"Sports", 5, 4},
		{"Sports > Rugby", 5, 4},
		{"Sports > Rugby > NZ All Blacks", 5, 8},
		{"Sports > Rugby > Six Nations", 5, 4},
		{"Sports > Cricket", 5, 2},
		{"Sports > Cricket > Black Caps", 5, 2},
		{"Finance", 5, 3},
		{"Technology", 5, 5},
		{"Technology > Linux", 5, 5},
		{"Technology > Linux", 0, 0},
		{"General", 5, 5},
		{"General", 0, 0},
		{"", 3, 3},
	}
	for _, tc := range cases {
		if got := resolveEffectiveTopicLimit(tc.topic, limits, tc.globalLimit); got != tc.want {
			t.Errorf("resolveEffectiveTopicLimit(%q, global=%d) = %d, want %d", tc.topic, tc.globalLimit, got, tc.want)
		}
	}
}

func TestSelectBalancedClustersPreventsMonopolizationAndRespectsCaps(t *testing.T) {
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	tree := []store.Interest{
		{Name: "Finance", Path: "Finance", MaxStories: 2},
		{Name: "Technology", Path: "Technology", MaxStories: 0},
		{
			Name:       "Sports",
			Path:       "Sports",
			MaxStories: 3,
			Children: []store.Interest{
				{Name: "NZ All Blacks", Path: "Sports > NZ All Blacks", MaxStories: 6},
			},
		},
	}

	// 10 high-scoring Tech clusters, 6 Finance clusters (capped at 2), 4 NZ All Blacks clusters (override 6),
	// and 3 World & Science clusters (inherits global).
	var candidates []dedup.Cluster
	for i := 0; i < 10; i++ {
		candidates = append(candidates, makeTestCluster(
			fmt.Sprintf("tech-%d", i), "Technology", 20.0-float64(i)*0.5, base.Add(-time.Duration(i)*time.Minute), fmt.Sprintf("Tech %d", i),
		))
	}
	for i := 0; i < 6; i++ {
		candidates = append(candidates, makeTestCluster(
			fmt.Sprintf("fin-%d", i), "Finance", 18.0-float64(i)*0.5, base.Add(-time.Duration(i)*time.Minute), fmt.Sprintf("Finance %d", i),
		))
	}
	for i := 0; i < 4; i++ {
		candidates = append(candidates, makeTestCluster(
			fmt.Sprintf("ab-%d", i), "Sports > NZ All Blacks", 12.0-float64(i)*0.5, base.Add(-time.Duration(i)*time.Minute), fmt.Sprintf("All Blacks %d", i),
		))
	}
	for i := 0; i < 3; i++ {
		candidates = append(candidates, makeTestCluster(
			fmt.Sprintf("sci-%d", i), "World & Science", 6.0-float64(i)*0.5, base.Add(-time.Duration(i)*time.Minute), fmt.Sprintf("Science %d", i),
		))
	}

	// Global cap = 4, daily budget = 10:
	// Surviving after per-topic caps: Tech (4), Finance (2), NZ All Blacks (4), Science (3).
	// Round 0: Tech0(20), Fin0(18), AB0(12), Sci0(6) -> 4
	// Round 1: Tech1(19.5), Fin1(17.5), AB1(11.5), Sci1(5.5) -> 8 (Finance exhausted at cap 2)
	// Round 2: Tech2(19), AB2(11), Sci2(5) -> need 2 -> Tech2(19), AB2(11) -> 10!
	selected := SelectBalancedClusters(candidates, tree, 4, 10)
	if len(selected) != 10 {
		t.Fatalf("expected 10 selected clusters, got %d", len(selected))
	}

	counts := make(map[string]int)
	for _, cl := range selected {
		counts[cl.PrimaryTopic]++
	}
	if counts["Finance"] != 2 {
		t.Errorf("expected Finance capped at 2, got %d", counts["Finance"])
	}
	if counts["Technology"] != 3 {
		t.Errorf("expected Technology=3, got %d", counts["Technology"])
	}
	if counts["Sports > NZ All Blacks"] != 3 {
		t.Errorf("expected Sports > NZ All Blacks=3, got %d", counts["Sports > NZ All Blacks"])
	}
	if counts["World & Science"] != 2 {
		t.Errorf("expected World & Science=2 (not crowded out by high-scoring Tech), got %d", counts["World & Science"])
	}

	// Verify final ordering is strictly descending by score.
	for i := 1; i < len(selected); i++ {
		if selected[i].Score > selected[i-1].Score {
			t.Errorf("expected descending prominence order at index %d: %.2f > %.2f", i, selected[i].Score, selected[i-1].Score)
		}
	}

	// When global cap is 0 (unlimited) and Tech has 10 high-scoring stories while Science has 2 low-scoring stories,
	// balanced selection still guarantees Science isn't crowded out of a 6-story edition.
	unbounded := SelectBalancedClusters(candidates, nil, 0, 6)
	if len(unbounded) != 6 {
		t.Fatalf("expected 6 clusters with global cap=0, got %d", len(unbounded))
	}
	unboundedCounts := make(map[string]int)
	for _, cl := range unbounded {
		unboundedCounts[cl.PrimaryTopic]++
	}
	for _, topic := range []string{"Technology", "Finance", "Sports > NZ All Blacks", "World & Science"} {
		if unboundedCounts[topic] == 0 {
			t.Errorf("expected topic %q to be represented in balanced 6-story edition, counts=%+v", topic, unboundedCounts)
		}
	}
}

func TestSelectBalancedClustersDeterministicAcrossInputOrders(t *testing.T) {
	t1 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)

	input := []dedup.Cluster{
		makeTestCluster("k-b2", "Beta", 5.0, t1, "Beta older"),
		makeTestCluster("k-a1", "Alpha", 5.0, t2, "Alpha newer"),
		makeTestCluster("k-b1", "Beta", 5.0, t2, "Beta newer"),
		makeTestCluster("k-a2", "Alpha", 5.0, t1, "Alpha older"),
		makeTestCluster("k-c1", "Gamma", 5.0, t2, "Gamma newer"),
		makeTestCluster("k-a3", "Alpha", 4.0, t2, "Alpha lower"),
	}

	want := SelectBalancedClusters(input, nil, 2, 4)
	if len(want) != 4 {
		t.Fatalf("expected 4 clusters, got %d", len(want))
	}
	// Round 0 picks Alpha(5.0,t2), Beta(5.0,t2), Gamma(5.0,t2); Round 1 picks Alpha(5.0,t1) over Beta(5.0,t1) by topic tie-break.
	wantKeys := []string{"k-a1", "k-b1", "k-c1", "k-a2"}
	for i, key := range wantKeys {
		if want[i].Key != key {
			t.Errorf("pos %d: got key=%q, want %q (all=%v)", i, want[i].Key, key, want)
		}
	}

	// Reversing input order must produce the exact same result.
	reversed := make([]dedup.Cluster, len(input))
	for i := range input {
		reversed[i] = input[len(input)-1-i]
	}
	got := SelectBalancedClusters(reversed, nil, 2, 4)
	if len(got) != len(want) {
		t.Fatalf("reversed length mismatch: got %d want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Key != want[i].Key {
			t.Errorf("non-deterministic ordering at pos %d: reversed gave %q, want %q", i, got[i].Key, want[i].Key)
		}
	}
}

func TestSelectBalancedClustersDailyBudgetSmallerThanTopicCount(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	clusters := []dedup.Cluster{
		makeTestCluster("low", "LowTopic", 2.0, now, "Low"),
		makeTestCluster("high", "HighTopic", 9.0, now, "High"),
		makeTestCluster("mid", "MidTopic", 5.0, now, "Mid"),
	}

	// When max_stories_per_day=1, the single highest-prominence cluster wins.
	one := SelectBalancedClusters(clusters, nil, 0, 1)
	if len(one) != 1 || one[0].Key != "high" {
		t.Fatalf("expected single highest-prominence cluster 'high', got %+v", one)
	}

	// When max_stories_per_day=2 across 3 topics, top 2 topics win.
	two := SelectBalancedClusters(clusters, nil, 0, 2)
	if len(two) != 2 || two[0].Key != "high" || two[1].Key != "mid" {
		t.Fatalf("expected [high, mid], got %+v", two)
	}
}
