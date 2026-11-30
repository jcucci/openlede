package dedup

import (
	"regexp"
	"sort"
	"strings"

	"github.com/jcucci/openlede/internal/store"
)

// Cluster groups multiple articles covering the same underlying news story.
type Cluster struct {
	PrimaryTopic string
	Score        float64
	Articles     []store.Article
}

var reWord = regexp.MustCompile(`[\p{L}\p{N}]{2,}`)

var stopWords = map[string]struct{}{
	"the": {}, "and": {}, "for": {}, "that": {}, "with": {}, "from": {}, "this": {},
	"are": {}, "was": {}, "were": {}, "will": {}, "have": {}, "has": {}, "had": {},
	"but": {}, "not": {}, "you": {}, "your": {}, "they": {}, "their": {}, "about": {},
	"into": {}, "over": {}, "after": {}, "before": {}, "says": {}, "said": {}, "new": {},
	"more": {}, "than": {}, "what": {}, "when": {}, "where": {}, "who": {}, "why": {},
	"how": {}, "its": {}, "out": {}, "all": {}, "can": {}, "could": {}, "would": {},
	"should": {}, "may": {}, "might": {}, "also": {}, "just": {}, "been": {}, "news": {},
}

// ClusterArticles removes exact duplicates and merges near-duplicate stories into clusters.
func ClusterArticles(articles []store.Article, similarityThreshold float64) []Cluster {
	if len(articles) == 0 {
		return nil
	}
	if similarityThreshold <= 0 || similarityThreshold > 1 {
		similarityThreshold = 0.38
	}

	// Step 1: exact content-hash & canonical-URL dedup (prefer open-copy or richer full text/excerpt).
	byHash := make(map[string]store.Article, len(articles))
	var unique []store.Article
	order := make([]string, 0, len(articles))
	for _, a := range articles {
		key := a.ContentHash
		if key == "" {
			key = a.CanonicalURL
		}
		if existing, ok := byHash[key]; ok {
			if shouldPrefer(a, existing) {
				byHash[key] = a
			}
			continue
		}
		byHash[key] = a
		order = append(order, key)
	}
	for _, key := range order {
		unique = append(unique, byHash[key])
	}

	// Sort highest relevance first so cluster leaders are the strongest representatives.
	sort.Slice(unique, func(i, j int) bool {
		if unique[i].RelevanceScore != unique[j].RelevanceScore {
			return unique[i].RelevanceScore > unique[j].RelevanceScore
		}
		return unique[i].PublishedAt.After(unique[j].PublishedAt)
	})

	// Step 2: similarity clustering against each cluster's leader tokens (avoids union drift).
	type internalCluster struct {
		leaderTitleTokens map[string]struct{}
		leaderBodyTokens  map[string]struct{}
		articles          []store.Article
	}

	var groups []internalCluster
	for _, art := range unique {
		tTok := tokenize(art.Title)
		bTok := tokenize(art.Title + " " + art.Excerpt)

		bestIdx := -1
		bestSim := 0.0
		for i := range groups {
			titleSim := jaccard(tTok, groups[i].leaderTitleTokens)
			bodySim := jaccard(bTok, groups[i].leaderBodyTokens)
			sim := 0.65*titleSim + 0.35*bodySim
			if titleSim >= 0.55 && sim < similarityThreshold {
				sim = similarityThreshold
			}
			if sim >= similarityThreshold && sim > bestSim {
				bestSim = sim
				bestIdx = i
			}
		}

		if bestIdx >= 0 {
			groups[bestIdx].articles = append(groups[bestIdx].articles, art)
		} else {
			groups = append(groups, internalCluster{
				leaderTitleTokens: tTok,
				leaderBodyTokens:  bTok,
				articles:          []store.Article{art},
			})
		}
	}

	out := make([]Cluster, 0, len(groups))
	for _, g := range groups {
		primaryTopic := "General"
		maxScore := -1.0
		for _, a := range g.articles {
			if a.RelevanceScore > maxScore {
				maxScore = a.RelevanceScore
				if len(a.MatchedTopics) > 0 {
					primaryTopic = a.MatchedTopics[0]
				}
			}
		}
		if maxScore < 0 {
			maxScore = 0
		}
		// Multi-source corroboration boosts story prominence slightly.
		corroborationBonus := 0.25 * float64(len(g.articles)-1)
		if corroborationBonus > 1.0 {
			corroborationBonus = 1.0
		}
		out = append(out, Cluster{
			PrimaryTopic: primaryTopic,
			Score:        maxScore + corroborationBonus,
			Articles:     g.articles,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Articles[0].PublishedAt.After(out[j].Articles[0].PublishedAt)
	})
	return out
}

func shouldPrefer(candidate, current store.Article) bool {
	if candidate.AllowCopy != current.AllowCopy {
		return candidate.AllowCopy
	}
	if len(candidate.FullText) != len(current.FullText) {
		return len(candidate.FullText) > len(current.FullText)
	}
	return len(candidate.Excerpt) > len(current.Excerpt)
}

func tokenize(s string) map[string]struct{} {
	words := reWord.FindAllString(strings.ToLower(s), -1)
	set := make(map[string]struct{}, len(words))
	var kept []string
	for _, w := range words {
		if _, isStop := stopWords[w]; isStop {
			continue
		}
		set[w] = struct{}{}
		kept = append(kept, w)
	}
	// Add bigrams for stronger proper-noun / phrase matching (e.g. "all_blacks").
	for i := 0; i+1 < len(kept); i++ {
		set[kept[i]+"_"+kept[i+1]] = struct{}{}
	}
	return set
}

func jaccard(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for k := range a {
		if _, ok := b[k]; ok {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}
