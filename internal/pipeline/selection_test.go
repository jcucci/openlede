package pipeline

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/dedup"
	"github.com/jcucci/openlede/internal/rank"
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

type stubRanker struct {
	mu    sync.Mutex
	name  string
	calls []string
	seen  map[string][]rank.Candidate
	fn    func(ctx context.Context, topic string, candidates []rank.Candidate) (rank.Result, error)
}

func (s *stubRanker) Name() string {
	if s.name != "" {
		return s.name
	}
	return "openai:gpt-4o-mini"
}

func (s *stubRanker) Rank(ctx context.Context, topic string, candidates []rank.Candidate) (rank.Result, error) {
	s.mu.Lock()
	s.calls = append(s.calls, topic)
	if s.seen == nil {
		s.seen = make(map[string][]rank.Candidate)
	}
	cp := append([]rank.Candidate(nil), candidates...)
	s.seen[topic] = cp
	s.mu.Unlock()
	if s.fn != nil {
		return s.fn(ctx, topic, candidates)
	}
	return rank.Result{Provider: s.Name()}, nil
}

func TestSelectBalancedClustersWithRankerTriggersOnlyWhenCompeting(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	tree := []store.Interest{
		{Name: "Technology", Path: "Technology", MaxStories: 2},
		{Name: "Sports", Path: "Sports", MaxStories: 3},
		{Name: "Finance", Path: "Finance", MaxStories: 0},
	}

	// Technology: 4 clusters (exceeds cap 2 -> MUST trigger).
	// Sports: 2 clusters (<= cap 3, fits easily in daily cap 10 -> MUST NOT trigger).
	// Finance: 1 cluster (single candidate -> MUST NOT trigger).
	candidates := []dedup.Cluster{
		makeTestCluster("tech-fluff-1", "Technology", 9.0, now, "Top 10 keyboard listicle"),
		makeTestCluster("tech-fluff-2", "Technology", 8.0, now.Add(-1*time.Minute), "Clickbait gadget rumors"),
		makeTestCluster("tech-deep-1", "Technology", 3.0, now.Add(-2*time.Minute), "Major Linux kernel security fix"),
		makeTestCluster("tech-deep-2", "Technology", 2.0, now.Add(-3*time.Minute), "Open-source SQLite replication breakthrough"),
		makeTestCluster("sport-1", "Sports", 5.0, now, "Rugby test preview"),
		makeTestCluster("sport-2", "Sports", 4.0, now.Add(-1*time.Minute), "Squad named"),
		makeTestCluster("fin-1", "Finance", 6.0, now, "Central bank rate decision"),
	}

	var usageEvents []rank.Result
	rk := &stubRanker{
		name: "anthropic:claude-haiku-4-5",
		fn: func(_ context.Context, topic string, cands []rank.Candidate) (rank.Result, error) {
			grades := make(map[string]rank.Grade, len(cands))
			for _, c := range cands {
				score := 2.0
				if c.Title == "Major Linux kernel security fix" {
					score = 9.5
				} else if c.Title == "Open-source SQLite replication breakthrough" {
					score = 8.5
				}
				grades[c.ClusterID] = rank.Grade{ClusterID: c.ClusterID, Score: score}
			}
			return rank.Result{
				Grades:           grades,
				Provider:         "anthropic:claude-haiku-4-5",
				PromptTokens:     500,
				CompletionTokens: 150,
				CostUSD:          0.00125,
				CostKnown:        true,
			}, nil
		},
	}

	selected, rankedCount, err := SelectBalancedClustersWithRanker(context.Background(), candidates, tree, 0, 10, RankSelectionOptions{
		Ranker:                   rk,
		MaxCandidatesPerInterest: 20,
		OnUsage:                  func(res rank.Result) { usageEvents = append(usageEvents, res) },
	})
	if err != nil {
		t.Fatalf("SelectBalancedClustersWithRanker failed: %v", err)
	}
	if rankedCount != 1 {
		t.Errorf("expected exactly 1 topic ranked (Technology), got %d (calls=%v)", rankedCount, rk.calls)
	}
	if len(rk.calls) != 1 || rk.calls[0] != "Technology" {
		t.Errorf("expected ranker called only for Technology, got %v", rk.calls)
	}
	if len(usageEvents) != 1 || usageEvents[0].PromptTokens != 500 {
		t.Errorf("expected 1 usage event with 500 prompt tokens, got %+v", usageEvents)
	}

	// Verify Technology was trimmed to cap=2 keeping the two AI-promoted stories, not the fluff.
	var techKeys []string
	for _, cl := range selected {
		if cl.PrimaryTopic == "Technology" {
			techKeys = append(techKeys, cl.Key)
		}
	}
	if len(techKeys) != 2 || techKeys[0] != "tech-deep-1" || techKeys[1] != "tech-deep-2" {
		t.Errorf("expected AI-promoted [tech-deep-1, tech-deep-2], got %v", techKeys)
	}
}

func TestSelectBalancedClustersWithRankerDailyBudgetAndMaxCandidatesCap(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	// No per-interest cap (0), daily budget = 5:
	// TopicA has 6 candidates (will be truncated by daily cap -> MUST trigger, capped to max_candidates=4).
	// TopicB has 2 candidates (min(6,2)+min(2,2) = 4 <= 5, all 2 fit -> MUST NOT trigger).
	var candidates []dedup.Cluster
	for i := 0; i < 6; i++ {
		candidates = append(candidates, makeTestCluster(
			fmt.Sprintf("a-%d", i), "TopicA", 10.0-float64(i), now.Add(-time.Duration(i)*time.Minute), fmt.Sprintf("Story A%d", i),
		))
	}
	for i := 0; i < 2; i++ {
		candidates = append(candidates, makeTestCluster(
			fmt.Sprintf("b-%d", i), "TopicB", 5.0-float64(i), now.Add(-time.Duration(i)*time.Minute), fmt.Sprintf("Story B%d", i),
		))
	}

	rk := &stubRanker{
		name: "openai:gpt-4o-mini",
		fn: func(_ context.Context, topic string, cands []rank.Candidate) (rank.Result, error) {
			grades := make(map[string]rank.Grade, len(cands))
			for i, c := range cands {
				// Reverse preference inside the 4-candidate batch so c4 becomes #1.
				grades[c.ClusterID] = rank.Grade{ClusterID: c.ClusterID, Score: float64(4 + i)}
			}
			return rank.Result{Grades: grades, Provider: "openai:gpt-4o-mini"}, nil
		},
	}

	selected, rankedCount, err := SelectBalancedClustersWithRanker(context.Background(), candidates, nil, 0, 5, RankSelectionOptions{
		Ranker:                   rk,
		MaxCandidatesPerInterest: 4,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rankedCount != 1 || len(rk.calls) != 1 || rk.calls[0] != "TopicA" {
		t.Fatalf("expected only TopicA ranked, got count=%d calls=%v", rankedCount, rk.calls)
	}
	if len(rk.seen["TopicA"]) != 4 {
		t.Errorf("expected candidate batch capped at max_candidates=4, got %d", len(rk.seen["TopicA"]))
	}
	if len(selected) != 5 {
		t.Fatalf("expected 5 selected stories, got %d", len(selected))
	}
	// TopicA's top story should now be a-3 (promoted from 4th to 1st within the 4-candidate batch).
	foundA3 := false
	for _, cl := range selected {
		if cl.Key == "a-3" {
			foundA3 = true
		}
	}
	if !foundA3 {
		t.Errorf("expected AI-promoted cluster a-3 to be selected, got %+v", selected)
	}
}

func TestSelectBalancedClustersWithRankerFallbackOnErrorAndPartialResponse(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	candidates := []dedup.Cluster{
		makeTestCluster("k1", "Tech", 8.0, now, "Det 1"),
		makeTestCluster("k2", "Tech", 6.0, now.Add(-1*time.Minute), "Det 2"),
		makeTestCluster("k3", "Tech", 4.0, now.Add(-2*time.Minute), "Det 3"),
	}
	wantDeterministic := SelectBalancedClusters(candidates, nil, 2, 10)

	// Case 1: Ranker returns HTTP/timeout error with no usage.
	errRanker := &stubRanker{
		name: "gemini:gemini-2.5-flash",
		fn: func(_ context.Context, _ string, _ []rank.Candidate) (rank.Result, error) {
			return rank.Result{Provider: "gemini:gemini-2.5-flash"}, errors.New("timeout")
		},
	}
	gotErr, rankedErr, err := SelectBalancedClustersWithRanker(context.Background(), candidates, nil, 2, 10, RankSelectionOptions{Ranker: errRanker})
	if err != nil {
		t.Fatalf("expected graceful fallback on ranker error, got err=%v", err)
	}
	if rankedErr != 0 || len(gotErr) != len(wantDeterministic) || gotErr[0].Key != wantDeterministic[0].Key || gotErr[1].Key != wantDeterministic[1].Key {
		t.Errorf("expected exact deterministic fallback, got %+v want %+v", gotErr, wantDeterministic)
	}

	// Case 2: Ranker returns partial grades with nil error AND billed tokens -> must fall back AND still report usage!
	var billed rank.Result
	partialRanker := &stubRanker{
		name: "openai:gpt-4o-mini",
		fn: func(_ context.Context, _ string, cands []rank.Candidate) (rank.Result, error) {
			return rank.Result{
				Grades:           map[string]rank.Grade{cands[0].ClusterID: {ClusterID: cands[0].ClusterID, Score: 2.0}},
				Provider:         "openai:gpt-4o-mini",
				PromptTokens:     320,
				CompletionTokens: 90,
				CostUSD:          0.000102,
				CostKnown:        true,
			}, nil
		},
	}
	gotPartial, rankedPartial, err := SelectBalancedClustersWithRanker(context.Background(), candidates, nil, 2, 10, RankSelectionOptions{
		Ranker:  partialRanker,
		OnUsage: func(res rank.Result) { billed = res },
	})
	if err != nil {
		t.Fatalf("expected graceful fallback on partial grades, got err=%v", err)
	}
	if rankedPartial != 0 {
		t.Errorf("expected rankedPartial=0 on partial fallback, got %d", rankedPartial)
	}
	if gotPartial[0].Key != wantDeterministic[0].Key || gotPartial[1].Key != wantDeterministic[1].Key {
		t.Errorf("expected deterministic fallback on partial grades, got %+v want %+v", gotPartial, wantDeterministic)
	}
	if billed.PromptTokens != 320 || billed.CompletionTokens != 90 {
		t.Errorf("expected billed usage recorded despite partial fallback, got %+v", billed)
	}
}

func TestSelectBalancedClustersWithRankerConcurrentTopicsProviderFallbackAndScoreScaling(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	// 3 competing topics (each has 4 candidates, cap=2) -> must run concurrently when Concurrency >= 2,
	// preserve deterministic OnUsage order, fill empty res.Provider from Ranker.Name(),
	// preserve high-weight score envelopes (>10) against ungraded high-weight topics,
	// and clamp ungraded tail clusters below graded clusters.
	var candidates []dedup.Cluster
	for _, topic := range []string{"Alpha", "Beta", "Gamma"} {
		for i := 0; i < 4; i++ {
			base := 15.0 - float64(i) // high-weight topic (> 10)
			candidates = append(candidates, makeTestCluster(
				fmt.Sprintf("%s-%d", topic, i), topic, base, now.Add(-time.Duration(i)*time.Minute), fmt.Sprintf("%s story %d", topic, i),
			))
		}
	}
	// Ungraded sibling topic with 1 story at score 12.0 (must NOT outrank a 9.5/10 AI-graded story from a 15.0-scale topic).
	candidates = append(candidates, makeTestCluster("ungraded-1", "Delta", 12.0, now, "Delta ungraded"))

	var inFlight, maxInFlight atomic.Int32
	var usageTopics []string
	rk := &stubRanker{
		name: "openai:gpt-4o-mini",
		fn: func(_ context.Context, topic string, cands []rank.Candidate) (rank.Result, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(30 * time.Millisecond)
			inFlight.Add(-1)

			grades := make(map[string]rank.Grade, len(cands))
			for i, c := range cands {
				score := 2.0
				if i == len(cands)-1 {
					score = 9.5
				}
				grades[c.ClusterID] = rank.Grade{ClusterID: c.ClusterID, Score: score}
			}
			// Intentionally omit Provider to verify fallback to Ranker.Name() before OnUsage.
			return rank.Result{
				Grades:           grades,
				PromptTokens:     len(topic) * 100,
				CompletionTokens: 50,
				CostKnown:        true,
			}, nil
		},
	}

	selected, rankedCount, err := SelectBalancedClustersWithRanker(context.Background(), candidates, nil, 2, 10, RankSelectionOptions{
		Ranker:                   rk,
		MaxCandidatesPerInterest: 3, // leaves 1 ungraded tail item per topic
		Concurrency:              3,
		OnUsage: func(res rank.Result) {
			if res.Provider != "openai:gpt-4o-mini" {
				t.Errorf("expected empty res.Provider defaulted to Ranker.Name(), got %q", res.Provider)
			}
			usageTopics = append(usageTopics, fmt.Sprintf("%d", res.PromptTokens))
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rankedCount != 3 {
		t.Fatalf("expected 3 topics ranked, got %d", rankedCount)
	}
	if maxInFlight.Load() < 2 {
		t.Errorf("expected concurrent ranking across competing topics (maxInFlight >= 2), got %d", maxInFlight.Load())
	}
	// Usage events must be emitted in deterministic alphabetical topic order: Alpha (500), Beta (400), Gamma (500).
	if len(usageTopics) != 3 || usageTopics[0] != "500" || usageTopics[1] != "400" || usageTopics[2] != "500" {
		t.Errorf("expected deterministic OnUsage order [500 400 500], got %v", usageTopics)
	}
	// Top AI-graded stories from high-weight (15.0) topics must outrank ungraded Delta (12.0).
	if selected[0].PrimaryTopic == "Delta" {
		t.Errorf("expected high-weight AI-graded 9.5/10 story to outrank ungraded Delta(12.0), got top=%+v", selected[0])
	}

	// Verify ungraded tail clamping when limit == 0 allows both graded batch and ungraded tail to survive.
	tailCands := []dedup.Cluster{
		makeTestCluster("t0", "TailTopic", 9.0, now, "T0"),
		makeTestCluster("t1", "TailTopic", 8.0, now.Add(-1*time.Minute), "T1"),
		makeTestCluster("t2", "TailTopic", 7.0, now.Add(-2*time.Minute), "T2"),
		makeTestCluster("t3", "TailTopic", 6.0, now.Add(-3*time.Minute), "T3"), // ungraded tail (base 6.0)
	}
	tailRanker := &stubRanker{
		name: "ollama:llama3.2",
		fn: func(_ context.Context, _ string, cands []rank.Candidate) (rank.Result, error) {
			grades := make(map[string]rank.Grade, len(cands))
			for _, c := range cands {
				grades[c.ClusterID] = rank.Grade{ClusterID: c.ClusterID, Score: 2.0} // blended ~2.0 < tail base 6.0
			}
			return rank.Result{Grades: grades, Provider: "ollama:llama3.2"}, nil
		},
	}
	// Daily budget=3 triggers grading (4 > 3), MaxCandidatesPerInterest=2 grades t0,t1 and clamps t2,t3 below them.
	tailSelected, _, err := SelectBalancedClustersWithRanker(context.Background(), tailCands, nil, 0, 3, RankSelectionOptions{
		Ranker:                   tailRanker,
		MaxCandidatesPerInterest: 2,
	})
	if err != nil {
		t.Fatalf("tail clamping error: %v", err)
	}
	if len(tailSelected) != 3 || tailSelected[2].Key != "t2" {
		t.Fatalf("expected graded [t0, t1] ahead of clamped ungraded tail t2, got %+v", tailSelected)
	}
	if tailSelected[2].Score >= tailSelected[1].Score {
		t.Errorf("expected ungraded tail score (%.4f) strictly below lowest graded score (%.4f)", tailSelected[2].Score, tailSelected[1].Score)
	}
}
