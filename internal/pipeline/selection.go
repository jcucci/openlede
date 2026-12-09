package pipeline

import (
	"context"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jcucci/openlede/internal/dedup"
	"github.com/jcucci/openlede/internal/rank"
	"github.com/jcucci/openlede/internal/store"
)

// RankSelectionOptions configures optional AI editorial grading during balanced cluster selection.
type RankSelectionOptions struct {
	Ranker                   rank.Ranker
	MaxCandidatesPerInterest int
	Concurrency              int
	OnUsage                  func(res rank.Result)
	OnFallback               func(provider, topic string, err error)
}

type topicBucket struct {
	topic    string
	clusters []dedup.Cluster
}

type topicDraft struct {
	topic    string
	clusters []dedup.Cluster
	limit    int
	effLen   int
}

// SelectBalancedClusters groups candidate clusters by PrimaryTopic, ranks each topic's
// clusters deterministically by prominence, trims each topic to its effective limit
// (per-interest override -> nearest ancestor override -> globalMaxPerInterest; 0 = unlimited),
// and selects up to maxStoriesPerDay across topics in prominence-ordered round-robin layers
// so no single high-volume topic can monopolize the daily briefing.
//
// The returned slice is sorted deterministically by prominence (score DESC, recency DESC,
// then stable tie-breakers). If maxStoriesPerDay <= 0, no daily total cap is applied.
func SelectBalancedClusters(clusters []dedup.Cluster, interestTree []store.Interest, globalMaxPerInterest, maxStoriesPerDay int) []dedup.Cluster {
	if len(clusters) == 0 {
		return nil
	}

	drafts := buildTopicDrafts(clusters, interestTree, globalMaxPerInterest)
	buckets := make([]topicBucket, 0, len(drafts))
	for _, d := range drafts {
		list := d.clusters
		if d.limit > 0 && len(list) > d.limit {
			list = list[:d.limit]
		}
		if len(list) == 0 {
			continue
		}
		buckets = append(buckets, topicBucket{
			topic:    d.topic,
			clusters: list,
		})
	}
	return selectFromBuckets(buckets, maxStoriesPerDay)
}

// SelectBalancedClustersWithRanker performs balanced topic selection with optional AI
// editorial grading per competing interest BEFORE trimming to per-interest caps and daily limits.
//
// AI grading is only triggered for an interest when it has multiple candidates (> 1) AND either:
//   - its candidate count exceeds its effective per-interest cap, OR
//   - its candidates are competing for limited daily slots under maxStoriesPerDay.
//
// When opts.Ranker is nil, behavior is identical to SelectBalancedClusters.
// Non-cancellation ranker errors, timeouts, or partial responses log a warning and fall back
// cleanly to deterministic score/recency ranking for that interest without failing the run.
func SelectBalancedClustersWithRanker(
	ctx context.Context,
	clusters []dedup.Cluster,
	interestTree []store.Interest,
	globalMaxPerInterest, maxStoriesPerDay int,
	opts RankSelectionOptions,
) ([]dedup.Cluster, int, error) {
	if len(clusters) == 0 {
		return nil, 0, nil
	}
	if opts.Ranker == nil {
		return SelectBalancedClusters(clusters, interestTree, globalMaxPerInterest, maxStoriesPerDay), 0, nil
	}

	drafts := buildTopicDrafts(clusters, interestTree, globalMaxPerInterest)
	maxCandidates := opts.MaxCandidatesPerInterest
	if maxCandidates <= 0 {
		maxCandidates = 20
	}
	concurrency := opts.Concurrency
	if concurrency <= 0 {
		concurrency = 3
	}

	type rankJob struct {
		draftIdx   int
		batchLen   int
		topic      string
		candidates []rank.Candidate
	}
	type rankOutcome struct {
		called bool
		res    rank.Result
		err    error
	}

	var jobs []rankJob
	for i := range drafts {
		if shouldGradeTopic(drafts, i, maxStoriesPerDay) {
			batchLen := len(drafts[i].clusters)
			if batchLen > maxCandidates {
				batchLen = maxCandidates
			}
			jobs = append(jobs, rankJob{
				draftIdx:   i,
				batchLen:   batchLen,
				topic:      drafts[i].topic,
				candidates: buildRankCandidates(drafts[i].clusters[:batchLen]),
			})
		}
	}

	outcomes := make([]rankOutcome, len(jobs))
	if len(jobs) == 1 || concurrency == 1 {
		for j, job := range jobs {
			if ctx.Err() != nil {
				break
			}
			res, err := opts.Ranker.Rank(ctx, job.topic, job.candidates)
			outcomes[j] = rankOutcome{called: true, res: res, err: err}
		}
	} else if len(jobs) > 1 {
		sem := make(chan struct{}, concurrency)
		var wg sync.WaitGroup
		for j, job := range jobs {
			if ctx.Err() != nil {
				break
			}
			wg.Add(1)
			go func(slot int, jb rankJob) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					return
				}
				res, err := opts.Ranker.Rank(ctx, jb.topic, jb.candidates)
				outcomes[slot] = rankOutcome{called: true, res: res, err: err}
			}(j, job)
		}
		wg.Wait()
	}

	// Process outcomes in deterministic topic order so usage recording, logs, and ranking
	// are completely deterministic regardless of goroutine completion order.
	topicsRanked := 0
	for j, job := range jobs {
		out := outcomes[j]
		if !out.called {
			continue
		}
		res := out.res
		if res.Provider == "" {
			res.Provider = opts.Ranker.Name()
		}
		if opts.OnUsage != nil && (res.PromptTokens > 0 || res.CompletionTokens > 0 || (out.err == nil && res.Provider != "")) {
			opts.OnUsage(res)
		}
		if ctx.Err() != nil {
			continue
		}
		d := &drafts[job.draftIdx]
		if out.err != nil {
			log.Printf("warning: ai ranker %s failed for topic %q (%v); falling back to deterministic ranking", opts.Ranker.Name(), d.topic, out.err)
			if opts.OnFallback != nil {
				opts.OnFallback(opts.Ranker.Name(), d.topic, out.err)
			}
		} else if matched := countMatchedGrades(res.Grades, job.candidates); matched < len(job.candidates) {
			log.Printf("warning: ai ranker %s returned partial grades (%d/%d) for topic %q; falling back to deterministic ranking", opts.Ranker.Name(), matched, len(job.candidates), d.topic)
			if opts.OnFallback != nil {
				opts.OnFallback(opts.Ranker.Name(), d.topic, fmt.Errorf("returned partial grades (%d/%d) for %s", matched, len(job.candidates), d.topic))
			}
		} else {
			minGraded := applyGradesToBatch(d.clusters[:job.batchLen], job.candidates, res.Grades)
			if job.batchLen < len(d.clusters) {
				clampUngradedTailScores(d.clusters[job.batchLen:], minGraded)
			}
			topicsRanked++
		}
	}
	if ctx.Err() != nil {
		return nil, topicsRanked, ctx.Err()
	}

	buckets := make([]topicBucket, 0, len(drafts))
	for i := range drafts {
		d := &drafts[i]
		list := d.clusters
		if d.limit > 0 && len(list) > d.limit {
			list = list[:d.limit]
		}
		if len(list) == 0 {
			continue
		}
		buckets = append(buckets, topicBucket{
			topic:    d.topic,
			clusters: list,
		})
	}

	return selectFromBuckets(buckets, maxStoriesPerDay), topicsRanked, nil
}

func buildTopicDrafts(clusters []dedup.Cluster, interestTree []store.Interest, globalMaxPerInterest int) []topicDraft {
	limitsByPath := buildTopicLimitsMap(interestTree)

	grouped := make(map[string][]dedup.Cluster)
	for _, cl := range clusters {
		topic := normalizeClusterTopic(cl.PrimaryTopic)
		grouped[topic] = append(grouped[topic], cl)
	}

	topicNames := make([]string, 0, len(grouped))
	for topic := range grouped {
		topicNames = append(topicNames, topic)
	}
	sort.Strings(topicNames)

	drafts := make([]topicDraft, 0, len(topicNames))
	for _, topic := range topicNames {
		list := append([]dedup.Cluster(nil), grouped[topic]...)
		sortClustersDeterministic(list)
		limit := resolveEffectiveTopicLimit(topic, limitsByPath, globalMaxPerInterest)
		effLen := len(list)
		if limit > 0 && effLen > limit {
			effLen = limit
		}
		drafts = append(drafts, topicDraft{
			topic:    topic,
			clusters: list,
			limit:    limit,
			effLen:   effLen,
		})
	}
	return drafts
}

// shouldGradeTopic reports whether drafts[idx] has multiple candidates competing for limited slots,
// either because it exceeds its effective per-interest cap or because daily round-robin demand
// through its last slot exceeds maxStoriesPerDay.
func shouldGradeTopic(drafts []topicDraft, idx int, maxStoriesPerDay int) bool {
	d := drafts[idx]
	n := len(d.clusters)
	if n <= 1 {
		return false
	}
	if d.limit > 0 && n > d.limit {
		return true
	}
	if maxStoriesPerDay > 0 {
		demand := 0
		for _, other := range drafts {
			if other.effLen < n {
				demand += other.effLen
			} else {
				demand += n
			}
		}
		if demand > maxStoriesPerDay {
			return true
		}
	}
	return false
}

func buildRankCandidates(batch []dedup.Cluster) []rank.Candidate {
	candidates := make([]rank.Candidate, len(batch))
	for i, cl := range batch {
		title := ""
		if len(cl.Articles) > 0 {
			title = cl.Articles[0].Title
		}
		sourceCount := len(cl.Articles)
		if sourceCount < 1 {
			sourceCount = 1
		}
		candidates[i] = rank.Candidate{
			ClusterID:   fmt.Sprintf("c%d", i+1),
			Title:       title,
			Excerpt:     clusterRankExcerpt(cl),
			SourceCount: sourceCount,
			IsUpdate:    cl.IsUpdate,
		}
	}
	return candidates
}

func clusterRankExcerpt(cl dedup.Cluster) string {
	if len(cl.Articles) == 0 {
		return ""
	}
	a := cl.Articles[0]
	if s := strings.TrimSpace(a.Excerpt); s != "" {
		return s
	}
	if s := strings.TrimSpace(a.FullText); s != "" {
		return s
	}
	return strings.TrimSpace(a.TransientText)
}

func countMatchedGrades(grades map[string]rank.Grade, candidates []rank.Candidate) int {
	if len(grades) == 0 {
		return 0
	}
	matched := 0
	for _, c := range candidates {
		g, ok := grades[c.ClusterID]
		if !ok || math.IsNaN(g.Score) || math.IsInf(g.Score, 0) || g.Score <= 0 {
			continue
		}
		matched++
	}
	return matched
}

func applyGradesToBatch(batch []dedup.Cluster, candidates []rank.Candidate, grades map[string]rank.Grade) float64 {
	if len(batch) == 0 {
		return 0
	}
	minBase, maxBase := batch[0].Score, batch[0].Score
	for _, cl := range batch[1:] {
		if cl.Score < minBase {
			minBase = cl.Score
		}
		if cl.Score > maxBase {
			maxBase = cl.Score
		}
	}
	// Preserve high-weight topic score envelopes (> 10) so AI-graded stories are not
	// artificially penalized below ungraded high-weight topics during final ordering.
	scale := 1.0
	if maxBase > 10.0 {
		scale = maxBase / 10.0
	}

	type gradedCluster struct {
		cluster   dedup.Cluster
		blended   float64
		aiScore   float64
		baseScore float64
	}

	items := make([]gradedCluster, len(batch))
	for i, cl := range batch {
		g := grades[candidates[i].ClusterID]
		blended := rank.BlendScore(g.Score, cl.Score, minBase, maxBase)
		scaled := blended
		if scale != 1.0 {
			scaled = math.Round(blended*scale*10000) / 10000
		}
		base := cl.Score
		cl.Score = scaled
		items[i] = gradedCluster{
			cluster:   cl,
			blended:   blended,
			aiScore:   g.Score,
			baseScore: base,
		}
	}

	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.blended != b.blended {
			return a.blended > b.blended
		}
		if a.aiScore != b.aiScore {
			return a.aiScore > b.aiScore
		}
		if a.baseScore != b.baseScore {
			return a.baseScore > b.baseScore
		}
		return compareClustersDeterministicTieBreak(a.cluster, b.cluster)
	})

	for i, item := range items {
		batch[i] = item.cluster
	}
	return items[len(items)-1].cluster.Score
}

// clampUngradedTailScores rescales ungraded tail clusters (beyond max_candidates_per_interest)
// strictly below minGraded while preserving their relative deterministic order, so ungraded
// tail items cannot jump above AI-graded clusters during final score sorting.
func clampUngradedTailScores(tail []dedup.Cluster, minGraded float64) {
	if len(tail) == 0 || minGraded <= 0 {
		return
	}
	top := tail[0].Score
	if top < minGraded {
		return
	}
	targetTop := minGraded * 0.99
	ratio := targetTop / top
	for i := range tail {
		if tail[i].Score <= 0 {
			continue
		}
		scaled := math.Round(tail[i].Score*ratio*10000) / 10000
		if scaled >= minGraded {
			scaled = math.Round((minGraded-0.0001)*10000) / 10000
		}
		tail[i].Score = scaled
	}
}

func selectFromBuckets(buckets []topicBucket, maxStoriesPerDay int) []dedup.Cluster {
	totalSurviving := 0
	for _, b := range buckets {
		totalSurviving += len(b.clusters)
	}
	if totalSurviving == 0 {
		return nil
	}

	if maxStoriesPerDay <= 0 || totalSurviving <= maxStoriesPerDay {
		selected := make([]dedup.Cluster, 0, totalSurviving)
		for _, b := range buckets {
			selected = append(selected, b.clusters...)
		}
		sortClustersDeterministic(selected)
		return selected
	}

	// Select up to maxStoriesPerDay across topics in prominence-ordered round-robin layers:
	// round 0 considers every topic's #1 story, round 1 considers every topic's #2 story, etc.
	// Within each round, candidates are ordered deterministically by prominence so higher-scoring
	// topics win when the remaining budget is smaller than the number of active topics.
	selected := make([]dedup.Cluster, 0, maxStoriesPerDay)
	active := buckets
	layer := make([]dedup.Cluster, 0, len(active))
	for round := 0; len(selected) < maxStoriesPerDay && len(active) > 0; round++ {
		layer = layer[:0]
		remaining := active[:0]
		for _, b := range active {
			layer = append(layer, b.clusters[round])
			if round+1 < len(b.clusters) {
				remaining = append(remaining, b)
			}
		}
		active = remaining
		sortClustersDeterministic(layer)
		need := maxStoriesPerDay - len(selected)
		if len(layer) > need {
			layer = layer[:need]
		}
		selected = append(selected, layer...)
	}

	sortClustersDeterministic(selected)
	return selected
}

func buildTopicLimitsMap(tree []store.Interest) map[string]int {
	if len(tree) == 0 {
		return nil
	}
	limits := make(map[string]int)
	var walk func(nodes []store.Interest, parentPath string)
	walk = func(nodes []store.Interest, parentPath string) {
		for _, node := range nodes {
			path := strings.TrimSpace(node.Path)
			if path == "" {
				name := strings.TrimSpace(node.Name)
				if parentPath != "" && name != "" {
					path = parentPath + " > " + name
				} else {
					path = name
				}
			}
			if path != "" && node.MaxStories > 0 {
				limits[path] = node.MaxStories
			}
			if len(node.Children) > 0 {
				walk(node.Children, path)
			}
		}
	}
	walk(tree, "")
	return limits
}

// resolveEffectiveTopicLimit resolves the story cap for a PrimaryTopic path using:
// exact interest override -> nearest ancestor override -> globalMaxPerInterest (0 = unlimited).
func resolveEffectiveTopicLimit(topic string, limitsByPath map[string]int, globalMaxPerInterest int) int {
	cur := normalizeClusterTopic(topic)
	for cur != "" {
		if lim := limitsByPath[cur]; lim > 0 {
			return lim
		}
		idx := strings.LastIndex(cur, " > ")
		if idx < 0 {
			break
		}
		cur = strings.TrimSpace(cur[:idx])
	}
	if globalMaxPerInterest > 0 {
		return globalMaxPerInterest
	}
	return 0
}

func normalizeClusterTopic(topic string) string {
	topic = strings.TrimSpace(topic)
	if topic == "" {
		return "General"
	}
	return topic
}

func clusterPublishedAt(cl dedup.Cluster) time.Time {
	if len(cl.Articles) == 0 {
		return time.Time{}
	}
	return cl.Articles[0].PublishedAt
}

func clusterLeadMeta(cl dedup.Cluster) (title, url string, id int64) {
	if len(cl.Articles) == 0 {
		return "", "", 0
	}
	a := cl.Articles[0]
	return a.Title, a.CanonicalURL, a.ID
}

func sortClustersDeterministic(clusters []dedup.Cluster) {
	sort.Slice(clusters, func(i, j int) bool {
		a, b := clusters[i], clusters[j]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		return compareClustersDeterministicTieBreak(a, b)
	})
}

func compareClustersDeterministicTieBreak(a, b dedup.Cluster) bool {
	aPub, bPub := clusterPublishedAt(a), clusterPublishedAt(b)
	if !aPub.Equal(bPub) {
		return aPub.After(bPub)
	}
	aTopic, bTopic := normalizeClusterTopic(a.PrimaryTopic), normalizeClusterTopic(b.PrimaryTopic)
	if aTopic != bTopic {
		return aTopic < bTopic
	}
	if a.Key != b.Key {
		return a.Key < b.Key
	}
	aTitle, aURL, aID := clusterLeadMeta(a)
	bTitle, bURL, bID := clusterLeadMeta(b)
	if aTitle != bTitle {
		return aTitle < bTitle
	}
	if aURL != bURL {
		return aURL < bURL
	}
	return aID < bID
}
