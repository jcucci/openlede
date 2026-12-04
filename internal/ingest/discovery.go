package ingest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime"
	"net/url"
	"strings"
	"time"

	xhtml "golang.org/x/net/html"
)

// ErrNoFeedFound is returned when a URL neither serves a valid feed nor advertises a working feed link.
var ErrNoFeedFound = errors.New("no RSS, Atom, or JSON feed found at URL")

const (
	maxDiscoveryCandidates   = 5
	defaultDiscoveryDeadline = 25 * time.Second
)

// FeedLink represents an alternate feed link extracted from an HTML document.
type FeedLink struct {
	URL   string
	Title string
	Type  string // normalized MIME media type (e.g. "application/rss+xml")
	Kind  string // "rss", "atom", or "jsonfeed"
}

// DiscoveredFeed describes a feed resolved directly or auto-discovered from an HTML page.
type DiscoveredFeed struct {
	URL        string
	Title      string
	Kind       string // "rss", "atom", "jsonfeed", or "auto"
	Discovered bool   // true if auto-discovered via HTML <link rel="alternate">
}

// DiscoverFeed fetches rawURL using the SSRF-safe Fetcher. If rawURL already serves a valid
// RSS, Atom, or JSON Feed, it returns that feed directly. If rawURL serves HTML, it inspects
// <link rel="alternate" type="application/rss+xml|application/atom+xml|application/feed+json">
// and validates discovered candidate URLs through the same SSRF-safe Fetcher.
func (f *Fetcher) DiscoverFeed(ctx context.Context, rawURL string) (DiscoveredFeed, error) {
	if _, err := ValidateHTTPURL(rawURL); err != nil {
		return DiscoveredFeed{}, err
	}

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultDiscoveryDeadline)
		defer cancel()
	}

	resp, err := f.fetchResponse(ctx, rawURL, AcceptDiscover)
	if err != nil {
		return DiscoveredFeed{}, err
	}

	if kind, title, ok := detectFeed(resp.Body, resp.FinalURL); ok {
		return DiscoveredFeed{
			URL:        resp.FinalURL,
			Title:      title,
			Kind:       kind,
			Discovered: false,
		}, nil
	}

	links, pageTitle := ExtractFeedLinks(resp.Body, resp.FinalURL)
	if len(links) == 0 {
		return DiscoveredFeed{}, fmt.Errorf("%w: %s", ErrNoFeedFound, resp.FinalURL)
	}

	attempts := len(links)
	if attempts > maxDiscoveryCandidates {
		attempts = maxDiscoveryCandidates
	}

	var blockedErr error
	var lastErr error
	for _, cand := range links[:attempts] {
		if ctx.Err() != nil {
			return DiscoveredFeed{}, ctx.Err()
		}
		if cand.URL == resp.FinalURL {
			continue
		}
		candResp, err := f.fetchResponse(ctx, cand.URL, AcceptFeed)
		if err != nil {
			if ctx.Err() != nil {
				return DiscoveredFeed{}, ctx.Err()
			}
			if errors.Is(err, ErrBlockedAddress) {
				if blockedErr == nil {
					blockedErr = err
				}
			} else if lastErr == nil {
				lastErr = err
			}
			continue
		}

		kind, feedTitle, ok := detectFeed(candResp.Body, candResp.FinalURL)
		if !ok {
			if lastErr == nil {
				lastErr = fmt.Errorf("candidate %s did not return a valid feed", candResp.FinalURL)
			}
			continue
		}

		if kind == "" || kind == "auto" {
			kind = cand.Kind
		}
		title := feedTitle
		if title == "" {
			title = cand.Title
		}
		if title == "" {
			title = pageTitle
		}
		return DiscoveredFeed{
			URL:        candResp.FinalURL,
			Title:      title,
			Kind:       kind,
			Discovered: true,
		}, nil
	}

	if blockedErr != nil {
		return DiscoveredFeed{}, fmt.Errorf("discovered feed URL blocked: %w", blockedErr)
	}
	if lastErr != nil {
		return DiscoveredFeed{}, fmt.Errorf("%w (%v)", ErrNoFeedFound, lastErr)
	}
	return DiscoveredFeed{}, fmt.Errorf("%w: %s", ErrNoFeedFound, resp.FinalURL)
}

// ExtractFeedLinks parses an HTML document with golang.org/x/net/html and returns all unique
// HTTP/HTTPS alternate feed links in document order alongside the document <title>.
func ExtractFeedLinks(htmlBody []byte, baseURL string) ([]FeedLink, string) {
	var base *url.URL
	if baseURL != "" {
		base, _ = url.Parse(baseURL)
	}
	effectiveBase := base

	z := xhtml.NewTokenizer(bytes.NewReader(stripUTF8BOM(htmlBody)))
	var (
		links     []FeedLink
		seenURL   = make(map[string]struct{})
		pageTitle string
		inTitle   bool
		titleBuf  strings.Builder
		skipDepth int
		baseSet   bool
	)

	for {
		tt := z.Next()
		switch tt {
		case xhtml.ErrorToken:
			return links, pageTitle

		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			tn, hasAttr := z.TagName()
			tag := strings.ToLower(string(tn))

			if isIgnoredHTMLTag(tag) {
				if tt == xhtml.StartTagToken {
					skipDepth++
				}
				continue
			}
			if skipDepth > 0 {
				continue
			}

			switch tag {
			case "title":
				if tt == xhtml.StartTagToken && pageTitle == "" {
					inTitle = true
					titleBuf.Reset()
				}
			case "base":
				if !baseSet && hasAttr {
					attrs := readTagAttrs(z)
					if href := attrs["href"]; href != "" {
						if resolved := resolveHTTPURL(base, href); resolved != "" {
							if u, err := url.Parse(resolved); err == nil {
								effectiveBase = u
								baseSet = true
							}
						}
					}
				}
			case "link":
				if !hasAttr {
					continue
				}
				attrs := readTagAttrs(z)
				if !hasRelToken(attrs["rel"], "alternate") {
					continue
				}
				mediaType, kind, ok := feedTypeToKind(attrs["type"])
				if !ok {
					continue
				}
				resolved := resolveHTTPURL(effectiveBase, attrs["href"])
				if resolved == "" {
					continue
				}
				if _, dup := seenURL[resolved]; dup {
					continue
				}
				seenURL[resolved] = struct{}{}
				links = append(links, FeedLink{
					URL:   resolved,
					Title: CleanWhitespace(attrs["title"]),
					Type:  mediaType,
					Kind:  kind,
				})
			}

		case xhtml.EndTagToken:
			tn, _ := z.TagName()
			tag := strings.ToLower(string(tn))
			if isIgnoredHTMLTag(tag) && skipDepth > 0 {
				skipDepth--
				continue
			}
			if tag == "title" && inTitle {
				inTitle = false
				if pageTitle == "" {
					pageTitle = CleanWhitespace(titleBuf.String())
				}
			}

		case xhtml.TextToken:
			if inTitle && skipDepth == 0 {
				titleBuf.Write(z.Text())
			}
		}
	}
}

func readTagAttrs(z *xhtml.Tokenizer) map[string]string {
	attrs := make(map[string]string)
	for {
		k, v, more := z.TagAttr()
		key := strings.ToLower(string(k))
		if key != "" {
			if _, exists := attrs[key]; !exists {
				attrs[key] = string(v)
			}
		}
		if !more {
			break
		}
	}
	return attrs
}

func hasRelToken(rel, target string) bool {
	for _, tok := range strings.Fields(strings.ToLower(rel)) {
		if tok == target {
			return true
		}
	}
	return false
}

func feedTypeToKind(rawType string) (mediaType string, kind string, ok bool) {
	rawType = strings.TrimSpace(rawType)
	if rawType == "" {
		return "", "", false
	}
	mt, _, err := mime.ParseMediaType(rawType)
	if err != nil {
		// Fall back to stripping optional parameters manually if malformed params exist.
		mt = strings.ToLower(strings.TrimSpace(strings.SplitN(rawType, ";", 2)[0]))
	}
	switch mt {
	case "application/rss+xml":
		return mt, "rss", true
	case "application/atom+xml":
		return mt, "atom", true
	case "application/feed+json":
		return mt, "jsonfeed", true
	default:
		return "", "", false
	}
}

// detectFeed validates whether data is an RSS 2.0/RDF, Atom 1.0, or JSON Feed 1.0/1.1 document
// in a single parse pass and returns its kind and top-level feed title.
func detectFeed(data []byte, baseURL string) (kind string, title string, ok bool) {
	pf, err := parseFeedWithMeta(data, baseURL)
	if err != nil {
		return "", "", false
	}
	if pf.Kind == "jsonfeed" && !strings.Contains(strings.ToLower(pf.Version), "jsonfeed.org") {
		return "", "", false
	}
	return pf.Kind, pf.Title, true
}
