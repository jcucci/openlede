package topics

import (
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jcucci/openlede/internal/embed"
	"github.com/jcucci/openlede/internal/store"
)

const defaultSemanticThreshold = 0.62

// SemanticOptions configures optional embedding-based cosine similarity scoring
// that supplements keyword matching in MatchWithEmbeddings.
type SemanticOptions struct {
	ArticleEmbedding   []float32
	InterestEmbeddings map[string][]float32 // keyed by Interest.Path
	Threshold          float64              // minimum cosine similarity in (0, 1]; defaults to 0.62
}

// MatchResult summarizes how an article matches the user's interest hierarchy.
type MatchResult struct {
	MatchedPaths []string
	PrimaryTopic string
	Score        float64
}

type nodeMatch struct {
	path  string
	depth int
	score float64
}

// Match evaluates an article's title and text against the hierarchical interest tree.
// Deeper (more specific) nodes receive a specificity boost so e.g.
// "Sports > Rugby > NZ All Blacks" outranks general "Sports".
func Match(title, body string, tree []store.Interest) MatchResult {
	return MatchWithEmbeddings(title, body, tree, nil)
}

// MatchWithEmbeddings evaluates an article against the hierarchical interest tree using keyword
// hits supplemented by optional cosine similarity when sem is non-nil.
func MatchWithEmbeddings(title, body string, tree []store.Interest, sem *SemanticOptions) MatchResult {
	if len(tree) == 0 {
		return MatchResult{
			MatchedPaths: []string{"General"},
			PrimaryTopic: "General",
			Score:        1.0,
		}
	}

	rawTitle := strings.ToLower(title)
	rawBody := strings.ToLower(body)
	normTitle := normalizeText(rawTitle)
	normBody := normalizeText(rawBody)

	var matches []nodeMatch
	for _, root := range tree {
		evalNode(root, 1, rawTitle, rawBody, normTitle, normBody, sem, &matches)
	}

	if len(matches) == 0 {
		return MatchResult{}
	}

	// Sort by score DESC (which already includes the depth specificity multiplier),
	// with deeper nodes breaking ties so PrimaryTopic and Score stay aligned.
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		if matches[i].depth != matches[j].depth {
			return matches[i].depth > matches[j].depth
		}
		return matches[i].path < matches[j].path
	})

	seen := make(map[string]struct{}, len(matches))
	paths := make([]string, 0, len(matches))
	for _, m := range matches {
		if _, ok := seen[m.path]; ok {
			continue
		}
		seen[m.path] = struct{}{}
		paths = append(paths, m.path)
	}

	totalScore := matches[0].score
	// Bonus when multiple related nodes match (e.g. parent + specific child).
	if len(paths) > 1 {
		totalScore += 0.35 * float64(len(paths)-1)
	}

	return MatchResult{
		MatchedPaths: paths,
		PrimaryTopic: matches[0].path,
		Score:        totalScore,
	}
}

// FilterActiveMatchedPaths returns the subset of matchedPaths (preserving order, deduplicated)
// that correspond to enabled interest nodes in tree whose ancestors are also enabled and whose
// branch is not vetoed by title or body/excerpt exclusion terms (mirroring evalNode).
func FilterActiveMatchedPaths(title, body string, matchedPaths []string, tree []store.Interest) []string {
	if len(matchedPaths) == 0 || len(tree) == 0 {
		return nil
	}
	rawTitle := strings.ToLower(title)
	rawBody := strings.ToLower(body)
	normTitle := normalizeText(rawTitle)
	normBody := normalizeText(rawBody)

	active := make(map[string]struct{})
	var walk func(nodes []store.Interest)
	walk = func(nodes []store.Interest) {
		for _, node := range nodes {
			if !node.Enabled {
				continue
			}
			titleExcluded := false
			for _, ex := range node.Exclude {
				if containsTerm(rawTitle, normTitle, ex) {
					titleExcluded = true
					break
				}
			}
			if titleExcluded {
				continue
			}
			if rawBody != "" && len(node.Exclude) > 0 {
				bodyExcluded := false
				for _, ex := range node.Exclude {
					if containsTerm(rawBody, normBody, ex) {
						bodyExcluded = true
						break
					}
				}
				if bodyExcluded {
					titleHit := false
					for _, kw := range node.Keywords {
						if containsTerm(rawTitle, normTitle, kw) {
							titleHit = true
							break
						}
					}
					if !titleHit && !anyDescendantTitleHit(node.Children, rawTitle, normTitle) {
						continue
					}
				}
			}
			if p := strings.TrimSpace(node.Path); p != "" {
				active[p] = struct{}{}
			}
			if len(node.Children) > 0 {
				walk(node.Children)
			}
		}
	}
	walk(tree)

	seen := make(map[string]struct{}, len(matchedPaths))
	out := make([]string, 0, len(matchedPaths))
	for _, p := range matchedPaths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if _, ok := active[p]; !ok {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

func evalNode(node store.Interest, depth int, rawTitle, rawBody, normTitle, normBody string, sem *SemanticOptions, out *[]nodeMatch) {
	if !node.Enabled {
		return
	}

	// An exclusion term in the title always vetoes this branch.
	for _, ex := range node.Exclude {
		if containsTerm(rawTitle, normTitle, ex) {
			return
		}
	}

	weight := node.Weight
	if weight <= 0 {
		weight = 1.0
	}

	// Specificity multiplier rewards deeper child interests (general -> specific).
	specificity := 1.0 + 0.4*float64(depth-1)

	titleHit := false
	score := 0.0
	for _, kw := range node.Keywords {
		if containsTerm(rawTitle, normTitle, kw) {
			score += 2.5 * weight * specificity
			titleHit = true
		} else if containsTerm(rawBody, normBody, kw) {
			score += 1.0 * weight * specificity
		}
	}

	// Body exclusions veto the branch unless the node or a descendant explicitly matches the title.
	bodyExcluded := false
	for _, ex := range node.Exclude {
		if containsTerm(rawBody, normBody, ex) {
			bodyExcluded = true
			break
		}
	}
	if bodyExcluded && !titleHit && !anyDescendantTitleHit(node.Children, rawTitle, normTitle) {
		return
	}

	if sem != nil && len(sem.ArticleEmbedding) > 0 {
		if vec, ok := sem.InterestEmbeddings[node.Path]; ok && len(vec) > 0 {
			threshold := sem.Threshold
			if math.IsNaN(threshold) || threshold <= 0 || threshold > 1 {
				threshold = defaultSemanticThreshold
			}
			if sim := embed.CosineSimilarity(sem.ArticleEmbedding, vec); sim >= threshold {
				// Map [threshold, 1.0] -> [1.0, 2.0] so a threshold semantic match meets
				// MinRelevanceScore (1.0) while explicit title keywords (2.5) still outrank it.
				norm := 1.0
				if threshold < 1.0 {
					norm = 1.0 + (sim-threshold)/(1.0-threshold)
				}
				score += norm * weight * specificity
			}
		}
	}

	for _, child := range node.Children {
		evalNode(child, depth+1, rawTitle, rawBody, normTitle, normBody, sem, out)
	}

	if score > 0 {
		*out = append(*out, nodeMatch{
			path:  node.Path,
			depth: depth,
			score: score,
		})
	}
}

func anyDescendantTitleHit(children []store.Interest, rawTitle, normTitle string) bool {
	for _, ch := range children {
		if !ch.Enabled {
			continue
		}
		for _, kw := range ch.Keywords {
			if containsTerm(rawTitle, normTitle, kw) {
				return true
			}
		}
		if anyDescendantTitleHit(ch.Children, rawTitle, normTitle) {
			return true
		}
	}
	return false
}

var reNonWord = regexp.MustCompile(`[^\p{L}\p{N}]+`)

func normalizeText(s string) string {
	s = reNonWord.ReplaceAllString(strings.ToLower(s), " ")
	return " " + strings.TrimSpace(s) + " "
}

func hasSymbolChars(term string) bool {
	for _, r := range term {
		if r == '+' || r == '#' || r == '.' {
			return true
		}
	}
	return false
}

func containsTerm(rawLower, normalizedHaystack, term string) bool {
	term = strings.ToLower(strings.TrimSpace(term))
	if term == "" {
		return false
	}
	// Preserve technical symbol keywords like "C++", "C#", ".NET" using Unicode boundary checks.
	if hasSymbolChars(term) {
		return containsBoundedLiteral(rawLower, term)
	}
	needle := strings.TrimSpace(reNonWord.ReplaceAllString(term, " "))
	if needle == "" {
		return false
	}
	return strings.Contains(normalizedHaystack, " "+needle+" ")
}

func containsBoundedLiteral(haystack, needle string) bool {
	start := 0
	for {
		idx := strings.Index(haystack[start:], needle)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(needle)

		beforeOK := true
		if pos > 0 {
			r, _ := utf8.DecodeLastRuneInString(haystack[:pos])
			beforeOK = !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}
		afterOK := true
		if end < len(haystack) {
			r, _ := utf8.DecodeRuneInString(haystack[end:])
			afterOK = !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '+' && r != '#'
		}
		if beforeOK && afterOK {
			return true
		}
		start = pos + 1
	}
}
