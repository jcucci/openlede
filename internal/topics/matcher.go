package topics

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jcucci/openlede/internal/store"
)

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
		evalNode(root, 1, rawTitle, rawBody, normTitle, normBody, &matches)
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

func evalNode(node store.Interest, depth int, rawTitle, rawBody, normTitle, normBody string, out *[]nodeMatch) {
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

	for _, child := range node.Children {
		evalNode(child, depth+1, rawTitle, rawBody, normTitle, normBody, out)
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
