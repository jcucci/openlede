package paywall

import (
	"encoding/json"
	"strings"
	"unicode"

	"golang.org/x/net/html"

	"github.com/jcucci/openlede/internal/ingest"
)

// BlockKind identifies a structural element in an extracted readable article.
type BlockKind string

const (
	BlockHeading    BlockKind = "heading"
	BlockParagraph  BlockKind = "paragraph"
	BlockBlockquote BlockKind = "blockquote"
	BlockList       BlockKind = "list"
)

// ContentBlock represents a single sanitized plain-text structural block extracted from HTML.
type ContentBlock struct {
	Kind    BlockKind
	Level   int      // heading level (2..4) when Kind == BlockHeading
	Ordered bool     // true for <ol>, false for <ul> when Kind == BlockList
	Text    string   // plain text for heading, paragraph, or blockquote
	Items   []string // plain text items for list blocks
}

// ExtractedArticle holds structured readable content and metadata parsed from an HTML document.
type ExtractedArticle struct {
	Title     string
	Byline    string
	Blocks    []ContentBlock
	WordCount int
}

// PlainText joins all extracted content blocks into normalized plain text.
func (e ExtractedArticle) PlainText() string {
	if len(e.Blocks) == 0 {
		return ""
	}
	parts := make([]string, 0, len(e.Blocks))
	for _, b := range e.Blocks {
		switch b.Kind {
		case BlockList:
			if len(b.Items) > 0 {
				parts = append(parts, strings.Join(b.Items, "\n"))
			}
		default:
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

// HasReadableContent reports whether the extraction yielded enough substantive non-heading
// article prose to display in Reader View.
func (e ExtractedArticle) HasReadableContent() bool {
	if len(e.Blocks) == 0 {
		return false
	}
	hasBody := false
	totalChars := 0
	for _, b := range e.Blocks {
		switch b.Kind {
		case BlockParagraph, BlockBlockquote:
			if b.Text != "" {
				hasBody = true
				totalChars += len(b.Text)
			}
		case BlockList:
			for _, item := range b.Items {
				if item != "" {
					hasBody = true
					totalChars += len(item)
				}
			}
		}
	}
	if !hasBody || totalChars < 40 {
		return false
	}
	lower := strings.ToLower(e.PlainText())
	if totalChars < 180 && isJSRequiredStub(lower) {
		return false
	}
	return true
}

// ExtractReadableArticle parses HTML and extracts structured headings, paragraphs,
// blockquotes, lists, title, and byline while stripping navigation, ads, related boxes, and scripts.
func ExtractReadableArticle(htmlBody string) ExtractedArticle {
	if strings.TrimSpace(htmlBody) == "" {
		return ExtractedArticle{}
	}
	doc, err := html.Parse(strings.NewReader(htmlBody))
	if err != nil {
		text := ingest.StripHTML(htmlBody)
		if text == "" {
			return ExtractedArticle{}
		}
		return ExtractedArticle{
			Blocks:    []ContentBlock{{Kind: BlockParagraph, Text: text}},
			WordCount: len(strings.Fields(text)),
		}
	}
	meta := inspectDocument(doc)
	return extractArticleFromDoc(doc, meta)
}

func extractArticleFromDoc(doc *html.Node, meta docMeta) ExtractedArticle {
	root := selectContentRoot(doc)
	if root == nil {
		return ExtractedArticle{}
	}

	title := extractTitle(doc, root, meta)
	byline := extractByline(doc, root, meta)
	blocks := extractBlocks(root, title)

	// Fallback for pages that put article prose directly inside <div>/<br> without <p> tags.
	if !hasBodyBlocks(blocks) {
		if fallbackBlocks := extractFallbackBlocks(root); len(fallbackBlocks) > 0 {
			blocks = fallbackBlocks
		}
	}

	blocks = cleanupBlocks(blocks)
	wordCount := countBlockWords(blocks)

	return ExtractedArticle{
		Title:     title,
		Byline:    byline,
		Blocks:    blocks,
		WordCount: wordCount,
	}
}

type subtreeStats struct {
	totalTextLen    int
	totalLinkLen    int
	paraTextLen     int
	paraCount       int
	listItemTextLen int
	blockquoteLen   int
	commas          int
}

func (s *subtreeStats) add(other subtreeStats) {
	s.totalTextLen += other.totalTextLen
	s.totalLinkLen += other.totalLinkLen
	s.paraTextLen += other.paraTextLen
	s.paraCount += other.paraCount
	s.listItemTextLen += other.listItemTextLen
	s.blockquoteLen += other.blockquoteLen
	s.commas += other.commas
}

// selectContentRoot finds the main article container in a single bottom-up O(N) DOM pass.
func selectContentRoot(doc *html.Node) *html.Node {
	var (
		bestNode         *html.Node
		bestScore        float64
		bestArticle      *html.Node
		bestArticleScore float64
		bestArticlePara  int
	)

	var walk func(*html.Node, bool) subtreeStats
	walk = func(n *html.Node, inLink bool) subtreeStats {
		if n.Type == html.TextNode {
			cleaned := ingest.CleanWhitespace(n.Data)
			if cleaned == "" {
				return subtreeStats{}
			}
			st := subtreeStats{totalTextLen: len(cleaned)}
			if inLink {
				st.totalLinkLen = len(cleaned)
			}
			return st
		}
		if n.Type != html.ElementNode {
			var acc subtreeStats
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				acc.add(walk(c, inLink))
			}
			return acc
		}

		tag := strings.ToLower(n.Data)
		if isHardSkipTag(tag) || isHiddenNode(n) || isBoilerplateRole(n) {
			return subtreeStats{}
		}
		if tag != "body" && tag != "html" && (tag == "nav" || tag == "footer" || tag == "aside" || tag == "header" || isNoiseContainer(n)) {
			return subtreeStats{}
		}
		if tag == "a" {
			inLink = true
		}

		// Measure leaf prose containers once without re-descending (prevents double-counting
		// <p> inside <blockquote> or <li> and keeps traversal strictly O(N)).
		switch tag {
		case "p":
			txt, linkChars := collectTextStats(n)
			if inLink {
				linkChars = len(txt)
			}
			st := subtreeStats{totalTextLen: len(txt), totalLinkLen: linkChars}
			if len(txt) >= 25 && !isBoilerplateText(txt) && linkDensity(len(txt), linkChars) < 0.75 {
				st.paraTextLen = len(txt)
				st.paraCount = 1
				st.commas = strings.Count(txt, ",")
			}
			return st

		case "blockquote":
			txt, linkChars := collectTextStats(n)
			if inLink {
				linkChars = len(txt)
			}
			st := subtreeStats{totalTextLen: len(txt), totalLinkLen: linkChars}
			if len(txt) >= 20 && !isBoilerplateText(txt) && linkDensity(len(txt), linkChars) < 0.6 {
				st.blockquoteLen = len(txt)
			}
			return st

		case "li":
			txt, linkChars := collectTextStats(n)
			if inLink {
				linkChars = len(txt)
			}
			st := subtreeStats{totalTextLen: len(txt), totalLinkLen: linkChars}
			if len(txt) >= 20 && !isBoilerplateText(txt) && linkDensity(len(txt), linkChars) < 0.55 {
				st.listItemTextLen = len(txt)
			}
			return st
		}

		var acc subtreeStats
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			acc.add(walk(c, inLink))
		}

		if tag == "article" || tag == "main" || tag == "section" || tag == "div" {
			if score, ok := scoreSubtree(n, tag, acc); ok {
				if score > bestScore {
					bestScore = score
					bestNode = n
				}
				if tag == "article" && score > bestArticleScore {
					bestArticleScore = score
					bestArticle = n
					bestArticlePara = acc.paraTextLen + acc.blockquoteLen
				}
			}
		}
		return acc
	}

	walk(doc, false)

	// Prefer a substantive <article> over a broader outer <main>/<div> wrapper that sums
	// unrelated sibling cards alongside the article.
	if bestArticle != nil && bestArticlePara >= 120 && bestArticleScore >= bestScore*0.6 {
		return bestArticle
	}
	if bestNode != nil {
		return bestNode
	}
	if body := findFirstTag(doc, "body"); body != nil {
		return body
	}
	return doc
}

func scoreSubtree(n *html.Node, tag string, st subtreeStats) (float64, bool) {
	proseLen := st.paraTextLen + st.blockquoteLen + st.listItemTextLen/2
	if proseLen < 60 && st.totalTextLen < 120 {
		return 0, false
	}

	ld := linkDensity(st.totalTextLen, st.totalLinkLen)
	if ld > 0.6 && st.paraCount < 2 {
		return 0, false
	}

	score := float64(st.paraTextLen) + float64(st.blockquoteLen)*0.85 + float64(st.listItemTextLen)*0.45
	score += float64(st.paraCount) * 35.0
	score += float64(st.commas) * 8.0

	switch tag {
	case "article":
		score += 180
	case "main":
		score += 90
	case "section":
		score += 15
	}

	tokens := splitIdentifierTokens(classAndIDText(n))
	if hasPositiveContentTokens(tokens) {
		score += 140
	}
	if hasWeakNegativeTokens(tokens) {
		score -= 120
	}

	// Penalize containers whose text is mostly links (recirculation grids / link directories).
	score *= (1.0 - ld*0.85)
	if score <= 0 {
		return 0, false
	}
	return score, true
}

func extractTitle(doc, root *html.Node, meta docMeta) string {
	// Prefer a clean <h1> inside the selected article container.
	if h1 := findFirstHeadingInSubtree(root, "h1"); h1 != "" && len(h1) >= 4 && len(h1) <= 300 {
		return h1
	}
	if meta.headline != "" {
		return meta.headline
	}
	if meta.ogTitle != "" {
		return meta.ogTitle
	}
	if titleNode := findFirstTag(doc, "title"); titleNode != nil {
		if t := collectInlineText(titleNode); t != "" {
			return t
		}
	}
	return ""
}

func extractByline(doc, root *html.Node, meta docMeta) string {
	if b := cleanByline(meta.author); b != "" {
		return b
	}
	if b := findDOMByline(root); b != "" {
		return b
	}
	if root != doc {
		if b := findDOMByline(doc); b != "" {
			return b
		}
	}
	return ""
}

func findDOMByline(scope *html.Node) string {
	var found string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if found != "" {
			return
		}
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			if isHardSkipTag(tag) || isHiddenNode(n) || tag == "nav" || tag == "footer" || tag == "aside" {
				return
			}
			if isBylineNode(n) {
				if candidate := cleanByline(collectInlineText(n)); candidate != "" {
					found = candidate
					return
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(scope)
	return found
}

func isBylineNode(n *html.Node) bool {
	if hasRelToken(getAttr(n, "rel"), "author") {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(getAttr(n, "itemprop")), "author") {
		return true
	}
	hint := classAndIDText(n)
	if hint == "" {
		return false
	}
	// Exclude author bio/avatar/photo containers that aren't concise bylines.
	for _, skip := range []string{"bio", "avatar", "photo", "image", "img", "card", "box", "description", "about", "social", "list"} {
		if hasToken(hint, skip) {
			return false
		}
	}
	for _, tok := range []string{"byline", "author", "writer", "contributor"} {
		if hasToken(hint, tok) {
			return true
		}
	}
	return false
}

// NormalizeByline trims whitespace, removes redundant leading "By " prefixes,
// and drops URLs or excessively long non-byline strings.
func NormalizeByline(raw string) string {
	return cleanByline(raw)
}

func cleanByline(raw string) string {
	s := ingest.CleanWhitespace(raw)
	if s == "" {
		return ""
	}
	// Reject URLs or email-only strings as bylines.
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.Contains(s, "://") {
		return ""
	}
	for _, prefix := range []string{"by ", "written by ", "author: ", "reported by "} {
		if strings.HasPrefix(lower, prefix) {
			s = strings.TrimSpace(s[len(prefix):])
			lower = strings.ToLower(s)
		}
	}
	// Strip trailing pipe/bullet metadata like "Jane Doe | Updated Jan 2026".
	if idx := strings.Index(s, " | "); idx > 2 {
		s = strings.TrimSpace(s[:idx])
	}
	if len(s) < 2 || len(s) > 120 {
		return ""
	}
	if len(strings.Fields(s)) > 12 {
		return ""
	}
	return s
}

func extractBlocks(root *html.Node, articleTitle string) []ContentBlock {
	normTitle := normalizeComparableText(articleTitle)
	var blocks []ContentBlock

	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			if isHardSkipTag(tag) || isHiddenNode(n) || isBoilerplateRole(n) {
				return
			}
			if n != root && (tag == "nav" || tag == "footer" || tag == "aside" || tag == "header" || isNoiseContainer(n)) {
				return
			}

			switch tag {
			case "h1", "h2", "h3", "h4", "h5", "h6":
				txt, linkChars := collectTextStats(n)
				if txt == "" || isBoilerplateText(txt) {
					return
				}
				if normTitle != "" && normalizeComparableText(txt) == normTitle {
					return
				}
				// Skip pure link-only headings that are likely related-article cards inside a list.
				if tag != "h1" && len(txt) < 120 && linkDensity(len(txt), linkChars) >= 0.95 && isNoiseHeading(txt) {
					return
				}
				blocks = append(blocks, ContentBlock{
					Kind:  BlockHeading,
					Level: mapHeadingLevel(tag),
					Text:  txt,
				})
				return

			case "p":
				txt, linkChars := collectTextStats(n)
				if txt == "" || isBoilerplateText(txt) {
					return
				}
				ld := linkDensity(len(txt), linkChars)
				// Skip short link-only promo paragraphs (e.g. "Read more: ...").
				if ld >= 0.85 && len(txt) < 120 {
					return
				}
				if len(txt) < 15 && len(strings.Fields(txt)) < 3 {
					return
				}
				blocks = append(blocks, ContentBlock{
					Kind: BlockParagraph,
					Text: txt,
				})
				return

			case "blockquote":
				txt, linkChars := collectTextStats(n)
				if len(txt) < 10 || isBoilerplateText(txt) {
					return
				}
				if linkDensity(len(txt), linkChars) >= 0.85 && len(txt) < 100 {
					return
				}
				blocks = append(blocks, ContentBlock{
					Kind: BlockBlockquote,
					Text: txt,
				})
				return

			case "ul", "ol":
				items, ok := extractListItems(n)
				if ok {
					blocks = append(blocks, ContentBlock{
						Kind:    BlockList,
						Ordered: tag == "ol",
						Items:   items,
					})
				}
				return
			}
		}

		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return blocks
}

func extractListItems(listNode *html.Node) ([]string, bool) {
	var (
		items          []string
		totalChars     int
		totalLinkChars int
		linkOnlyItems  int
	)
	for c := listNode.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode || strings.ToLower(c.Data) != "li" {
			continue
		}
		if isHiddenNode(c) || isNoiseContainer(c) {
			continue
		}
		txt, linkChars := collectTextStats(c)
		if txt == "" || isBoilerplateText(txt) {
			continue
		}
		items = append(items, txt)
		totalChars += len(txt)
		totalLinkChars += linkChars
		if linkDensity(len(txt), linkChars) >= 0.85 {
			linkOnlyItems++
		}
	}
	if len(items) == 0 {
		return nil, false
	}
	// Filter out navigation, tag lists, share lists, and "Related Articles" link lists.
	ld := linkDensity(totalChars, totalLinkChars)
	avgNonLink := float64(totalChars-totalLinkChars) / float64(len(items))
	if len(items) >= 2 && ld > 0.75 && avgNonLink < 18 {
		return nil, false
	}
	if len(items) >= 2 && linkOnlyItems == len(items) && totalChars/len(items) < 90 {
		return nil, false
	}
	return items, true
}

func extractFallbackBlocks(root *html.Node) []ContentBlock {
	var blocks []ContentBlock
	var cur strings.Builder

	flush := func() {
		txt := ingest.CleanWhitespace(ingest.StripEmbedBoilerplate(cur.String()))
		cur.Reset()
		if len(txt) >= 35 && !isBoilerplateText(txt) {
			blocks = append(blocks, ContentBlock{Kind: BlockParagraph, Text: txt})
		}
	}

	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			if isHardSkipTag(tag) || isHiddenNode(n) || isBoilerplateRole(n) {
				return
			}
			if n != root && (tag == "nav" || tag == "footer" || tag == "aside" || tag == "header" || isNoiseContainer(n)) {
				return
			}
			if tag == "br" {
				// Consecutive <br><br> (even with intervening whitespace like <br>\n<br>) splits paragraphs.
				if hasNextSiblingBR(n) {
					flush()
				} else {
					cur.WriteByte(' ')
				}
				return
			}
			if isBlockBreakTag(tag) {
				flush()
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c)
				}
				flush()
				return
			}
		} else if n.Type == html.TextNode {
			cur.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	flush()
	return blocks
}

func hasNextSiblingBR(n *html.Node) bool {
	for sib := n.NextSibling; sib != nil; sib = sib.NextSibling {
		if sib.Type == html.TextNode && strings.TrimSpace(sib.Data) == "" {
			continue
		}
		return sib.Type == html.ElementNode && strings.EqualFold(sib.Data, "br")
	}
	return false
}

func cleanupBlocks(blocks []ContentBlock) []ContentBlock {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]ContentBlock, 0, len(blocks))
	for _, b := range blocks {
		if len(out) > 0 {
			prev := out[len(out)-1]
			if prev.Kind == b.Kind && b.Kind != BlockList && prev.Text == b.Text {
				continue
			}
		}
		out = append(out, b)
	}
	// Drop trailing orphan headings (e.g. a "Related Articles" heading whose list was stripped).
	for len(out) > 0 && out[len(out)-1].Kind == BlockHeading {
		out = out[:len(out)-1]
	}
	return out
}

func hasBodyBlocks(blocks []ContentBlock) bool {
	for _, b := range blocks {
		if b.Kind != BlockHeading {
			return true
		}
	}
	return false
}

func countBlockWords(blocks []ContentBlock) int {
	total := 0
	for _, b := range blocks {
		if b.Kind == BlockList {
			for _, item := range b.Items {
				total += len(strings.Fields(item))
			}
		} else {
			total += len(strings.Fields(b.Text))
		}
	}
	return total
}

func mapHeadingLevel(tag string) int {
	switch tag {
	case "h1", "h2":
		return 2
	case "h3":
		return 3
	default:
		return 4
	}
}

func findFirstHeadingInSubtree(root *html.Node, tag string) string {
	var found string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if found != "" {
			return
		}
		if n.Type == html.ElementNode {
			ctag := strings.ToLower(n.Data)
			if isHardSkipTag(ctag) || isHiddenNode(n) || ctag == "nav" || ctag == "footer" || ctag == "aside" {
				return
			}
			if ctag == tag {
				found = collectInlineText(n)
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return found
}

// collectInlineText extracts readable text from a node without inserting stray spaces around inline tags.
func collectInlineText(root *html.Node) string {
	txt, _ := collectTextStats(root)
	return txt
}

// collectTextStats extracts normalized text from root and counts characters located inside <a> elements.
func collectTextStats(root *html.Node) (string, int) {
	var (
		all  strings.Builder
		link strings.Builder
	)
	var walk func(*html.Node, bool)
	walk = func(n *html.Node, inLink bool) {
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			if isHardSkipTag(tag) || isHiddenNode(n) {
				return
			}
			if n != root && (tag == "nav" || tag == "footer" || tag == "aside" || isBoilerplateRole(n) || isNoiseContainer(n)) {
				return
			}
			if tag == "a" {
				inLink = true
			}
			if tag == "br" {
				all.WriteByte(' ')
				if inLink {
					link.WriteByte(' ')
				}
				return
			}
			needSpace := n != root && isBlockBreakTag(tag)
			if needSpace {
				all.WriteByte(' ')
				if inLink {
					link.WriteByte(' ')
				}
			}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c, inLink)
			}
			if needSpace {
				all.WriteByte(' ')
				if inLink {
					link.WriteByte(' ')
				}
			}
			return
		}
		if n.Type == html.TextNode {
			all.WriteString(n.Data)
			if inLink {
				link.WriteString(n.Data)
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, inLink)
		}
	}
	walk(root, false)
	cleaned := ingest.CleanWhitespace(ingest.StripEmbedBoilerplate(all.String()))
	cleanedLink := ingest.CleanWhitespace(ingest.StripEmbedBoilerplate(link.String()))
	return cleaned, len(cleanedLink)
}

func linkDensity(totalChars, linkChars int) float64 {
	if totalChars <= 0 {
		return 0
	}
	if linkChars > totalChars {
		return 1
	}
	return float64(linkChars) / float64(totalChars)
}

func isHardSkipTag(tag string) bool {
	switch tag {
	case "script", "style", "noscript", "svg", "template",
		"iframe", "canvas", "object", "embed",
		"audio", "video", "source", "track", "picture", "figcaption",
		"form", "button", "input", "select", "textarea", "option", "optgroup",
		"dialog", "menu", "menuitem":
		return true
	}
	return false
}

func isBlockBreakTag(tag string) bool {
	switch tag {
	case "p", "div", "section", "article", "main", "header", "footer", "aside", "nav",
		"blockquote", "pre", "ul", "ol", "li", "dl", "dt", "dd",
		"h1", "h2", "h3", "h4", "h5", "h6", "hr",
		"table", "thead", "tbody", "tfoot", "tr", "td", "th", "figure":
		return true
	}
	return false
}

func isHiddenNode(n *html.Node) bool {
	for _, a := range n.Attr {
		key := strings.ToLower(a.Key)
		switch key {
		case "hidden":
			return true
		case "aria-hidden":
			if strings.EqualFold(strings.TrimSpace(a.Val), "true") {
				return true
			}
		case "style":
			compact := strings.ToLower(strings.ReplaceAll(a.Val, " ", ""))
			if strings.Contains(compact, "display:none") || strings.Contains(compact, "visibility:hidden") {
				return true
			}
		}
	}
	return false
}

func isBoilerplateRole(n *html.Node) bool {
	switch strings.ToLower(strings.TrimSpace(getAttr(n, "role"))) {
	case "navigation", "banner", "contentinfo", "complementary", "search",
		"dialog", "alertdialog", "menu", "menubar", "toolbar", "form":
		return true
	}
	return false
}

func classAndIDText(n *html.Node) string {
	cls := getAttr(n, "class")
	id := getAttr(n, "id")
	if cls == "" && id == "" {
		return ""
	}
	return strings.ToLower(cls + " " + id)
}

// isNoiseContainer detects advertisement, navigation, related-link, share, comment,
// and newsletter widgets while avoiding false positives on primary article wrappers.
func isNoiseContainer(n *html.Node) bool {
	hint := classAndIDText(n)
	if hint == "" {
		return false
	}
	tokens := splitIdentifierTokens(hint)
	if len(tokens) == 0 {
		return false
	}

	// Match compound noise patterns strictly on token boundaries (exact token or adjacent
	// token pair) so patterns like "ad-content" never false-positive on "lead-content" or
	// "thread-content".
	for i, tok := range tokens {
		if _, bad := compoundNoiseExactTokens[tok]; bad {
			return true
		}
		if i+1 < len(tokens) {
			if _, bad := compoundNoisePairs[[2]string{tok, tokens[i+1]}]; bad {
				return true
			}
		}
	}

	if hasPositiveContentTokens(tokens) {
		return false
	}

	for _, tok := range tokens {
		if _, bad := noiseTokens[tok]; bad {
			return true
		}
	}
	return false
}

var compoundNoiseExactTokens = map[string]struct{}{
	"relatedarticles": {},
	"relatedposts":    {},
	"relatedstories":  {},
	"relatedlinks":    {},
	"relatedcontent":  {},
	"embedcode":       {},
	"embedurl":        {},
	"audiomodule":     {},
	"audioplayer":     {},
	"resaudio":        {},
}

var compoundNoisePairs = map[[2]string]struct{}{
	{"related", "articles"}: {}, {"related", "posts"}: {}, {"related", "stories"}: {},
	{"related", "links"}: {}, {"related", "content"}: {},
	{"recommended", "stories"}: {}, {"recommended", "articles"}: {}, {"recommended", "posts"}: {},
	{"more", "stories"}: {}, {"more", "articles"}: {}, {"more", "from"}: {},
	{"popular", "posts"}: {}, {"popular", "stories"}: {}, {"most", "read"}: {}, {"most", "popular"}: {},
	{"read", "more"}: {}, {"read", "next"}: {}, {"up", "next"}: {},
	{"further", "reading"}: {}, {"see", "also"}: {}, {"also", "read"}: {},
	{"article", "footer"}: {}, {"article", "meta"}: {}, {"article", "share"}: {}, {"article", "tags"}: {},
	{"article", "related"}: {}, {"article", "nav"}: {}, {"article", "ad"}: {}, {"article", "byline"}: {}, {"article", "author"}: {},
	{"post", "footer"}: {}, {"post", "meta"}: {}, {"post", "share"}: {}, {"post", "tags"}: {},
	{"post", "navigation"}: {}, {"post", "related"}: {}, {"post", "ad"}: {}, {"post", "byline"}: {}, {"post", "author"}: {},
	{"entry", "footer"}: {}, {"entry", "meta"}: {}, {"entry", "share"}: {}, {"entry", "tags"}: {},
	{"entry", "related"}: {}, {"entry", "byline"}: {}, {"entry", "author"}: {},
	{"story", "footer"}: {}, {"story", "meta"}: {}, {"story", "share"}: {}, {"story", "tags"}: {},
	{"story", "related"}: {}, {"story", "links"}: {}, {"story", "ad"}: {}, {"story", "byline"}: {}, {"story", "author"}: {},
	{"content", "ad"}: {}, {"ad", "content"}: {}, {"ad", "slot"}: {}, {"ad", "unit"}: {},
	{"ad", "banner"}: {}, {"ad", "wrapper"}: {}, {"ad", "container"}: {}, {"ad", "box"}: {},
	{"author", "bio"}: {}, {"author", "box"}: {}, {"author", "card"}: {},
	{"site", "header"}: {}, {"site", "footer"}: {}, {"site", "nav"}: {},
	{"cookie", "banner"}: {}, {"cookie", "consent"}: {}, {"consent", "banner"}: {},
	{"newsletter", "signup"}: {}, {"newsletter", "box"}: {}, {"newsletter", "form"}: {},
	{"subscribe", "box"}: {}, {"signup", "box"}: {},
	{"social", "share"}: {}, {"share", "buttons"}: {}, {"share", "bar"}: {}, {"share", "tools"}: {}, {"sharing", "tools"}: {},
	{"comment", "section"}: {}, {"comments", "section"}: {}, {"comment", "list"}: {}, {"comment", "form"}: {},
	{"embed", "code"}: {}, {"embed", "url"}: {}, {"embed", "box"}: {}, {"embed", "card"}: {},
	{"embed", "widget"}: {}, {"embed", "player"}: {}, {"embed", "modal"}: {}, {"embed", "overlay"}: {},
	{"embed", "tools"}: {}, {"embed", "label"}: {}, {"embed", "wrapper"}: {}, {"embed", "container"}: {},
	{"audio", "module"}: {}, {"audio", "tool"}: {}, {"audio", "tools"}: {}, {"audio", "player"}: {},
	{"audio", "controls"}: {}, {"audio", "embed"}: {},
	{"video", "player"}: {}, {"media", "embed"}: {}, {"player", "embed"}: {}, {"share", "embed"}: {},
}

var noiseTokens = map[string]struct{}{
	"ad": {}, "ads": {}, "advert": {}, "advertisement": {}, "adslot": {}, "adunit": {},
	"adbox": {}, "adbanner": {}, "adwrapper": {}, "adcontainer": {}, "dfp": {},
	"sponsor": {}, "sponsored": {}, "promo": {}, "promotion": {}, "promotional": {},
	"outbrain": {}, "taboola": {}, "commercial": {},
	"nav": {}, "navbar": {}, "navigation": {}, "breadcrumb": {}, "breadcrumbs": {},
	"menu": {}, "menubar": {}, "toolbar": {}, "pagination": {}, "pager": {}, "masthead": {}, "topbar": {},
	"related": {}, "recommended": {}, "recommendation": {}, "recommendations": {}, "recirculation": {},
	"trending": {}, "popular": {},
	"share": {}, "sharing": {}, "social": {}, "follow": {},
	"newsletter": {}, "subscribe": {}, "subscription": {}, "signup": {}, "paywall": {},
	"comment": {}, "comments": {}, "disqus": {}, "respond": {},
	"sidebar": {}, "widget": {}, "rail": {}, "footer": {}, "copyright": {},
	"cookie": {}, "consent": {}, "modal": {}, "popup": {}, "overlay": {},
	"tags": {}, "taglist": {}, "topics": {}, "byline": {}, "dateline": {},
	"caption": {}, "figcaption": {}, "credit": {},
}

func hasPositiveContentTokens(tokens []string) bool {
	for _, tok := range tokens {
		switch tok {
		case "article", "body", "content", "entry", "main", "post", "story", "prose", "markdown", "richtext", "copy":
			return true
		}
	}
	return false
}

func hasWeakNegativeTokens(tokens []string) bool {
	for _, tok := range tokens {
		switch tok {
		case "sidebar", "footer", "header", "nav", "menu", "related", "comments", "comment", "widget", "promo", "ad", "ads":
			return true
		}
	}
	return false
}

func hasToken(hint, want string) bool {
	for _, tok := range splitIdentifierTokens(hint) {
		if tok == want {
			return true
		}
	}
	return false
}

func splitIdentifierTokens(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func normalizeComparableText(s string) string {
	return strings.ToLower(ingest.CleanWhitespace(s))
}

func isBoilerplateText(txt string) bool {
	switch strings.ToLower(strings.TrimSpace(txt)) {
	case "advertisement", "advertising", "sponsored", "sponsored content", "promoted",
		"share", "share this", "share this article", "share on facebook", "share on twitter",
		"read more", "continue reading", "skip to content", "skip to main content",
		"back to top", "print", "email", "comments", "leave a comment", "follow us",
		"sign up", "subscribe", "loading...", "loading",
		"download", "embed", "embed code", "copy embed code", "toggle more options":
		return true
	}
	return false
}

func isNoiseHeading(txt string) bool {
	lower := strings.ToLower(strings.TrimSpace(txt))
	for _, prefix := range []string{"related", "more from", "more stories", "recommended", "trending", "popular", "read next", "most read", "advertisement"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func isJSRequiredStub(lower string) bool {
	for _, phrase := range []string{
		"enable javascript",
		"javascript is required",
		"javascript must be enabled",
		"turn on javascript",
		"please enable cookies",
		"checking your browser",
		"just a moment",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// extractJSONLDAuthor extracts a clean author string from a JSON-LD author field
// (which may be a string, an object with "name", or an array of either).
func extractJSONLDAuthor(v any) string {
	switch val := v.(type) {
	case string:
		return cleanByline(val)
	case map[string]any:
		if name, ok := val["name"].(string); ok {
			return cleanByline(name)
		}
	case []any:
		names := make([]string, 0, len(val))
		seen := make(map[string]struct{}, len(val))
		for _, item := range val {
			if name := extractJSONLDAuthor(item); name != "" {
				key := strings.ToLower(name)
				if _, dup := seen[key]; !dup {
					seen[key] = struct{}{}
					names = append(names, name)
				}
			}
		}
		if len(names) > 0 {
			return cleanByline(strings.Join(names, ", "))
		}
	case json.RawMessage:
		var decoded any
		if err := json.Unmarshal(val, &decoded); err == nil {
			return extractJSONLDAuthor(decoded)
		}
	}
	return ""
}
