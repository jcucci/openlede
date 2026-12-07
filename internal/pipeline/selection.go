package pipeline

import (
	"sort"
	"strings"
	"time"

	"github.com/jcucci/openlede/internal/dedup"
	"github.com/jcucci/openlede/internal/store"
)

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

	type topicBucket struct {
		topic    string
		clusters []dedup.Cluster
	}

	buckets := make([]topicBucket, 0, len(topicNames))
	totalSurviving := 0
	for _, topic := range topicNames {
		list := grouped[topic]
		sortClustersDeterministic(list)
		limit := resolveEffectiveTopicLimit(topic, limitsByPath, globalMaxPerInterest)
		if limit > 0 && len(list) > limit {
			list = list[:limit]
		}
		if len(list) == 0 {
			continue
		}
		buckets = append(buckets, topicBucket{
			topic:    topic,
			clusters: list,
		})
		totalSurviving += len(list)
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
	})
}
