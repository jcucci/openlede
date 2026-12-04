package ingest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestParseRSSWithAtomAndMediaNamespaces(t *testing.T) {
	xmlData := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:atom="http://www.w3.org/2005/Atom" xmlns:media="http://search.yahoo.com/mrss/">
<channel>
  <title>RNZ Sport</title>
  <item>
    <title>All Blacks edge Ireland in tense Eden Park test</title>
    <link>/news/sport/123?utm_source=rss&amp;fbclid=abc&amp;ref=home</link>
    <atom:link rel="self" href="https://www.rnz.co.nz/ignored"/>
    <media:title>Thumbnail Title That Must Not Overwrite</media:title>
    <media:description>Thumbnail Desc</media:description>
    <description><![CDATA[<p>New Zealand held on late in Auckland.</p><script>alert(1)</script><svg><path/></svg>]]></description>
    <pubDate>Sun, 29 Nov 2026 08:00:00 +0000</pubDate>
  </item>
  <item>
    <title>Bad JS link</title>
    <link>javascript:alert(1)</link>
  </item>
</channel></rss>`)

	items, err := ParseFeed(xmlData, "https://www.rnz.co.nz/rss/sport.xml")
	if err != nil {
		t.Fatalf("ParseFeed failed: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 valid item (javascript: filtered), got %d", len(items))
	}
	if items[0].Title != "All Blacks edge Ireland in tense Eden Park test" {
		t.Errorf("title overwritten by media:title: %q", items[0].Title)
	}
	if items[0].URL != "https://www.rnz.co.nz/news/sport/123?utm_source=rss&fbclid=abc&ref=home" {
		t.Errorf("relative URL not resolved properly: %q", items[0].URL)
	}
	if got := CanonicalizeURL(items[0].URL); got != "https://rnz.co.nz/news/sport/123" {
		t.Errorf("unexpected canonical URL: %q", got)
	}
	if got := SanitizeOutboundURL(items[0].URL); got != "https://www.rnz.co.nz/news/sport/123?ref=home" {
		t.Errorf("SanitizeOutboundURL should keep www and ref: %q", got)
	}
}

func TestParseEmptyFeedAndUndatedItems(t *testing.T) {
	emptyRSS := []byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>Empty</title></channel></rss>`)
	items, err := ParseFeed(emptyRSS, "https://example.org/rss.xml")
	if err != nil {
		t.Fatalf("expected empty valid RSS feed to succeed, got err=%v", err)
	}
	if len(items) != 0 {
		t.Errorf("expected 0 items, got %d", len(items))
	}

	jsonData := []byte(`{
  "version": "https://jsonfeed.org/version/1.1",
  "title": "Open Wire",
  "items": [{
    "url": "/story-1",
    "title": "Undated open source article",
    "content_text": "No publish date present."
  }]
}`)
	items, err = ParseFeed(jsonData, "https://example.org/feed.json")
	if err != nil || len(items) != 1 {
		t.Fatalf("JSON Feed parse failed: len=%d err=%v", len(items), err)
	}
	if !items[0].PublishedAt.IsZero() {
		t.Errorf("expected zero PublishedAt for undated item, got %v", items[0].PublishedAt)
	}
}

func TestFetcherBlocksLoopbackSSRFByDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("secret"))
	}))
	defer srv.Close()

	f := NewFetcher("TestAgent", 5*time.Second)
	// AllowPrivateNetworks defaults to false: loopback must be blocked!
	if _, _, _, err := f.Get(context.Background(), srv.URL); err == nil {
		t.Fatal("expected SSRF protection to block loopback httptest server by default")
	}

	f.AllowPrivateNetworks = true
	body, code, _, err := f.Get(context.Background(), srv.URL)
	if err != nil || code != 200 || string(body) != "secret" {
		t.Fatalf("expected request to succeed when AllowPrivateNetworks=true, got code=%d body=%q err=%v", code, string(body), err)
	}
}

func TestFetchFeedConditionalETagAndLastModified(t *testing.T) {
	const (
		etagV1 = `"feed-v1"`
		etagV2 = `"feed-v2"`
		lmV1   = "Thu, 03 Dec 2026 08:00:00 GMT"
		lmV2   = "Fri, 04 Dec 2026 08:00:00 GMT"
	)

	var (
		mode           = "v1"
		omit304Headers = true
		seenINM        string
		seenIMS        string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenINM = r.Header.Get("If-None-Match")
		seenIMS = r.Header.Get("If-Modified-Since")
		switch mode {
		case "v1":
			if seenINM == etagV1 || seenIMS == lmV1 {
				if !omit304Headers {
					w.Header().Set("ETag", etagV1)
					w.Header().Set("Last-Modified", lmV1)
				}
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/rss+xml")
			w.Header().Set("ETag", etagV1)
			w.Header().Set("Last-Modified", lmV1)
			_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>Wire</title>
<item><title>Story V1</title><link>https://example.org/v1</link><description>First version</description></item>
</channel></rss>`))
		case "v2":
			w.Header().Set("Content-Type", "application/rss+xml")
			w.Header().Set("ETag", etagV2)
			w.Header().Set("Last-Modified", lmV2)
			_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>Wire</title>
<item><title>Story V2</title><link>https://example.org/v2</link><description>Second version</description></item>
</channel></rss>`))
		case "malformed":
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write([]byte(`<html><body>not a feed</body></html>`))
		case "404":
			http.NotFound(w, r)
		case "unsolicited304":
			w.WriteHeader(http.StatusNotModified)
		}
	}))
	defer srv.Close()

	f := NewFetcher("TestAgent", 5*time.Second)
	f.AllowPrivateNetworks = true

	// 1. Initial fetch returns 200 OK with items and validators.
	res1, err := f.FetchFeedConditional(context.Background(), srv.URL+"/rss.xml", 10, ConditionalHeaders{})
	if err != nil {
		t.Fatalf("initial FetchFeedConditional: %v", err)
	}
	if res1.NotModified || res1.StatusCode != http.StatusOK || len(res1.Items) != 1 || res1.Items[0].Title != "Story V1" {
		t.Fatalf("unexpected initial result: %+v", res1)
	}
	if res1.ETag != etagV1 || res1.LastModified != lmV1 {
		t.Errorf("validators = (%q, %q), want (%q, %q)", res1.ETag, res1.LastModified, etagV1, lmV1)
	}

	// 2. Conditional GET sends both headers and receives 304; prior validators preserved when 304 omits them.
	res2, err := f.FetchFeedConditional(context.Background(), srv.URL+"/rss.xml", 10, ConditionalHeaders{
		ETag:         res1.ETag,
		LastModified: res1.LastModified,
	})
	if err != nil {
		t.Fatalf("304 FetchFeedConditional: %v", err)
	}
	if seenINM != etagV1 || seenIMS != lmV1 {
		t.Errorf("request conditional headers = (%q, %q), want (%q, %q)", seenINM, seenIMS, etagV1, lmV1)
	}
	if !res2.NotModified || res2.StatusCode != http.StatusNotModified || len(res2.Items) != 0 {
		t.Fatalf("expected 304 NotModified with no items, got %+v", res2)
	}
	if res2.ETag != etagV1 || res2.LastModified != lmV1 {
		t.Errorf("expected prior validators preserved on 304, got (%q, %q)", res2.ETag, res2.LastModified)
	}

	// 3. Feed changes -> server ignores stale validators and returns 200 OK with new validators.
	mode = "v2"
	res3, err := f.FetchFeedConditional(context.Background(), srv.URL+"/rss.xml", 10, ConditionalHeaders{
		ETag:         res2.ETag,
		LastModified: res2.LastModified,
	})
	if err != nil {
		t.Fatalf("updated FetchFeedConditional: %v", err)
	}
	if res3.NotModified || len(res3.Items) != 1 || res3.Items[0].Title != "Story V2" {
		t.Fatalf("unexpected v2 result: %+v", res3)
	}
	if res3.ETag != etagV2 || res3.LastModified != lmV2 {
		t.Errorf("updated validators = (%q, %q), want (%q, %q)", res3.ETag, res3.LastModified, etagV2, lmV2)
	}

	// 4. Malformed feed and HTTP 404 return clear errors.
	mode = "malformed"
	if _, err := f.FetchFeedConditional(context.Background(), srv.URL+"/rss.xml", 10, ConditionalHeaders{}); err == nil {
		t.Error("expected error for malformed XML feed")
	}
	mode = "404"
	if res4, err := f.FetchFeedConditional(context.Background(), srv.URL+"/rss.xml", 10, ConditionalHeaders{}); err == nil || res4.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404 error, got res=%+v err=%v", res4, err)
	}

	// 5. Unsolicited 304 (when no conditional headers were sent) is treated as an error.
	mode = "unsolicited304"
	if res5, err := f.FetchFeedConditional(context.Background(), srv.URL+"/rss.xml", 10, ConditionalHeaders{}); err == nil || res5.NotModified {
		t.Errorf("expected error for unsolicited 304 without conditional headers, got res=%+v err=%v", res5, err)
	}

	// 6. Control-character validators are ignored cleanly instead of breaking outbound HTTP requests.
	mode = "v1"
	res6, err := f.FetchFeedConditional(context.Background(), srv.URL+"/rss.xml", 10, ConditionalHeaders{
		ETag:         "bad\x07etag",
		LastModified: "bad\x7flm",
	})
	if err != nil || res6.NotModified || len(res6.Items) != 1 {
		t.Fatalf("expected control-char validators to be ignored cleanly, got res=%+v err=%v", res6, err)
	}
	if seenINM != "" || seenIMS != "" {
		t.Errorf("invalid control-char validators should not be sent, got (%q, %q)", seenINM, seenIMS)
	}
}
