package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	xhtml "golang.org/x/net/html"
)

const (
	AcceptFeed       = "application/rss+xml, application/atom+xml, application/feed+json, application/xml;q=0.9, */*;q=0.5"
	AcceptHTML       = "text/html, application/xhtml+xml;q=0.9, */*;q=0.5"
	AcceptDiscover   = "application/rss+xml, application/atom+xml, application/feed+json, application/xml;q=0.9, text/html;q=0.8, application/xhtml+xml;q=0.8, */*;q=0.5"
	AcceptJSON       = "application/json, */*;q=0.5"
	AcceptGitHubJSON = "application/vnd.github+json, application/json;q=0.9, */*;q=0.5"
)

// ErrBlockedAddress is returned when SSRF protection blocks a connection to a non-public IP address.
var ErrBlockedAddress = errors.New("blocked connection to non-public address")

// ErrBlockedRedirect is returned when a redirect targets a disallowed scheme or invalid URL.
var ErrBlockedRedirect = errors.New("blocked redirect")

type redirectCheckCtxKey struct{}

// WithRedirectCheck attaches an optional per-request redirect validator to ctx.
// Fetcher invokes fn inside http.Client.CheckRedirect before following each redirect.
func WithRedirectCheck(ctx context.Context, fn func(*url.URL) error) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, redirectCheckCtxKey{}, fn)
}

func redirectCheckFromContext(ctx context.Context) func(*url.URL) error {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(redirectCheckCtxKey{}).(func(*url.URL) error)
	return fn
}

// FeedItem is a normalized article entry parsed from RSS, Atom, or JSON Feed.
type FeedItem struct {
	Title       string
	URL         string
	Author      string
	PublishedAt time.Time // zero if missing or unparseable
	Excerpt     string
	Content     string
}

// Fetcher fetches feeds and article pages over HTTP with SSRF protection.
type Fetcher struct {
	Client               *http.Client
	UserAgent            string
	MaxBytes             int64
	AllowPrivateNetworks bool             // false in production; set true in tests using httptest.Server
	Adapters             *AdapterRegistry // source adapter registry bound to this SSRF-safe Fetcher

	defaultAdaptersOnce sync.Once
	defaultAdapters     *AdapterRegistry
}

func NewFetcher(userAgent string, timeout time.Duration) *Fetcher {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	f := &Fetcher{
		UserAgent: userAgent,
		MaxBytes:  4 << 20, // 4 MiB cap
	}
	dialer := &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
		Control: func(network, address string, c syscall.RawConn) error {
			if f.AllowPrivateNetworks {
				return nil
			}
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip, err := netip.ParseAddr(host)
			if err != nil {
				return fmt.Errorf("invalid resolved IP %q", host)
			}
			if isDisallowedIP(ip) {
				return fmt.Errorf("%w: %s", ErrBlockedAddress, ip)
			}
			return nil
		},
	}
	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
	f.Client = &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("stopped after 5 redirects")
			}
			if _, err := ValidateHTTPURL(req.URL.String()); err != nil {
				return fmt.Errorf("%w: %v", ErrBlockedRedirect, err)
			}
			if check := redirectCheckFromContext(req.Context()); check != nil {
				if err := check(req.URL); err != nil {
					return err
				}
			}
			return nil
		},
	}
	f.Adapters = NewAdapterRegistry(f)
	return f
}

// ValidateHTTPURL ensures raw is an absolute http:// or https:// URL with a host.
func ValidateHTTPURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("empty URL")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("unsupported URL scheme or missing host: %q", raw)
	}
	return u, nil
}

func isDisallowedIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return !ip.IsValid() ||
		ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified() ||
		isCarrierGradeNAT(ip)
}

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

func isCarrierGradeNAT(ip netip.Addr) bool {
	return ip.Is4() && cgnatPrefix.Contains(ip)
}

// ConditionalHeaders carries HTTP validator headers for conditional GET requests.
type ConditionalHeaders struct {
	ETag         string
	LastModified string
}

// FeedFetchResult captures the outcome of a conditional feed fetch.
type FeedFetchResult struct {
	Items        []FeedItem
	NotModified  bool   // true when the server responded HTTP 304 Not Modified
	ETag         string // response ETag header (trimmed), if present
	LastModified string // response Last-Modified header (trimmed), if present
	FinalURL     string
	StatusCode   int
}

// FetchFeed downloads and parses an RSS 2.0, Atom 1.0, or JSON Feed 1.1 URL.
func (f *Fetcher) FetchFeed(ctx context.Context, feedURL string, maxItems int) ([]FeedItem, error) {
	res, err := f.FetchFeedConditional(ctx, feedURL, maxItems, ConditionalHeaders{})
	if err != nil {
		return nil, err
	}
	return res.Items, nil
}

// FetchFeedConditional downloads and parses an RSS 2.0, Atom 1.0, or JSON Feed 1.1 URL
// using optional If-None-Match / If-Modified-Since validators. On HTTP 304 Not Modified,
// FeedFetchResult.NotModified is true and Items is nil with err == nil.
func (f *Fetcher) FetchFeedConditional(ctx context.Context, feedURL string, maxItems int, cond ConditionalHeaders) (FeedFetchResult, error) {
	resp, err := f.fetchResponseWithHeaders(ctx, feedURL, AcceptFeed, cond)
	if err != nil {
		return FeedFetchResult{
			StatusCode: resp.StatusCode,
			FinalURL:   resp.FinalURL,
		}, err
	}
	res := FeedFetchResult{
		ETag:         resp.ETag,
		LastModified: resp.LastModified,
		FinalURL:     resp.FinalURL,
		StatusCode:   resp.StatusCode,
	}
	if resp.StatusCode == http.StatusNotModified {
		res.NotModified = true
		if res.ETag == "" {
			res.ETag = strings.TrimSpace(cond.ETag)
		}
		if res.LastModified == "" {
			res.LastModified = strings.TrimSpace(cond.LastModified)
		}
		return res, nil
	}
	items, err := ParseFeed(resp.Body, resp.FinalURL)
	if err != nil {
		return res, fmt.Errorf("parse feed %q: %w", feedURL, err)
	}
	if maxItems > 0 && len(items) > maxItems {
		items = items[:maxItems]
	}
	res.Items = items
	return res, nil
}

// Get fetches an HTML article page returning body bytes, HTTP status code, and final resolved URL.
func (f *Fetcher) Get(ctx context.Context, targetURL string) ([]byte, int, string, error) {
	return f.getWithAccept(ctx, targetURL, AcceptHTML)
}

type httpResponse struct {
	Body         []byte
	StatusCode   int
	ContentType  string
	FinalURL     string
	ETag         string
	LastModified string
}

func (f *Fetcher) getWithAccept(ctx context.Context, targetURL, accept string) ([]byte, int, string, error) {
	resp, err := f.fetchResponse(ctx, targetURL, accept)
	return resp.Body, resp.StatusCode, resp.FinalURL, err
}

func (f *Fetcher) fetchResponse(ctx context.Context, targetURL, accept string) (httpResponse, error) {
	return f.fetchResponseWithHeaders(ctx, targetURL, accept, ConditionalHeaders{})
}

func isValidHeaderValidator(v string) bool {
	if v == "" {
		return false
	}
	for i := 0; i < len(v); i++ {
		b := v[i]
		if (b < 0x20 && b != '\t') || b == 0x7f {
			return false
		}
	}
	return true
}

func (f *Fetcher) fetchResponseWithHeaders(ctx context.Context, targetURL, accept string, cond ConditionalHeaders) (httpResponse, error) {
	if _, err := ValidateHTTPURL(targetURL); err != nil {
		return httpResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return httpResponse{}, err
	}
	if f.UserAgent != "" {
		req.Header.Set("User-Agent", f.UserAgent)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	sentConditional := false
	if etag := strings.TrimSpace(cond.ETag); isValidHeaderValidator(etag) {
		req.Header.Set("If-None-Match", etag)
		sentConditional = true
	}
	if lm := strings.TrimSpace(cond.LastModified); isValidHeaderValidator(lm) {
		req.Header.Set("If-Modified-Since", lm)
		sentConditional = true
	}

	resp, err := f.Client.Do(req)
	if err != nil {
		return httpResponse{}, err
	}
	defer resp.Body.Close()

	finalURL := targetURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}

	out := httpResponse{
		StatusCode:   resp.StatusCode,
		ContentType:  resp.Header.Get("Content-Type"),
		FinalURL:     finalURL,
		ETag:         strings.TrimSpace(resp.Header.Get("ETag")),
		LastModified: strings.TrimSpace(resp.Header.Get("Last-Modified")),
	}
	if resp.StatusCode == http.StatusNotModified {
		// Drain any tiny trailing bytes so keep-alive connections can be reused.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if !sentConditional {
			return out, fmt.Errorf("unexpected http 304 fetching %s without conditional headers", targetURL)
		}
		return out, nil
	}

	limit := f.MaxBytes
	if limit <= 0 {
		limit = 4 << 20
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	out.Body = data
	if err != nil {
		return out, err
	}
	if resp.StatusCode >= 400 {
		return out, fmt.Errorf("http %d fetching %s", resp.StatusCode, targetURL)
	}
	return out, nil
}

type parsedFeed struct {
	Kind    string
	Title   string
	Version string
	Items   []FeedItem
}

// ParseFeed auto-detects and parses JSON Feed 1.1, RSS 2.0, or Atom 1.0, resolving relative URLs against baseURL.
func ParseFeed(data []byte, baseURL string) ([]FeedItem, error) {
	pf, err := parseFeedWithMeta(data, baseURL)
	if err != nil {
		return nil, err
	}
	return pf.Items, nil
}

func parseFeedWithMeta(data []byte, baseURL string) (parsedFeed, error) {
	trimmed := bytes.TrimSpace(stripUTF8BOM(data))
	if len(trimmed) == 0 {
		return parsedFeed{}, fmt.Errorf("empty feed response")
	}
	var base *url.URL
	if baseURL != "" {
		base, _ = url.Parse(baseURL)
	}
	if trimmed[0] == '{' {
		return parseJSONFeedWithMeta(trimmed, base)
	}
	return parseXMLFeedWithMeta(trimmed, base)
}

func stripUTF8BOM(data []byte) []byte {
	return bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
}

// --- JSON Feed 1.1 ---

type jsonFeedDoc struct {
	Version string `json:"version"`
	Title   string `json:"title"`
	Items   []struct {
		URL           string `json:"url"`
		ExternalURL   string `json:"external_url"`
		Title         string `json:"title"`
		Summary       string `json:"summary"`
		ContentText   string `json:"content_text"`
		ContentHTML   string `json:"content_html"`
		DatePublished string `json:"date_published"`
		DateModified  string `json:"date_modified"`
		Authors       []struct {
			Name string `json:"name"`
		} `json:"authors"`
	} `json:"items"`
}

func parseJSONFeedWithMeta(data []byte, base *url.URL) (parsedFeed, error) {
	var doc jsonFeedDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return parsedFeed{}, err
	}
	out := make([]FeedItem, 0, len(doc.Items))
	for _, it := range doc.Items {
		rawLink := it.URL
		if rawLink == "" {
			rawLink = it.ExternalURL
		}
		link := resolveHTTPURL(base, rawLink)
		title := CleanWhitespace(html.UnescapeString(it.Title))
		if link == "" || title == "" {
			continue
		}
		content := strings.TrimSpace(it.ContentText)
		if content == "" {
			content = StripHTML(it.ContentHTML)
		} else {
			content = CleanWhitespace(StripEmbedBoilerplate(content))
		}
		excerpt := Truncate(StripEmbedBoilerplate(strings.TrimSpace(it.Summary)), 400)
		if excerpt == "" {
			excerpt = Truncate(content, 400)
		}
		author := ""
		if len(it.Authors) > 0 {
			author = it.Authors[0].Name
		}
		out = append(out, FeedItem{
			Title:       title,
			URL:         link,
			Author:      strings.TrimSpace(author),
			PublishedAt: parseFeedTime(it.DatePublished, it.DateModified),
			Excerpt:     excerpt,
			Content:     content,
		})
	}
	return parsedFeed{
		Kind:    "jsonfeed",
		Title:   CleanWhitespace(html.UnescapeString(doc.Title)),
		Version: strings.TrimSpace(doc.Version),
		Items:   out,
	}, nil
}

// --- Namespace-safe RSS 2.0 & Atom 1.0 XML Decoder ---

const (
	nsAtom    = "http://www.w3.org/2005/Atom"
	nsContent = "http://purl.org/rss/1.0/modules/content/"
	nsDC      = "http://purl.org/dc/elements/1.1/"
)

func parseXMLFeedWithMeta(data []byte, base *url.URL) (parsedFeed, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return parsedFeed{}, fmt.Errorf("no root XML element found")
		}
		if err != nil {
			return parsedFeed{}, err
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		local := strings.ToLower(se.Name.Local)
		switch {
		case local == "rss" || local == "rdf":
			title, items, err := decodeRSS(dec, base)
			if err != nil {
				return parsedFeed{}, err
			}
			return parsedFeed{Kind: "rss", Title: title, Items: items}, nil
		case local == "feed":
			title, items, err := decodeAtom(dec, base)
			if err != nil {
				return parsedFeed{}, err
			}
			return parsedFeed{Kind: "atom", Title: title, Items: items}, nil
		default:
			return parsedFeed{}, fmt.Errorf("unsupported XML root element <%s>", se.Name.Local)
		}
	}
}

func isRSSSpace(space string) bool {
	return space == "" || strings.Contains(space, "rss")
}

func decodeRSS(dec *xml.Decoder, base *url.URL) (string, []FeedItem, error) {
	var (
		feedTitle    string
		items        []FeedItem
		inChannel    bool
		channelDepth int
	)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return feedTitle, items, nil
		}
		if err != nil {
			return "", nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			switch {
			case !inChannel && local == "channel" && isRSSSpace(t.Name.Space):
				inChannel = true
				channelDepth = 1
			case local == "item" && isRSSSpace(t.Name.Space):
				it, err := decodeRSSItem(dec, base)
				if err != nil {
					return "", nil, err
				}
				if it.URL != "" && it.Title != "" {
					items = append(items, it)
				}
			case inChannel && channelDepth == 1 && feedTitle == "" && local == "title" && isRSSSpace(t.Name.Space):
				raw, err := readElementText(dec)
				if err != nil {
					return "", nil, err
				}
				feedTitle = CleanWhitespace(html.UnescapeString(raw))
			case inChannel:
				channelDepth++
			}
		case xml.EndElement:
			if inChannel {
				channelDepth--
				if channelDepth <= 0 {
					inChannel = false
					channelDepth = 0
				}
			}
		}
	}
}

func decodeRSSItem(dec *xml.Decoder, base *url.URL) (FeedItem, error) {
	var title, link, desc, encoded, author, creator, pubDate, dcDate string
	for {
		tok, err := dec.Token()
		if err != nil {
			return FeedItem{}, err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			if t.Name.Local == "item" {
				resolved := resolveHTTPURL(base, link)
				cleanTitle := CleanWhitespace(html.UnescapeString(title))
				cleanDesc := StripHTML(desc)
				cleanEnc := StripHTML(encoded)
				content := cleanEnc
				if len(content) < len(cleanDesc) {
					content = cleanDesc
				}
				excerpt := Truncate(cleanDesc, 400)
				if excerpt == "" {
					excerpt = Truncate(content, 400)
				}
				auth := strings.TrimSpace(creator)
				if auth == "" {
					auth = strings.TrimSpace(author)
				}
				return FeedItem{
					Title:       cleanTitle,
					URL:         resolved,
					Author:      auth,
					PublishedAt: parseFeedTime(pubDate, dcDate),
					Excerpt:     excerpt,
					Content:     content,
				}, nil
			}
		case xml.StartElement:
			space := t.Name.Space
			local := t.Name.Local
			switch {
			case local == "title" && space == "":
				if title == "" {
					title, _ = readElementText(dec)
				} else {
					_ = dec.Skip()
				}
			case local == "link" && space == "":
				if link == "" {
					link, _ = readElementText(dec)
				} else {
					_ = dec.Skip()
				}
			case local == "link" && space == nsAtom:
				// Do NOT clobber RSS <link>; use atom:link href only as fallback.
				if link == "" {
					var href, rel string
					for _, a := range t.Attr {
						if a.Name.Local == "href" {
							href = a.Value
						} else if a.Name.Local == "rel" {
							rel = a.Value
						}
					}
					if href != "" && (rel == "" || rel == "alternate") {
						link = href
					}
				}
				_ = dec.Skip()
			case local == "description" && space == "":
				if desc == "" {
					desc, _ = readElementText(dec)
				} else {
					_ = dec.Skip()
				}
			case local == "encoded" && (space == nsContent || space == "content"):
				encoded, _ = readElementText(dec)
			case local == "author" && space == "":
				author, _ = readElementText(dec)
			case local == "creator" && (space == nsDC || space == "dc"):
				creator, _ = readElementText(dec)
			case local == "pubDate" && space == "":
				pubDate, _ = readElementText(dec)
			case local == "date" && (space == nsDC || space == "dc"):
				dcDate, _ = readElementText(dec)
			default:
				_ = dec.Skip()
			}
		}
	}
}

func decodeAtom(dec *xml.Decoder, base *url.URL) (string, []FeedItem, error) {
	var (
		feedTitle string
		items     []FeedItem
		depth     = 1
	)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return feedTitle, items, nil
		}
		if err != nil {
			return "", nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			isAtom := t.Name.Space == "" || t.Name.Space == nsAtom
			switch {
			case t.Name.Local == "entry" && isAtom:
				it, err := decodeAtomEntry(dec, base)
				if err != nil {
					return "", nil, err
				}
				if it.URL != "" && it.Title != "" {
					items = append(items, it)
				}
			case depth == 1 && feedTitle == "" && t.Name.Local == "title" && isAtom:
				raw, err := readInnerTextOrHTML(dec)
				if err != nil {
					return "", nil, err
				}
				feedTitle = CleanWhitespace(html.UnescapeString(raw))
			default:
				depth++
			}
		case xml.EndElement:
			if depth > 1 {
				depth--
			}
		}
	}
}

func decodeAtomEntry(dec *xml.Decoder, base *url.URL) (FeedItem, error) {
	var title, altLink, anyLink, summary, content, published, updated, author string
	for {
		tok, err := dec.Token()
		if err != nil {
			return FeedItem{}, err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			if t.Name.Local == "entry" {
				rawLink := altLink
				if rawLink == "" {
					rawLink = anyLink
				}
				resolved := resolveHTTPURL(base, rawLink)
				cleanTitle := CleanWhitespace(html.UnescapeString(title))
				cleanSummary := StripHTML(summary)
				cleanContent := StripHTML(content)
				body := cleanContent
				if len(body) < len(cleanSummary) {
					body = cleanSummary
				}
				excerpt := Truncate(cleanSummary, 400)
				if excerpt == "" {
					excerpt = Truncate(body, 400)
				}
				return FeedItem{
					Title:       cleanTitle,
					URL:         resolved,
					Author:      strings.TrimSpace(author),
					PublishedAt: parseFeedTime(published, updated),
					Excerpt:     excerpt,
					Content:     body,
				}, nil
			}
		case xml.StartElement:
			if t.Name.Space != "" && t.Name.Space != nsAtom {
				_ = dec.Skip()
				continue
			}
			switch t.Name.Local {
			case "title":
				if title == "" {
					title, _ = readInnerTextOrHTML(dec)
				} else {
					_ = dec.Skip()
				}
			case "link":
				var href, rel string
				for _, a := range t.Attr {
					if a.Name.Local == "href" {
						href = a.Value
					} else if a.Name.Local == "rel" {
						rel = a.Value
					}
				}
				if href != "" {
					if rel == "" || rel == "alternate" {
						if altLink == "" {
							altLink = href
						}
					} else if anyLink == "" {
						anyLink = href
					}
				}
				_ = dec.Skip()
			case "summary":
				summary, _ = readInnerTextOrHTML(dec)
			case "content":
				content, _ = readInnerTextOrHTML(dec)
			case "published":
				published, _ = readElementText(dec)
			case "updated":
				updated, _ = readElementText(dec)
			case "author":
				author, _ = readAtomAuthor(dec)
			default:
				_ = dec.Skip()
			}
		}
	}
}

func readElementText(dec *xml.Decoder) (string, error) {
	var b strings.Builder
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return b.String(), err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		case xml.CharData:
			b.Write(t)
		}
	}
	return b.String(), nil
}

// readInnerTextOrHTML collects text across both plain/escaped HTML and nested XHTML elements.
func readInnerTextOrHTML(dec *xml.Decoder) (string, error) {
	var b strings.Builder
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return b.String(), err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			b.WriteByte(' ')
		case xml.EndElement:
			depth--
			b.WriteByte(' ')
		case xml.CharData:
			b.Write(t)
		}
	}
	return b.String(), nil
}

func readAtomAuthor(dec *xml.Decoder) (string, error) {
	var name string
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return name, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "name" {
				name, _ = readElementText(dec)
			} else {
				depth++
			}
		case xml.EndElement:
			depth--
		}
	}
	return name, nil
}

func resolveHTTPURL(base *url.URL, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if !u.IsAbs() {
		if base == nil {
			return ""
		}
		u = base.ResolveReference(u)
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Hostname() == "" {
		return ""
	}
	return u.String()
}

// --- HTML & Text Utilities ---

const (
	maxEmbedTagLen       = 2048
	maxEmbedPrefixWindow = 160
)

var (
	reMultiSpace     = regexp.MustCompile(`\s+`)
	reHorizSpace     = regexp.MustCompile(`[ \t\f\v]+`)
	reMultiNewline   = regexp.MustCompile(`\n{3,}`)
	reTrimLineSpaces = regexp.MustCompile(`[ \t]+\n|\n[ \t]+`)

	// Matches unambiguous multi-word publisher media-widget labels immediately preceding
	// an embed/form element (e.g., NPR's "Download Embed <iframe ...>", "Copy embed code: <iframe ...>").
	reTrailingMultiWordEmbedLabel = regexp.MustCompile(
		`(?i)(^|[\s.!?;:|•·—–)\]])((?:toggle\s+more\s+options\s+)?(?:download|share|listen)(?:\s*[|/•·-]\s*|\s+)embed(?:\s+code)?|copy\s+embed(?:\s+(?:code|url|snippet|html|player))?|toggle\s+more\s+options(?:\s+download)?(?:\s+embed)?)(?:\s*[:|•·-])?$`,
	)
	// Matches standalone "Embed" / "Embed code:" / "Embed this audio:" labels directly before
	// an embed tag only when preceded by start-of-string or a hard boundary so mid-sentence
	// prose ("a live embed ...", "view the embed code ...") stays intact.
	reTrailingBoundaryEmbedLabel = regexp.MustCompile(
		`(?i)(^|[\n.!?;:|•·—–)\]]\s*)(embed(?:\s+(?:code|url|snippet|html|player|this\s+(?:audio|video|player|clip|episode|story)))?(?:\s*[:|•·-])?)$`,
	)
	// Fallback for NPR-style "Download Embed" chrome left behind when the embed tag itself was already dropped.
	// Optional trailing "Transcript" is only stripped when followed by a separator or end-of-string
	// so sentences beginning with "Transcript of..." remain intact.
	reStandaloneDownloadEmbed = regexp.MustCompile(
		`(?i)(^|[\n.!?;:|•·—–)\]]\s*)((?:toggle\s+more\s+options\s+)?download(?:\s*[|/•·]\s*|\s+)embed(?:\s+code)?\b(?:\s*[:|•·-])?(?:\s+transcript(?:\s*[|•·—–-]|$))?)`,
	)
)

// StripHTML converts an HTML snippet into normalized plain text using golang.org/x/net/html.
// It skips non-prose embedded/form tags and strips literal or HTML-escaped embed boilerplate.
func StripHTML(s string) string {
	return CleanWhitespace(StripEmbedBoilerplate(stripHTMLRaw(s, 0)))
}

func stripHTMLRaw(s string, depth int) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	z := xhtml.NewTokenizer(strings.NewReader(s))
	var (
		b              strings.Builder
		skipStack      []string
		unclosedRawTag string
		unclosedRawBuf strings.Builder
	)
	for {
		tt := z.Next()
		switch tt {
		case xhtml.ErrorToken:
			if unclosedRawTag != "" && unclosedRawBuf.Len() > 0 && depth < 4 {
				// Unclosed rawtext tag (<iframe> / <textarea>) reached EOF without its
				// closing tag; recover any following prose/HTML so it is not swallowed.
				b.WriteByte(' ')
				b.WriteString(stripHTMLRaw(unclosedRawBuf.String(), depth+1))
			}
			return b.String()

		case xhtml.StartTagToken:
			tn, _ := z.TagName()
			tag := strings.ToLower(string(tn))
			// <option> only holds plain text in HTML, so any nested/following start tag
			// implicitly closes a top-of-stack <option> (prevents stray <option> from
			// swallowing subsequent prose).
			if len(skipStack) > 0 && skipStack[len(skipStack)-1] == "option" {
				skipStack = skipStack[:len(skipStack)-1]
			}
			if isIgnoredHTMLTag(tag) {
				if len(skipStack) == 0 && isEmbedWidgetTriggerTag(tag) {
					trimBuilderTrailingEmbedPrefix(&b)
				}
				if !isVoidHTMLTag(tag) {
					skipStack = append(skipStack, tag)
					if len(skipStack) == 1 && (tag == "iframe" || tag == "textarea") {
						unclosedRawTag = tag
						unclosedRawBuf.Reset()
					}
				}
			} else if len(skipStack) == 0 {
				b.WriteByte(' ')
			}

		case xhtml.SelfClosingTagToken:
			tn, _ := z.TagName()
			tag := strings.ToLower(string(tn))
			if len(skipStack) > 0 && skipStack[len(skipStack)-1] == "option" {
				skipStack = skipStack[:len(skipStack)-1]
			}
			if isIgnoredHTMLTag(tag) {
				if len(skipStack) == 0 && isEmbedWidgetTriggerTag(tag) {
					trimBuilderTrailingEmbedPrefix(&b)
				}
			} else if len(skipStack) == 0 {
				b.WriteByte(' ')
			}

		case xhtml.EndTagToken:
			tn, _ := z.TagName()
			tag := strings.ToLower(string(tn))
			if isIgnoredHTMLTag(tag) && len(skipStack) > 0 {
				for i := len(skipStack) - 1; i >= 0; i-- {
					if skipStack[i] == tag {
						if i == 0 && tag == unclosedRawTag {
							unclosedRawTag = ""
							unclosedRawBuf.Reset()
						}
						skipStack = skipStack[:i]
						break
					}
				}
			} else if len(skipStack) == 0 {
				b.WriteByte(' ')
			}

		case xhtml.TextToken:
			if len(skipStack) == 0 {
				b.Write(z.Text())
			} else if unclosedRawTag != "" && len(skipStack) == 1 && skipStack[0] == unclosedRawTag {
				unclosedRawBuf.Write(z.Raw())
			}
		}
	}
}

func isIgnoredHTMLTag(tag string) bool {
	switch tag {
	case "script", "style", "noscript", "svg", "template",
		"iframe", "object", "embed", "textarea",
		"audio", "video", "form", "input", "button", "select", "option":
		return true
	}
	return false
}

func isVoidHTMLTag(tag string) bool {
	switch tag {
	case "embed", "input", "source", "track", "img", "br", "hr", "meta", "link", "param", "wbr", "area", "base", "col":
		return true
	}
	return false
}

func isEmbedWidgetTriggerTag(tag string) bool {
	switch tag {
	case "iframe", "object", "embed", "textarea", "input", "audio", "video", "form":
		return true
	}
	return false
}

// StripEmbedBoilerplate removes literal or HTML-escaped embed markup
// (<iframe ...>...</iframe>, unclosed/truncated <iframe ...>, <embed ...>, <object ...>)
// and adjacent publisher media-widget chrome (such as NPR's "Download Embed <iframe ...>")
// from plain text while preserving paragraph breaks and legitimate prose.
func StripEmbedBoilerplate(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	// Quick ASCII/case-insensitive gate before scanning; avoids allocations on normal prose.
	hasCandidate := containsFoldASCII(s, "iframe") ||
		containsFoldASCII(s, "embed") ||
		containsFoldASCII(s, "object")
	if !hasCandidate {
		return trimmed
	}

	cleaned := s
	changed := false
	if strings.ContainsRune(cleaned, '&') {
		if next, ok := unescapeEmbedTags(cleaned); ok {
			cleaned = next
			changed = true
		}
	}
	if strings.ContainsRune(cleaned, '<') {
		if next, ok := stripLiteralEmbedTags(cleaned); ok {
			cleaned = next
			changed = true
		}
	}
	if next, ok := stripStandaloneDownloadEmbed(cleaned); ok {
		cleaned = next
		changed = true
	}
	if !changed {
		return trimmed
	}
	return normalizePreservingParagraphs(cleaned)
}

func containsFoldASCII(s, needle string) bool {
	n := len(needle)
	if n == 0 || len(s) < n {
		return false
	}
	firstLower := needle[0]
	firstUpper := firstLower - ('a' - 'A')
	for i := 0; i <= len(s)-n; i++ {
		c := s[i]
		if c != firstLower && c != firstUpper {
			continue
		}
		if strings.EqualFold(s[i:i+n], needle) {
			return true
		}
	}
	return false
}

func unescapeEmbedTags(s string) (string, bool) {
	var (
		b       strings.Builder
		changed bool
		last    int
	)
	i := 0
	for i < len(s) {
		if s[i] == '&' {
			if ltLen := matchEscapedLT(s, i); ltLen > 0 {
				if tagEnd, body, ok := scanEscapedEmbedTag(s, i+ltLen); ok {
					if !changed {
						b.Grow(len(s))
						changed = true
					}
					b.WriteString(s[last:i])
					b.WriteByte('<')
					b.WriteString(body)
					last = tagEnd
					i = tagEnd
					continue
				}
			}
		}
		i++
	}
	if !changed {
		return s, false
	}
	b.WriteString(s[last:])
	return b.String(), true
}

func matchEscapedLT(s string, i int) int {
	rest := s[i:]
	for _, pat := range []string{"&amp;lt;", "&lt;", "&#60;", "&#060;", "&#x3c;", "&#x03c;"} {
		if len(rest) >= len(pat) && strings.EqualFold(rest[:len(pat)], pat) {
			return len(pat)
		}
	}
	return 0
}

func matchEscapedGT(s string, i int) int {
	rest := s[i:]
	for _, pat := range []string{"&amp;gt;", "&gt;", "&#62;", "&#062;", "&#x3e;", "&#x03e;"} {
		if len(rest) >= len(pat) && strings.EqualFold(rest[:len(pat)], pat) {
			return len(pat)
		}
	}
	return 0
}

func scanEscapedEmbedTag(s string, start int) (end int, decoded string, ok bool) {
	j := start
	for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
		j++
	}
	closing := false
	if j < len(s) && s[j] == '/' {
		closing = true
		j++
	}
	tagName, afterName := matchEmbedTagName(s, j)
	if tagName == "" {
		return 0, "", false
	}
	// Verify tag boundary after tagName.
	if afterName < len(s) {
		ch := s[afterName]
		if ch != ' ' && ch != '\t' && ch != '\n' && ch != '\r' && ch != '/' && ch != '>' && matchEscapedGT(s, afterName) == 0 {
			return 0, "", false
		}
	}

	limit := len(s)
	if closing {
		if start+64 < limit {
			limit = start + 64
		}
	} else if start+maxEmbedTagLen < limit {
		limit = start + maxEmbedTagLen
	}

	k := afterName
	for k < limit {
		if gtLen := matchEscapedGT(s, k); gtLen > 0 {
			inner := unescapeTagBody(s[start:k])
			return k + gtLen, inner + ">", true
		}
		if s[k] == '>' {
			inner := unescapeTagBody(s[start:k])
			return k + 1, inner + ">", true
		}
		if closing {
			if s[k] != ' ' && s[k] != '\t' {
				return 0, "", false
			}
			k++
			continue
		}
		if s[k] == '<' || (s[k] == '&' && matchEscapedLT(s, k) > 0) {
			// Another tag started before this escaped tag closed (truncated tag).
			inner := unescapeTagBody(s[start:k])
			return k, inner, true
		}
		if s[k] == '\n' && k+1 < limit && s[k+1] == '\n' {
			// Stop truncated escaped tag before a paragraph break so subsequent paragraphs are untouched.
			inner := unescapeTagBody(s[start:k])
			return k, inner, true
		}
		k++
	}
	if closing {
		return 0, "", false
	}
	// Truncated escaped embed opening tag reaching limit/EOF without closing '>'.
	return limit, unescapeTagBody(s[start:limit]), true
}

func unescapeTagBody(raw string) string {
	// Unescape up to twice to cover double-escaped XML/HTML attributes (&amp;quot; -> &quot; -> ").
	out := html.UnescapeString(raw)
	if strings.ContainsRune(out, '&') {
		out = html.UnescapeString(out)
	}
	return out
}

func matchEmbedTagName(s string, i int) (name string, next int) {
	rest := s[i:]
	for _, candidate := range []string{"iframe", "object", "embed"} {
		if len(rest) >= len(candidate) && strings.EqualFold(rest[:len(candidate)], candidate) {
			return candidate, i + len(candidate)
		}
	}
	return "", i
}

type embedTagToken struct {
	start         int
	end           int
	name          string
	isClose       bool
	selfClosing   bool
	closedBracket bool
}

func parseEmbedTagAt(s string, i int) (embedTagToken, bool) {
	if i >= len(s) || s[i] != '<' {
		return embedTagToken{}, false
	}
	j := i + 1
	for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
		j++
	}
	isClose := false
	if j < len(s) && s[j] == '/' {
		isClose = true
		j++
	}
	name, afterName := matchEmbedTagName(s, j)
	if name == "" {
		return embedTagToken{}, false
	}
	if afterName < len(s) {
		ch := s[afterName]
		if ch != ' ' && ch != '\t' && ch != '\n' && ch != '\r' && ch != '/' && ch != '>' {
			return embedTagToken{}, false
		}
	}
	if isClose {
		k := afterName
		for k < len(s) && (s[k] == ' ' || s[k] == '\t') {
			k++
		}
		if k < len(s) && s[k] == '>' {
			return embedTagToken{
				start:         i,
				end:           k + 1,
				name:          name,
				isClose:       true,
				closedBracket: true,
			}, true
		}
		return embedTagToken{}, false
	}
	tagEnd, selfClosing, closedBracket := findTagEnd(s, afterName)
	return embedTagToken{
		start:         i,
		end:           tagEnd,
		name:          name,
		selfClosing:   selfClosing,
		closedBracket: closedBracket,
	}, true
}

func findTagEnd(s string, start int) (end int, selfClosing bool, found bool) {
	limit := len(s)
	if start+maxEmbedTagLen < limit {
		limit = start + maxEmbedTagLen
	}
	var quote byte
	firstGTInQuote := -1
	scanEnd := limit
	for i := start; i < limit; i++ {
		c := s[i]
		if c == '\n' && i+1 < limit && s[i+1] == '\n' {
			scanEnd = i
			break
		}
		if quote != 0 {
			if c == quote && (i+1 == limit || isSpaceByte(s[i+1]) || s[i+1] == '>' || s[i+1] == '/') {
				quote = 0
			} else if c == '>' && firstGTInQuote < 0 {
				firstGTInQuote = i
			}
			continue
		}
		if (c == '"' || c == '\'') && isAttrQuoteStart(s, start, i) {
			quote = c
			continue
		}
		if c == '>' {
			return i + 1, isSelfClosingBefore(s, start, i), true
		}
	}
	// Fallback if an attribute had an unmatched quote: stop at the first '>' seen inside
	// the unclosed quote so following prose is never swallowed.
	if firstGTInQuote >= 0 {
		return firstGTInQuote + 1, isSelfClosingBefore(s, start, firstGTInQuote), true
	}
	// Truncated embed tag with no closing '>': stop at paragraph break, maxEmbedTagLen, or EOF.
	return scanEnd, false, false
}

func isAttrQuoteStart(s string, start, idx int) bool {
	for i := idx - 1; i >= start; i-- {
		if s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' {
			continue
		}
		return s[i] == '='
	}
	return false
}

func isSelfClosingBefore(s string, start, gtIdx int) bool {
	for i := gtIdx - 1; i >= start; i-- {
		if s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' {
			continue
		}
		return s[i] == '/'
	}
	return false
}

func stripLiteralEmbedTags(s string) (string, bool) {
	// Pass 1 (O(N)): collect all literal embed tags in a single scan.
	var tags []embedTagToken
	for i := 0; i < len(s); i++ {
		if s[i] != '<' {
			continue
		}
		tok, ok := parseEmbedTagAt(s, i)
		if !ok {
			continue
		}
		tags = append(tags, tok)
		if tok.end > i {
			i = tok.end - 1
		}
	}
	if len(tags) == 0 {
		return s, false
	}

	// Pass 2 (O(len(tags))): match balanced open/close pairs for iframe and object via stacks.
	matchEnd := make([]int, len(tags))
	var iframeStack, objectStack []int
	for idx, tok := range tags {
		if tok.name != "iframe" && tok.name != "object" {
			continue
		}
		var stack *[]int
		if tok.name == "iframe" {
			stack = &iframeStack
		} else {
			stack = &objectStack
		}
		if tok.isClose {
			if n := len(*stack); n > 0 {
				openIdx := (*stack)[n-1]
				*stack = (*stack)[:n-1]
				matchEnd[openIdx] = tok.end
			}
		} else if !tok.selfClosing && tok.closedBracket {
			*stack = append(*stack, idx)
		}
	}

	// Pass 3 (O(N)): emit text outside matched embed spans and unmatched/void embed tags.
	var out strings.Builder
	out.Grow(len(s))
	pos := 0
	for idx, tok := range tags {
		if tok.start < pos {
			continue
		}
		out.WriteString(s[pos:tok.start])
		trimBuilderTrailingEmbedPrefix(&out)

		nextPos := tok.end
		if matchEnd[idx] > nextPos {
			nextPos = matchEnd[idx]
		}
		// Avoid gluing words on either side of a removed embed tag.
		if out.Len() > 0 && nextPos < len(s) {
			prev := out.String()[out.Len()-1]
			next := s[nextPos]
			if !isSpaceByte(prev) && !isSpaceByte(next) && !isPunctJoinByte(next) {
				out.WriteByte(' ')
			}
		}
		pos = nextPos
	}
	out.WriteString(s[pos:])
	return out.String(), true
}

func trimBuilderTrailingEmbedPrefix(b *strings.Builder) {
	if b.Len() == 0 {
		return
	}
	cur := b.String()
	start := 0
	if len(cur) > maxEmbedPrefixWindow {
		start = len(cur) - maxEmbedPrefixWindow
		for start < len(cur) && (cur[start]&0xC0) == 0x80 {
			start++
		}
	}
	tail := cur[start:]
	trimmedTail := trimTrailingEmbedPrefix(tail, start > 0)
	if len(trimmedTail) != len(tail) {
		keep := cur[:start+len(trimmedTail)]
		b.Reset()
		b.WriteString(keep)
	}
}

func trimTrailingEmbedPrefix(s string, hasLeadingContext bool) string {
	cur := s
	for iter := 0; iter < 3; iter++ {
		noTrailWS := strings.TrimRight(cur, " \t\n\r\f\v")
		if noTrailWS == "" {
			return cur
		}
		if idx := reTrailingMultiWordEmbedLabel.FindStringSubmatchIndex(noTrailWS); idx != nil {
			if !(hasLeadingContext && idx[2] == 0 && idx[3] == 0) {
				cur = noTrailWS[:idx[4]]
				continue
			}
		}
		if idx := reTrailingBoundaryEmbedLabel.FindStringSubmatchIndex(noTrailWS); idx != nil {
			if !(hasLeadingContext && idx[2] == 0 && idx[3] == 0) {
				cur = noTrailWS[:idx[4]]
				continue
			}
		}
		break
	}
	return cur
}

func stripStandaloneDownloadEmbed(s string) (string, bool) {
	if !containsFoldASCII(s, "download") {
		return s, false
	}
	if !reStandaloneDownloadEmbed.MatchString(s) {
		return s, false
	}
	return reStandaloneDownloadEmbed.ReplaceAllString(s, "${1}"), true
}

func normalizePreservingParagraphs(s string) string {
	if !strings.ContainsRune(s, '\n') {
		return CleanWhitespace(s)
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = reHorizSpace.ReplaceAllString(s, " ")
	s = reTrimLineSpaces.ReplaceAllString(s, "\n")
	s = reMultiNewline.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f' || b == '\v'
}

func isPunctJoinByte(b byte) bool {
	switch b {
	case '.', ',', ';', ':', '!', '?', ')', ']', '"', '\'':
		return true
	}
	return false
}

func CleanWhitespace(s string) string {
	return strings.TrimSpace(reMultiSpace.ReplaceAllString(s, " "))
}

func Truncate(s string, maxChars int) string {
	s = CleanWhitespace(s)
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	cut := string(runes[:maxChars])
	if idx := strings.LastIndex(cut, " "); idx > maxChars/2 {
		cut = cut[:idx]
	}
	return strings.TrimRight(cut, ",.;:- ") + "…"
}

// CanonicalizeURL normalizes a URL strictly for deduplication (scheme, www., default ports, tracking params).
func CanonicalizeURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return strings.TrimSpace(raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "http" {
		scheme = "https"
	}
	u.Scheme = scheme

	host := strings.ToLower(u.Hostname())
	host = strings.TrimSuffix(host, ".")
	host = strings.TrimPrefix(host, "www.")
	port := u.Port()
	if port != "" && port != "80" && port != "443" {
		u.Host = net.JoinHostPort(host, port)
	} else {
		u.Host = host
	}
	u.Fragment = ""

	q := u.Query()
	for key := range q {
		lk := strings.ToLower(key)
		if isTrackingParam(lk) || lk == "ref" || lk == "ref_src" || lk == "ocid" || lk == "cmpid" {
			q.Del(key)
		}
	}
	u.RawQuery = q.Encode()
	u.Path = strings.TrimRight(u.Path, "/")
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String()
}

// SanitizeOutboundURL preserves scheme, www., and semantic query params while stripping tracking params.
func SanitizeOutboundURL(raw string) string {
	u, err := ValidateHTTPURL(raw)
	if err != nil {
		return ""
	}
	q := u.Query()
	for key := range q {
		if isTrackingParam(strings.ToLower(key)) {
			q.Del(key)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func isTrackingParam(lk string) bool {
	return strings.HasPrefix(lk, "utm_") ||
		lk == "fbclid" || lk == "gclid" || lk == "mc_cid" || lk == "mc_eid"
}

// ContentHash produces a deterministic fingerprint for deduplication checks.
func ContentHash(title, text string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(strings.ToLower(CleanWhitespace(title))))
	_, _ = h.Write([]byte("\n"))
	_, _ = h.Write([]byte(strings.ToLower(Truncate(text, 500))))
	return hex.EncodeToString(h.Sum(nil))[:24]
}

var timeLayouts = []string{
	time.RFC3339,
	time.RFC3339Nano,
	time.RFC1123Z,
	time.RFC1123,
	time.RFC822Z,
	time.RFC822,
	"Mon, 2 Jan 2006 15:04:05 -0700",
	"Mon, 2 Jan 2006 15:04:05 MST",
	"2006-01-02T15:04:05-0700",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05",
	"2006-01-02",
}

// parseFeedTime returns the first valid UTC timestamp, or zero time.Time{} if missing/unparseable.
func parseFeedTime(candidates ...string) time.Time {
	for _, raw := range candidates {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		for _, layout := range timeLayouts {
			if t, err := time.Parse(layout, raw); err == nil {
				return t.UTC()
			}
		}
	}
	return time.Time{}
}
