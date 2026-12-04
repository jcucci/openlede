package ingest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestExtractFeedLinksParsingAndResolution(t *testing.T) {
	doc := []byte(`<!doctype html>
<html>
<head>
  <title>News &amp; Views</title>
  <base href="https://news.example.org/blog/">
  <link rel="stylesheet" href="/style.css">
  <link rel="alternate" hreflang="fr" href="/fr/">
  <link rel="alternate" type="application/rss+xml; charset=utf-8" title="Main &amp; Breaking RSS" href="rss.xml?format=full&amp;lang=en">
  <link rel="ALTERNATE nofollow" type="application/atom+xml" title="Atom Feed" href="/feeds/atom.xml">
  <link rel="alternate" type="application/feed+json" href="https://cdn.example.org/feed.json">
  <link rel="alternate" type="application/rss+xml" href="rss.xml?format=full&amp;lang=en">
  <link rel="alternate" type="application/rss+xml" href="javascript:alert(1)">
  <link rel="alternate" type="application/rss+xml" href="file:///etc/passwd">
</head>
<body>
  <script><link rel="alternate" type="application/rss+xml" href="/ignored.xml"></script>
</body>
</html>`)

	links, title := ExtractFeedLinks(doc, "https://example.org/")
	if title != "News & Views" {
		t.Errorf("page title = %q, want %q", title, "News & Views")
	}
	if len(links) != 3 {
		t.Fatalf("expected 3 unique valid HTTP(S) feed links, got %d: %+v", len(links), links)
	}

	want := []FeedLink{
		{
			URL:   "https://news.example.org/blog/rss.xml?format=full&lang=en",
			Title: "Main & Breaking RSS",
			Type:  "application/rss+xml",
			Kind:  "rss",
		},
		{
			URL:   "https://news.example.org/feeds/atom.xml",
			Title: "Atom Feed",
			Type:  "application/atom+xml",
			Kind:  "atom",
		},
		{
			URL:   "https://cdn.example.org/feed.json",
			Title: "",
			Type:  "application/feed+json",
			Kind:  "jsonfeed",
		},
	}
	for i, w := range want {
		if links[i] != w {
			t.Errorf("links[%d] = %+v, want %+v", i, links[i], w)
		}
	}
}

func TestDiscoverFeedFormatsAndFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/site-rss":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<!doctype html><html><head>
				<title>Example Daily</title>
				<link rel="alternate" type="application/rss+xml" title="Example RSS" href="/feeds/main.xml">
			</head><body>Welcome</body></html>`)
		case "/feeds/main.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprint(w, "\xef\xbb\xbf"+`<?xml version="1.0"?><rss version="2.0"><channel><image><title>Logo Title Must Be Ignored</title></image><title>Example Daily RSS</title>
				<item><title>Story 1</title><link>https://example.org/1</link></item>
			</channel></rss>`)
		case "/feeds/rdf.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprint(w, `<?xml version="1.0"?><rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns="http://purl.org/rss/1.0/"><channel><title>Example RDF 1.0</title></channel><item><title>RDF Story</title><link>https://example.org/rdf1</link></item></rdf:RDF>`)
		case "/site-atom":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><head><link rel="alternate" type="application/atom+xml" href="/feeds/atom.xml"></head></html>`)
		case "/feeds/atom.xml":
			w.Header().Set("Content-Type", "application/atom+xml")
			fmt.Fprint(w, `<?xml version="1.0"?><feed xmlns="http://www.w3.org/2005/Atom"><title>Example Atom</title>
				<entry><title>Atom Post</title><link href="https://example.org/a1"/></entry>
			</feed>`)
		case "/site-json":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><head><link rel="alternate" type="application/feed+json" href="/feeds/feed.json"></head></html>`)
		case "/feeds/feed.json":
			w.Header().Set("Content-Type", "application/feed+json")
			fmt.Fprint(w, `{"version":"https://jsonfeed.org/version/1.1","title":"Example JSON Feed","items":[{"url":"https://example.org/j1","title":"JSON Story"}]}`)
		case "/site-fallback":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><head>
				<link rel="alternate" type="application/rss+xml" href="/missing.xml">
				<link rel="alternate" type="application/atom+xml" href="/feeds/atom.xml">
			</head></html>`)
		case "/site-no-feed":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><head><title>Plain Page</title></head><body>No feed here.</body></html>`)
		case "/non-feed-json":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"status":"ok","items":[{"id":1}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	f := NewFetcher("TestAgent", 5*time.Second)
	f.AllowPrivateNetworks = true
	ctx := context.Background()

	// 1. Direct RSS URL returns Discovered=false.
	direct, err := f.DiscoverFeed(ctx, srv.URL+"/feeds/main.xml")
	if err != nil {
		t.Fatalf("DiscoverFeed(direct RSS): %v", err)
	}
	if direct.Discovered || direct.URL != srv.URL+"/feeds/main.xml" || direct.Kind != "rss" || direct.Title != "Example Daily RSS" {
		t.Errorf("unexpected direct RSS discovery: %+v", direct)
	}

	// 2. HTML homepage auto-discovers RSS feed.
	rssRes, err := f.DiscoverFeed(ctx, srv.URL+"/site-rss")
	if err != nil {
		t.Fatalf("DiscoverFeed(site-rss): %v", err)
	}
	if !rssRes.Discovered || rssRes.URL != srv.URL+"/feeds/main.xml" || rssRes.Kind != "rss" || rssRes.Title != "Example Daily RSS" {
		t.Errorf("unexpected RSS discovery: %+v", rssRes)
	}

	// 3. HTML homepage auto-discovers Atom feed.
	atomRes, err := f.DiscoverFeed(ctx, srv.URL+"/site-atom")
	if err != nil {
		t.Fatalf("DiscoverFeed(site-atom): %v", err)
	}
	if !atomRes.Discovered || atomRes.URL != srv.URL+"/feeds/atom.xml" || atomRes.Kind != "atom" || atomRes.Title != "Example Atom" {
		t.Errorf("unexpected Atom discovery: %+v", atomRes)
	}

	// 4. HTML homepage auto-discovers JSON Feed.
	jsonRes, err := f.DiscoverFeed(ctx, srv.URL+"/site-json")
	if err != nil {
		t.Fatalf("DiscoverFeed(site-json): %v", err)
	}
	if !jsonRes.Discovered || jsonRes.URL != srv.URL+"/feeds/feed.json" || jsonRes.Kind != "jsonfeed" || jsonRes.Title != "Example JSON Feed" {
		t.Errorf("unexpected JSON Feed discovery: %+v", jsonRes)
	}

	// 5. Fallback to second link when first candidate 404s.
	fbRes, err := f.DiscoverFeed(ctx, srv.URL+"/site-fallback")
	if err != nil {
		t.Fatalf("DiscoverFeed(site-fallback): %v", err)
	}
	if !fbRes.Discovered || fbRes.URL != srv.URL+"/feeds/atom.xml" {
		t.Errorf("unexpected fallback discovery: %+v", fbRes)
	}

	// 6. Plain HTML without feed links returns ErrNoFeedFound.
	if _, err := f.DiscoverFeed(ctx, srv.URL+"/site-no-feed"); !errors.Is(err, ErrNoFeedFound) {
		t.Errorf("expected ErrNoFeedFound for plain HTML, got %v", err)
	}

	// 7. Arbitrary JSON object with items array but no JSON Feed version is not treated as a feed.
	if _, err := f.DiscoverFeed(ctx, srv.URL+"/non-feed-json"); !errors.Is(err, ErrNoFeedFound) {
		t.Errorf("expected ErrNoFeedFound for non-feed JSON, got %v", err)
	}

	// 8. RSS 1.0 RDF feed extracts namespaced channel <title> cleanly.
	rdfRes, err := f.DiscoverFeed(ctx, srv.URL+"/feeds/rdf.xml")
	if err != nil {
		t.Fatalf("DiscoverFeed(rdf.xml): %v", err)
	}
	if rdfRes.Kind != "rss" || rdfRes.Title != "Example RDF 1.0" {
		t.Errorf("unexpected RDF discovery: %+v", rdfRes)
	}
}

func TestDiscoverFeedRespectsContextDeadline(t *testing.T) {
	var secondCandHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><head>
				<link rel="alternate" type="application/rss+xml" href="/slow.xml">
				<link rel="alternate" type="application/atom+xml" href="/second.xml">
			</head></html>`)
		case "/slow.xml":
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		case "/second.xml":
			secondCandHits.Add(1)
			fmt.Fprint(w, `<?xml version="1.0"?><feed xmlns="http://www.w3.org/2005/Atom"><title>Second</title></feed>`)
		}
	}))
	defer srv.Close()

	f := NewFetcher("TestAgent", 5*time.Second)
	f.AllowPrivateNetworks = true
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err := f.DiscoverFeed(ctx, srv.URL+"/")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if secondCandHits.Load() != 0 {
		t.Errorf("expected discovery to stop immediately on deadline, but second candidate got %d hits", secondCandHits.Load())
	}
}

func TestDiscoverFeedSSRFProtectionOnInitialAndDiscoveredURLs(t *testing.T) {
	var internalHits atomic.Int32
	internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHits.Add(1)
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Internal Secret</title></channel></rss>`)
	}))
	defer internalSrv.Close()

	ctx := context.Background()

	// 1. Direct loopback URL is blocked when AllowPrivateNetworks=false (default).
	strictFetcher := NewFetcher("TestAgent", 5*time.Second)
	if _, err := strictFetcher.DiscoverFeed(ctx, internalSrv.URL); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("expected ErrBlockedAddress on direct loopback URL, got %v", err)
	}
	if internalHits.Load() != 0 {
		t.Fatalf("internal server should receive 0 requests, got %d", internalHits.Load())
	}

	// 2. Public HTML page advertising a loopback feed URL or redirecting to loopback is blocked
	//    by the real SSRF-enforcing Transport DialContext Control hook.
	f := NewFetcher("TestAgent", 5*time.Second)
	origTransport := f.Client.Transport
	f.Client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "public.example" {
			switch req.URL.Path {
			case "/direct-ssrf":
				body := fmt.Sprintf(`<html><head><link rel="alternate" type="application/rss+xml" href="%s/secret.xml"></head></html>`, internalSrv.URL)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/html"}},
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    req,
				}, nil
			case "/redirect-ssrf":
				body := `<html><head><link rel="alternate" type="application/rss+xml" href="/hop"></head></html>`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/html"}},
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    req,
				}, nil
			case "/hop":
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {internalSrv.URL + "/secret.xml"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			case "/file-redirect":
				body := `<html><head><link rel="alternate" type="application/rss+xml" href="/hop-file"></head></html>`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/html"}},
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    req,
				}, nil
			case "/hop-file":
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {"file:///etc/passwd"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			}
		}
		// Delegate all non-mocked destinations (including 127.0.0.1!) to the real SSRF transport.
		return origTransport.RoundTrip(req)
	})

	if _, err := f.DiscoverFeed(ctx, "https://public.example/direct-ssrf"); !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("expected ErrBlockedAddress for discovered loopback feed URL, got %v", err)
	}
	if _, err := f.DiscoverFeed(ctx, "https://public.example/redirect-ssrf"); !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("expected ErrBlockedAddress for discovered feed redirecting to loopback, got %v", err)
	}
	if _, err := f.DiscoverFeed(ctx, "https://public.example/file-redirect"); err == nil {
		t.Errorf("expected error for discovered feed redirecting to file://")
	}
	if internalHits.Load() != 0 {
		t.Errorf("internal server must never be contacted via auto-discovery, got %d hits", internalHits.Load())
	}
}
