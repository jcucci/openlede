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
