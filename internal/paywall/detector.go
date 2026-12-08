package paywall

import (
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/net/html"

	"github.com/jcucci/openlede/internal/ingest"
)

// ErrInvalidDomain is returned when a domain or URL cannot be normalized to a valid hostname.
var ErrInvalidDomain = errors.New("invalid domain")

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
	Article       ExtractedArticle
}

func NewDetector(blockedDomains, allowedCopyLicenses []string) *Detector {
	blocked := make(map[string]struct{}, len(blockedDomains))
	for _, d := range blockedDomains {
		if norm, err := NormalizeDomain(d); err == nil {
			blocked[norm] = struct{}{}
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

// WithAdditionalBlockedDomains returns a new Detector with extra blocked domains merged
// onto d's configured domains and allowed copy licenses without mutating d.
func (d *Detector) WithAdditionalBlockedDomains(extra []string) *Detector {
	blocked := make(map[string]struct{}, len(d.blockedDomains)+len(extra))
	for domain := range d.blockedDomains {
		blocked[domain] = struct{}{}
	}
	for _, raw := range extra {
		if norm, err := NormalizeDomain(raw); err == nil {
			blocked[norm] = struct{}{}
		}
	}
	allowed := make(map[string]struct{}, len(d.allowedCopyLicenses))
	for lic := range d.allowedCopyLicenses {
		allowed[lic] = struct{}{}
	}
	return &Detector{
		blockedDomains:      blocked,
		allowedCopyLicenses: allowed,
	}
}

// NormalizeDomain validates and normalizes a bare domain (e.g. "www.Example.com.") or
// HTTP(S) URL (e.g. "https://www.example.com/article") into a canonical lowercase hostname.
func NormalizeDomain(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ErrInvalidDomain
	}
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			return "", ErrInvalidDomain
		}
	}

	var host string
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || u.User != nil {
			return "", ErrInvalidDomain
		}
		if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
			return "", ErrInvalidDomain
		}
		host = u.Hostname()
	} else {
		if strings.ContainsAny(s, ":@\\") {
			return "", ErrInvalidDomain
		}
		u, err := url.Parse("https://" + s)
		if err != nil || u.User != nil {
			return "", ErrInvalidDomain
		}
		host = u.Hostname()
	}

	host = normalizeHost(host)
	if !isValidDomain(host) {
		return "", ErrInvalidDomain
	}
	return host, nil
}

// ExtractDomain extracts and normalizes the hostname from an HTTP(S) URL.
func ExtractDomain(rawURL string) (string, error) {
	s := strings.TrimSpace(rawURL)
	if !strings.Contains(s, "://") {
		return "", ErrInvalidDomain
	}
	return NormalizeDomain(s)
}

// NormalizeDomains normalizes, deduplicates, and sorts a slice of domains.
func NormalizeDomains(domains []string) []string {
	if len(domains) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(domains))
	out := make([]string, 0, len(domains))
	for _, raw := range domains {
		norm, err := NormalizeDomain(raw)
		if err != nil {
			continue
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	sort.Strings(out)
	return out
}

// MatchesDomain reports whether normalized host equals blockedDomain or is a subdomain of it.
func MatchesDomain(host, blockedDomain string) bool {
	if host == "" || blockedDomain == "" {
		return false
	}
	return host == blockedDomain || strings.HasSuffix(host, "."+blockedDomain)
}

// URLMatchesDomain reports whether rawURL's hostname matches blockedDomain (exact or subdomain).
func URLMatchesDomain(rawURL, blockedDomain string) bool {
	blocked, err := NormalizeDomain(blockedDomain)
	if err != nil {
		return false
	}
	host, err := ExtractDomain(rawURL)
	if err != nil {
		return false
	}
	return MatchesDomain(host, blocked)
}

func normalizeHost(raw string) string {
	host := strings.ToLower(strings.TrimSpace(raw))
	host = strings.TrimSuffix(host, ".")
	if strings.HasPrefix(host, "www.") && strings.Count(host, ".") >= 2 {
		host = strings.TrimPrefix(host, "www.")
	}
	return host
}

func isValidDomain(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if !isASCIIAlnum(label[0]) || !isASCIIAlnum(label[len(label)-1]) {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !isASCIIAlnum(c) && c != '-' {
				return false
			}
		}
	}
	return true
}

func isASCIIAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

// IsBlockedURL returns true when the URL's host matches a configured paywalled domain.
func (d *Detector) IsBlockedURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := normalizeHost(u.Hostname())
	if host == "" {
		return false
	}
	if _, ok := d.blockedDomains[host]; ok {
		return true
	}
	for domain := range d.blockedDomains {
		if MatchesDomain(host, domain) {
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

			article := extractArticleFromDoc(doc, meta)
			extracted := article.PlainText()
			rawContainerText := extractRawContainerText(doc)
			if extracted == "" {
				extracted = rawContainerText
			}
			// Check paywall phrases against both extracted article text and the raw
			// main content container (excluding nav/footer/aside/scripts) so in-article
			// paywall gates with "paywall"/"subscribe" classes cannot evade detection.
			paywallCheckText := strings.ToLower(extracted)
			lowerRaw := paywallCheckText
			if rawContainerText != extracted {
				lowerRaw = strings.ToLower(rawContainerText)
			}
			for _, phrase := range paywallPhrases {
				if strings.Contains(paywallCheckText, phrase) || (lowerRaw != paywallCheckText && strings.Contains(lowerRaw, phrase)) {
					res.Status = StatusPaywalled
					res.Reason = "paywall phrase: " + phrase
					return res
				}
			}

			res.ExtractedText = extracted
			res.Article = article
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

// ExtractReadableText parses HTML and extracts clean readable article text.
func ExtractReadableText(htmlBody string) string {
	if strings.TrimSpace(htmlBody) == "" {
		return ""
	}
	doc, err := html.Parse(strings.NewReader(htmlBody))
	if err != nil {
		return ingest.StripHTML(htmlBody)
	}
	meta := inspectDocument(doc)
	if text := extractArticleFromDoc(doc, meta).PlainText(); text != "" {
		return text
	}
	return extractRawContainerText(doc)
}

type docMeta struct {
	paywalled     bool
	paywallReason string
	license       string
	author        string
	headline      string
	ogTitle       string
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
	rawVal := strings.TrimSpace(getAttr(n, "content"))
	val := strings.ToLower(rawVal)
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
	if meta.author == "" {
		switch key {
		case "author", "byl", "article:author", "parsely-author", "dc.creator":
			if cleaned := cleanByline(rawVal); cleaned != "" {
				meta.author = cleaned
			}
		}
	}
	if meta.ogTitle == "" {
		switch key {
		case "og:title", "twitter:title":
			if cleaned := ingest.CleanWhitespace(rawVal); cleaned != "" {
				meta.ogTitle = cleaned
			}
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
			if meta.author == "" {
				if authVal, exists := node["author"]; exists {
					if cleaned := extractJSONLDAuthor(authVal); cleaned != "" {
						meta.author = cleaned
					}
				}
			}
			if meta.headline == "" {
				if hl, ok := node["headline"].(string); ok {
					if cleaned := ingest.CleanWhitespace(hl); cleaned != "" {
						meta.headline = cleaned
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

func extractRawContainerText(doc *html.Node) string {
	// Prefer the largest <article> or <main> subtree, skipping structural boilerplate tags.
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
	return ingest.CleanWhitespace(ingest.StripEmbedBoilerplate(b.String()))
}

func isBoilerplateTag(tag string) bool {
	switch tag {
	case "script", "style", "noscript", "svg", "template",
		"nav", "footer", "aside", "form",
		"iframe", "object", "embed", "textarea",
		"audio", "video", "source", "track",
		"input", "select", "option", "optgroup", "canvas":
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
