package dedup

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"

	"github.com/jcucci/openlede/internal/embed"
	"github.com/jcucci/openlede/internal/store"
)

const maxSignatureArticles = 5

// Cluster groups multiple articles covering the same underlying news story.
type Cluster struct {
	Key                 string
	PrimaryTopic        string
	Score               float64
	Articles            []store.Article
	IsUpdate            bool
	PreviousEditionDate string
	Signature           string
	Embedding           []float32
}

// ClusterOptions configures lexical (Jaccard) and optional semantic (cosine) clustering.
type ClusterOptions struct {
	SimilarityThreshold float64 // Jaccard threshold (default 0.38)
	SemanticThreshold   float64 // Cosine similarity threshold in (0, 1]; <= 0 disables semantic clustering
}

// PriorHistory holds previously published article references and story signatures
// from editions strictly earlier than the edition currently being built.
type PriorHistory struct {
	ArticleIDs    map[int64]struct{}
	ContentHashes map[string]struct{}
	Stories       []store.PriorStoryRef
}

// CrossDayOptions configures cross-day deduplication and developing-story updates.
type CrossDayOptions struct {
	SimilarityThreshold float64
	SemanticThreshold   float64 // Cosine similarity threshold in (0, 1]; <= 0 disables semantic clustering
	MinUpdateArticles   int
}

// CrossDayResult reports surviving clusters alongside cross-day deduplication metrics.
type CrossDayResult struct {
	Clusters             []Cluster
	SkippedPriorArticles int
	SkippedPriorStories  int
	UpdateStories        int
}

type articleSignature struct {
	TitleTokens []string `json:"t"`
	BodyTokens  []string `json:"b"`
}

type clusterSignatureDoc struct {
	Articles []articleSignature `json:"articles"`
}

type tokenPair struct {
	title map[string]struct{}
	body  map[string]struct{}
}

type tokenizedArticle struct {
	article store.Article
	tokens  tokenPair
}

type tokenizedGroup struct {
	leader          tokenPair
	leaderEmbedding []float32
	items           []tokenizedArticle
}

type parsedPrior struct {
	ref       store.PriorStoryRef
	pairs     []tokenPair
	embedding []float32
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
	return ClusterArticlesWithOptions(articles, ClusterOptions{
		SimilarityThreshold: similarityThreshold,
	})
}

// ClusterArticlesWithOptions removes exact duplicates and clusters stories using Jaccard
// lexical similarity supplemented by optional cosine similarity when opts.SemanticThreshold > 0.
func ClusterArticlesWithOptions(articles []store.Article, opts ClusterOptions) []Cluster {
	if len(articles) == 0 {
		return nil
	}
	threshold := opts.SimilarityThreshold
	if threshold <= 0 || threshold > 1 {
		threshold = 0.38
	}

	groups := clusterTokenized(articles, threshold, opts.SemanticThreshold)
	out := make([]Cluster, 0, len(groups))
	for _, g := range groups {
		out = append(out, buildClusterFromTokenized(g.items, false, ""))
	}

	sortClusters(out)
	return out
}

// ClusterArticlesCrossDay excludes articles already published in prior editions, clusters the
// remaining fresh articles, and compares them against prior story signatures. Previously covered
// stories are suppressed unless they receive at least MinUpdateArticles new corroborating articles,
// in which case they resurface marked as an Update.
func ClusterArticlesCrossDay(articles []store.Article, prior PriorHistory, opts CrossDayOptions) CrossDayResult {
	threshold := opts.SimilarityThreshold
	if threshold <= 0 || threshold > 1 {
		threshold = 0.38
	}
	semanticThreshold := opts.SemanticThreshold
	minUpdate := opts.MinUpdateArticles
	if minUpdate <= 0 {
		minUpdate = 2
	}

	// Step 1: drop articles already published in prior editions (by ID or exact content hash).
	fresh := make([]store.Article, 0, len(articles))
	skippedArticles := 0
	for _, a := range articles {
		if a.ID != 0 {
			if _, seen := prior.ArticleIDs[a.ID]; seen {
				skippedArticles++
				continue
			}
		}
		if a.ContentHash != "" {
			if _, seen := prior.ContentHashes[a.ContentHash]; seen {
				skippedArticles++
				continue
			}
		}
		fresh = append(fresh, a)
	}

	if len(fresh) == 0 {
		return CrossDayResult{SkippedPriorArticles: skippedArticles}
	}

	// Step 2: deduplicate & cluster the fresh articles once, keeping precomputed tokens.
	freshGroups := clusterTokenized(fresh, threshold, semanticThreshold)

	priors := parsePriorStories(prior.Stories)
	if len(priors) == 0 {
		out := make([]Cluster, 0, len(freshGroups))
		for _, g := range freshGroups {
			out = append(out, buildClusterFromTokenized(g.items, false, ""))
		}
		sortClusters(out)
		return CrossDayResult{
			Clusters:             out,
			SkippedPriorArticles: skippedArticles,
		}
	}

	// Step 3: collapse multi-day story chains (e.g. Day 1 original + Day 2 update) into one thread.
	threadRoots := collapsePriorThreads(priors, threshold, semanticThreshold)

	// Step 4: match fresh groups against prior story signatures using precomputed tokens + embeddings.
	var out []Cluster
	matchedByThread := make(map[int][]tokenizedArticle)

	for _, g := range freshGroups {
		bestPriorIdx := -1
		bestStrength := -1.0
		for _, item := range g.items {
			for pIdx, p := range priors {
				cosSim, hasCos := precomputedCosine(item.article.Embedding, p.embedding, semanticThreshold)
				if len(p.pairs) == 0 {
					if strength, ok := combinedMatchStrengthWithCosine(nil, nil, nil, nil, cosSim, hasCos, threshold, semanticThreshold); ok && strength > bestStrength {
						bestStrength = strength
						bestPriorIdx = pIdx
					}
					continue
				}
				for _, refPair := range p.pairs {
					if strength, ok := combinedMatchStrengthWithCosine(item.tokens.title, item.tokens.body, refPair.title, refPair.body, cosSim, hasCos, threshold, semanticThreshold); ok && strength > bestStrength {
						bestStrength = strength
						bestPriorIdx = pIdx
					}
				}
			}
		}

		if bestPriorIdx < 0 {
			out = append(out, buildClusterFromTokenized(g.items, false, ""))
			continue
		}
		rootIdx := threadRoots[bestPriorIdx]
		matchedByThread[rootIdx] = append(matchedByThread[rootIdx], g.items...)
	}

	// Step 5: keep matched prior threads only when substantial new follow-up coverage arrives.
	skippedStories := 0
	updateStories := 0
	for pIdx, p := range priors {
		items := matchedByThread[pIdx]
		if len(items) == 0 {
			continue
		}
		if len(items) < minUpdate {
			skippedStories++
			continue
		}
		sortTokenizedByProminence(items)
		out = append(out, buildClusterFromTokenized(items, true, p.ref.EditionDate))
		updateStories++
	}

	sortClusters(out)
	return CrossDayResult{
		Clusters:             out,
		SkippedPriorArticles: skippedArticles,
		SkippedPriorStories:  skippedStories,
		UpdateStories:        updateStories,
	}
}

func clusterTokenized(articles []store.Article, similarityThreshold, semanticThreshold float64) []tokenizedGroup {
	// Step 1: exact content-hash & canonical-URL dedup (prefer open-copy or richer full text/excerpt).
	byHash := make(map[string]store.Article, len(articles))
	unique := make([]store.Article, 0, len(articles))
	order := make([]string, 0, len(articles))
	for _, a := range articles {
		key := a.ContentHash
		if key == "" {
			key = a.CanonicalURL
		}
		if existing, ok := byHash[key]; ok {
			if shouldPrefer(a, existing) {
				if len(a.Embedding) == 0 && len(existing.Embedding) > 0 {
					a.Embedding = existing.Embedding
				}
				byHash[key] = a
			} else if len(existing.Embedding) == 0 && len(a.Embedding) > 0 {
				existing.Embedding = a.Embedding
				byHash[key] = existing
			}
			continue
		}
		byHash[key] = a
		order = append(order, key)
	}
	for _, key := range order {
		unique = append(unique, byHash[key])
	}

	sortArticlesByProminence(unique)

	// Step 2: similarity clustering against each cluster's leader tokens & embedding (avoids union drift).
	var groups []tokenizedGroup
	for _, art := range unique {
		item := tokenizedArticle{
			article: art,
			tokens:  articleTokens(art),
		}

		bestIdx := -1
		bestStrength := -1.0
		for i := range groups {
			if strength, ok := combinedMatchStrength(
				item.tokens.title, item.tokens.body,
				groups[i].leader.title, groups[i].leader.body,
				item.article.Embedding, groups[i].leaderEmbedding,
				similarityThreshold, semanticThreshold,
			); ok && strength > bestStrength {
				bestStrength = strength
				bestIdx = i
			}
		}

		if bestIdx >= 0 {
			groups[bestIdx].items = append(groups[bestIdx].items, item)
		} else {
			groups = append(groups, tokenizedGroup{
				leader:          item.tokens,
				leaderEmbedding: item.article.Embedding,
				items:           []tokenizedArticle{item},
			})
		}
	}
	return groups
}

// BuildClusterSignature creates a compact, deterministic JSON signature for a cluster's
// representative articles so subsequent daily editions can detect recurring or developing stories.
func BuildClusterSignature(articles []store.Article) string {
	if len(articles) == 0 {
		return ""
	}
	limit := len(articles)
	if limit > maxSignatureArticles {
		limit = maxSignatureArticles
	}
	items := make([]tokenizedArticle, 0, limit)
	for _, a := range articles[:limit] {
		items = append(items, tokenizedArticle{
			article: a,
			tokens:  articleTokens(a),
		})
	}
	return buildClusterSignatureFromTokenized(items)
}

func buildClusterSignatureFromTokenized(items []tokenizedArticle) string {
	if len(items) == 0 {
		return ""
	}
	limit := len(items)
	if limit > maxSignatureArticles {
		limit = maxSignatureArticles
	}
	doc := clusterSignatureDoc{
		Articles: make([]articleSignature, 0, limit),
	}
	for _, item := range items[:limit] {
		doc.Articles = append(doc.Articles, articleSignature{
			TitleTokens: sortedKeys(item.tokens.title),
			BodyTokens:  sortedKeys(item.tokens.body),
		})
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return ""
	}
	return string(b)
}

func parsePriorStories(refs []store.PriorStoryRef) []parsedPrior {
	if len(refs) == 0 {
		return nil
	}
	priors := make([]parsedPrior, 0, len(refs))
	for _, ref := range refs {
		pairs := parsePriorSignature(ref)
		if len(pairs) == 0 && len(ref.Embedding) == 0 {
			continue
		}
		priors = append(priors, parsedPrior{ref: ref, pairs: pairs, embedding: ref.Embedding})
	}
	return priors
}

func collapsePriorThreads(priors []parsedPrior, threshold, semanticThreshold float64) []int {
	parent := make([]int, len(priors))
	for i := range parent {
		parent[i] = i
	}
	find := func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra == rb {
			return
		}
		// Keep the smaller index (newest edition first) as the canonical thread root.
		if ra < rb {
			parent[rb] = ra
		} else {
			parent[ra] = rb
		}
	}

	for i := 0; i < len(priors); i++ {
		for j := i + 1; j < len(priors); j++ {
			if priors[i].ref.EditionDate == priors[j].ref.EditionDate {
				continue
			}
			if find(i) == find(j) {
				continue
			}
			if priorStoriesMatch(priors[i], priors[j], threshold, semanticThreshold) {
				union(i, j)
			}
		}
	}

	roots := make([]int, len(priors))
	for i := range priors {
		roots[i] = find(i)
	}
	return roots
}

func priorStoriesMatch(a, b parsedPrior, threshold, semanticThreshold float64) bool {
	if semanticThreshold > 0 && semanticThreshold <= 1 && len(a.embedding) > 0 && len(a.embedding) == len(b.embedding) {
		if embed.CosineSimilarity(a.embedding, b.embedding) >= semanticThreshold {
			return true
		}
	}
	for _, pa := range a.pairs {
		for _, pb := range b.pairs {
			if similarityScore(pa.title, pa.body, pb.title, pb.body, threshold) >= threshold {
				return true
			}
		}
	}
	return false
}

func parsePriorSignature(ref store.PriorStoryRef) []tokenPair {
	if strings.TrimSpace(ref.ClusterSignature) != "" {
		var doc clusterSignatureDoc
		if err := json.Unmarshal([]byte(ref.ClusterSignature), &doc); err == nil && len(doc.Articles) > 0 {
			pairs := make([]tokenPair, 0, len(doc.Articles))
			for _, s := range doc.Articles {
				tSet := sliceToSet(s.TitleTokens)
				bSet := sliceToSet(s.BodyTokens)
				if len(tSet) == 0 && len(bSet) == 0 {
					continue
				}
				pairs = append(pairs, tokenPair{title: tSet, body: bSet})
			}
			if len(pairs) > 0 {
				return pairs
			}
		}
	}

	// Backward-compatible fallback for legacy stories saved before cluster_signature existed.
	tSet := tokenize(ref.Title)
	bSet := tokenize(ref.Title + " " + ref.BriefSummary)
	if len(tSet) == 0 && len(bSet) == 0 {
		return nil
	}
	return []tokenPair{{title: tSet, body: bSet}}
}

func buildClusterFromTokenized(items []tokenizedArticle, isUpdate bool, prevEditionDate string) Cluster {
	primaryTopic := "General"
	maxScore := -1.0
	articles := make([]store.Article, len(items))
	var vecs [][]float32
	for i, item := range items {
		a := item.article
		articles[i] = a
		if len(a.Embedding) > 0 {
			vecs = append(vecs, a.Embedding)
		}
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
	corroborationBonus := 0.25 * float64(len(articles)-1)
	if corroborationBonus > 1.0 {
		corroborationBonus = 1.0
	}
	return Cluster{
		Key:                 store.ClusterKeyFromArticles(articles),
		PrimaryTopic:        primaryTopic,
		Score:               maxScore + corroborationBonus,
		Articles:            articles,
		IsUpdate:            isUpdate,
		PreviousEditionDate: prevEditionDate,
		Signature:           buildClusterSignatureFromTokenized(items),
		Embedding:           embed.AverageVectors(vecs),
	}
}

func sortArticlesByProminence(articles []store.Article) {
	sort.Slice(articles, func(i, j int) bool {
		if articles[i].RelevanceScore != articles[j].RelevanceScore {
			return articles[i].RelevanceScore > articles[j].RelevanceScore
		}
		if !articles[i].PublishedAt.Equal(articles[j].PublishedAt) {
			return articles[i].PublishedAt.After(articles[j].PublishedAt)
		}
		return articles[i].ID < articles[j].ID
	})
}

func sortTokenizedByProminence(items []tokenizedArticle) {
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i].article, items[j].article
		if a.RelevanceScore != b.RelevanceScore {
			return a.RelevanceScore > b.RelevanceScore
		}
		if !a.PublishedAt.Equal(b.PublishedAt) {
			return a.PublishedAt.After(b.PublishedAt)
		}
		return a.ID < b.ID
	})
}

func sortClusters(clusters []Cluster) {
	sort.Slice(clusters, func(i, j int) bool {
		if clusters[i].Score != clusters[j].Score {
			return clusters[i].Score > clusters[j].Score
		}
		return clusters[i].Articles[0].PublishedAt.After(clusters[j].Articles[0].PublishedAt)
	})
}

func articleTokens(art store.Article) tokenPair {
	return tokenPair{
		title: tokenize(art.Title),
		body:  tokenize(art.Title + " " + art.Excerpt),
	}
}

func similarityScore(tA, bA, tB, bB map[string]struct{}, threshold float64) float64 {
	titleSim := jaccard(tA, tB)
	bodySim := jaccard(bA, bB)
	sim := 0.65*titleSim + 0.35*bodySim
	if titleSim >= 0.55 && sim < threshold {
		sim = threshold
	}
	return sim
}

func precomputedCosine(vecA, vecB []float32, semanticThreshold float64) (float64, bool) {
	if semanticThreshold > 0 && semanticThreshold <= 1 && len(vecA) > 0 && len(vecA) == len(vecB) {
		return embed.CosineSimilarity(vecA, vecB), true
	}
	return 0, false
}

func combinedMatchStrength(tA, bA, tB, bB map[string]struct{}, vecA, vecB []float32, jaccardThreshold, semanticThreshold float64) (float64, bool) {
	cosSim, hasCos := precomputedCosine(vecA, vecB, semanticThreshold)
	return combinedMatchStrengthWithCosine(tA, bA, tB, bB, cosSim, hasCos, jaccardThreshold, semanticThreshold)
}

func combinedMatchStrengthWithCosine(tA, bA, tB, bB map[string]struct{}, cosSim float64, hasCos bool, jaccardThreshold, semanticThreshold float64) (float64, bool) {
	jSim := similarityScore(tA, bA, tB, bB, jaccardThreshold)
	jMatched := jSim >= jaccardThreshold
	cMatched := hasCos && cosSim >= semanticThreshold

	if !jMatched && !cMatched {
		return 0, false
	}

	normAbove := func(val, thresh float64) float64 {
		if thresh >= 1 {
			return 1
		}
		return (val - thresh) / (1 - thresh)
	}

	strength := 0.0
	if jMatched {
		strength = normAbove(jSim, jaccardThreshold)
	}
	if cMatched {
		cs := normAbove(cosSim, semanticThreshold)
		if jMatched {
			if cs > strength {
				strength = cs
			}
			strength += 0.1
		} else {
			strength = cs
		}
	}
	return strength, true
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

func sortedKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sliceToSet(in []string) map[string]struct{} {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(in))
	for _, s := range in {
		out[s] = struct{}{}
	}
	return out
}
