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
		}
		excerpt := Truncate(strings.TrimSpace(it.Summary), 400)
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

var reMultiSpace = regexp.MustCompile(`\s+`)

// StripHTML converts an HTML snippet into normalized plain text using golang.org/x/net/html.
func StripHTML(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	z := xhtml.NewTokenizer(strings.NewReader(s))
	var b strings.Builder
	skipDepth := 0
	for {
		tt := z.Next()
		switch tt {
		case xhtml.ErrorToken:
			return CleanWhitespace(b.String())
		case xhtml.StartTagToken:
			tn, _ := z.TagName()
			tag := strings.ToLower(string(tn))
			if isIgnoredHTMLTag(tag) {
				skipDepth++
			} else if skipDepth == 0 {
				b.WriteByte(' ')
			}
		case xhtml.EndTagToken:
			tn, _ := z.TagName()
			tag := strings.ToLower(string(tn))
			if isIgnoredHTMLTag(tag) && skipDepth > 0 {
				skipDepth--
			} else if skipDepth == 0 {
				b.WriteByte(' ')
			}
		case xhtml.TextToken:
			if skipDepth == 0 {
				b.Write(z.Text())
			}
		}
	}
}

func isIgnoredHTMLTag(tag string) bool {
	switch tag {
	case "script", "style", "noscript", "svg", "template":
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
