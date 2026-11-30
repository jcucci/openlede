package paywall

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"

	"golang.org/x/net/html"

	"github.com/jcucci/openlede/internal/ingest"
)

// Status constants for paywall checks.
const (
	StatusFree      = "free"
	StatusPaywalled = "paywalled"
	StatusUnknown   = "unknown"
)

// Detector identifies paywalled domains/pages and detects explicit open content licenses.
type Detector struct {
	blockedDomains      map[string]struct{}
	allowedCopyLicenses map[string]struct{}
}

// Result describes the paywall and licensing verdict for an article.
type Result struct {
	Status        string
	Reason        string
	License       string
	AllowCopy     bool
	ExtractedText string
}

func NewDetector(blockedDomains, allowedCopyLicenses []string) *Detector {
	blocked := make(map[string]struct{}, len(blockedDomains))
	for _, d := range blockedDomains {
		d = strings.ToLower(strings.TrimSpace(d))
		d = strings.TrimSuffix(d, ".")
		d = strings.TrimPrefix(d, "www.")
		if d != "" {
			blocked[d] = struct{}{}
		}
	}
	allowed := make(map[string]struct{}, len(allowedCopyLicenses))
	for _, lic := range allowedCopyLicenses {
		lic = normalizeLicense(lic)
		if lic != "" {
			allowed[lic] = struct{}{}
		}
	}
	return &Detector{
		blockedDomains:      blocked,
		allowedCopyLicenses: allowed,
	}
}

// IsBlockedURL returns true when the URL's host matches a configured paywalled domain.
func (d *Detector) IsBlockedURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	host = strings.TrimSuffix(host, ".")
	host = strings.TrimPrefix(host, "www.")
	if host == "" {
		return false
	}
	if _, ok := d.blockedDomains[host]; ok {
		return true
	}
	for domain := range d.blockedDomains {
		if strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

// IsCopyAllowed checks whether a given license string permits storing a local copy.
func (d *Detector) IsCopyAllowed(license string) bool {
	lic := normalizeLicense(license)
	if lic == "" {
		return false
	}
	_, ok := d.allowedCopyLicenses[lic]
	return ok
}

var (
	reCCLicense = regexp.MustCompile(`(?i)creativecommons\.org/licenses/([a-z\-]+)/([0-9]+\.[0-9]+)`)
	reCCZero    = regexp.MustCompile(`(?i)creativecommons\.org/publicdomain/zero/([0-9]+\.[0-9]+)`)
)

var paywallPhrases = []string{
	"subscribe to continue reading",
	"already a subscriber",
	"subscription required to read",
	"create a free account to continue reading",
	"unlock this article",
	"for subscribers only",
	"become a member to read",
	"you have reached your article limit",
	"register to continue reading",
}

// Analyze inspects HTTP status and HTML DOM to detect paywalls, explicit page licenses, and readable text.
func (d *Detector) Analyze(rawURL string, statusCode int, htmlBody string, sourceLicense string, sourceAllowCopy bool) Result {
	res := Result{
		Status:  StatusFree,
		License: normalizeLicense(sourceLicense),
	}

	if d.IsBlockedURL(rawURL) {
		res.Status = StatusPaywalled
		res.Reason = "blocked domain"
		return res
	}
	if statusCode == 402 {
		res.Status = StatusPaywalled
		res.Reason = "http 402 payment required"
		return res
	}
	if statusCode == 403 {
		res.Status = StatusUnknown
		res.Reason = "http 403 forbidden"
		return res
	}

	if strings.TrimSpace(htmlBody) != "" {
		doc, err := html.Parse(strings.NewReader(htmlBody))
		if err == nil {
			meta := inspectDocument(doc)
			if meta.paywalled {
				res.Status = StatusPaywalled
				res.Reason = meta.paywallReason
				return res
			}

			extracted := extractTextFromDoc(doc)
			lowerText := strings.ToLower(extracted)
			for _, phrase := range paywallPhrases {
				if strings.Contains(lowerText, phrase) {
					res.Status = StatusPaywalled
					res.Reason = "paywall phrase: " + phrase
					return res
				}
			}

			res.ExtractedText = extracted
			if res.License == "" && meta.license != "" {
				res.License = normalizeLicense(meta.license)
			}
		}
	}

	if sourceAllowCopy || d.IsCopyAllowed(res.License) {
		res.AllowCopy = true
	}
	return res
}

// ExtractReadableText parses HTML and extracts clean paragraph text from <article> or <main>.
func ExtractReadableText(htmlBody string) string {
	doc, err := html.Parse(strings.NewReader(htmlBody))
	if err != nil {
		return ingest.StripHTML(htmlBody)
	}
	return extractTextFromDoc(doc)
}

type docMeta struct {
	paywalled     bool
	paywallReason string
	license       string
}

func inspectDocument(doc *html.Node) docMeta {
	var meta docMeta
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if meta.paywalled {
			return
		}
		if n.Type == html.ElementNode {
			switch strings.ToLower(n.Data) {
			case "meta":
				checkMetaTag(n, &meta)
			case "script":
				if strings.Contains(strings.ToLower(getAttr(n, "type")), "ld+json") {
					var sb strings.Builder
					for c := n.FirstChild; c != nil; c = c.NextSibling {
						if c.Type == html.TextNode {
							sb.WriteString(c.Data)
						}
					}
					checkJSONLD(sb.String(), &meta)
				}
			case "link", "a":
				// Only trust explicit rel="license" links for page-level licensing (never arbitrary body links).
				if hasRelToken(getAttr(n, "rel"), "license") && meta.license == "" {
					if lic := parseLicenseURL(getAttr(n, "href")); lic != "" {
						meta.license = lic
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return meta
}

func checkMetaTag(n *html.Node, meta *docMeta) {
	key := strings.ToLower(strings.TrimSpace(getAttr(n, "property")))
	if key == "" {
		key = strings.ToLower(strings.TrimSpace(getAttr(n, "name")))
	}
	val := strings.ToLower(strings.TrimSpace(getAttr(n, "content")))
	if key == "" || val == "" {
		return
	}
	if key == "article:content_tier" || key == "content_tier" || key == "paywall" || strings.HasSuffix(key, ":content_tier") {
		switch val {
		case "locked", "subscriber", "subscribers", "metered", "premium", "true":
			meta.paywalled = true
			meta.paywallReason = "locked meta " + key + "=" + val
		}
	}
}

func checkJSONLD(raw string, meta *docMeta) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return
	}
	var payload any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return
	}
	inspectJSONLDNode(payload, true, meta)
}

func inspectJSONLDNode(v any, isTopLevel bool, meta *docMeta) {
	switch node := v.(type) {
	case []any:
		for _, item := range node {
			inspectJSONLDNode(item, isTopLevel, meta)
		}
	case map[string]any:
		if graph, ok := node["@graph"]; ok {
			inspectJSONLDNode(graph, true, meta)
		}
		if isTopLevel || isArticleLDType(node["@type"]) {
			if freeVal, exists := node["isAccessibleForFree"]; exists && isExplicitFalse(freeVal) {
				meta.paywalled = true
				meta.paywallReason = "schema.org isAccessibleForFree=false"
				return
			}
			if meta.license == "" {
				if licVal, ok := node["license"].(string); ok {
					if lic := parseLicenseURL(licVal); lic != "" {
						meta.license = lic
					} else if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(licVal)), "CC") {
						meta.license = normalizeLicense(licVal)
					}
				}
			}
		}
	}
}

func isArticleLDType(t any) bool {
	check := func(s string) bool {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "article", "newsarticle", "reportagenewsarticle", "blogposting", "webpage":
			return true
		}
		return false
	}
	switch v := t.(type) {
	case string:
		return check(v)
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && check(s) {
				return true
			}
		}
	}
	return false
}

func isExplicitFalse(v any) bool {
	switch val := v.(type) {
	case bool:
		return !val
	case string:
		s := strings.ToLower(strings.TrimSpace(val))
		return s == "false" || s == "0"
	case float64:
		return val == 0
	}
	return false
}

func parseLicenseURL(raw string) string {
	if m := reCCZero.FindStringSubmatch(raw); len(m) == 2 {
		return "CC0-" + m[1]
	}
	if m := reCCLicense.FindStringSubmatch(raw); len(m) == 3 {
		return "CC-" + strings.ToUpper(m[1]) + "-" + m[2]
	}
	return ""
}

func extractTextFromDoc(doc *html.Node) string {
	// Prefer the largest <article> or <main> subtree, skipping boilerplate containers.
	root := findBestContainer(doc, "article")
	if root == nil {
		root = findBestContainer(doc, "main")
	}
	if root == nil {
		root = findFirstTag(doc, "body")
	}
	if root == nil {
		root = doc
	}

	var paras []string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			if isBoilerplateTag(tag) {
				return
			}
			if tag == "p" {
				txt := collectNodeText(n)
				if len(txt) >= 35 {
					paras = append(paras, txt)
				}
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)

	if len(paras) > 0 {
		return strings.Join(paras, "\n\n")
	}
	return collectNodeText(root)
}

func findBestContainer(doc *html.Node, tag string) *html.Node {
	var best *html.Node
	bestLen := 0
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && strings.ToLower(n.Data) == tag {
			l := len(collectNodeText(n))
			if l > bestLen && l >= 120 {
				best = n
				bestLen = l
			}
			// Don't descend into nested <article> cards when evaluating containers.
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return best
}

func findFirstTag(doc *html.Node, tag string) *html.Node {
	var found *html.Node
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if found != nil {
			return
		}
		if n.Type == html.ElementNode && strings.ToLower(n.Data) == tag {
			found = n
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return found
}

func collectNodeText(root *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && isBoilerplateTag(strings.ToLower(n.Data)) {
			return
		}
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
			b.WriteByte(' ')
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return ingest.CleanWhitespace(b.String())
}

func isBoilerplateTag(tag string) bool {
	switch tag {
	case "script", "style", "noscript", "svg", "template", "nav", "footer", "aside", "form":
		return true
	}
	return false
}

func getAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func hasRelToken(relAttr, token string) bool {
	for _, field := range strings.Fields(strings.ToLower(relAttr)) {
		if field == token {
			return true
		}
	}
	return false
}

func normalizeLicense(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, " ", "-")
	return s
}
