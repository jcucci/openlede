package ingest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestStripHTMLSkipsEmbeddedAndFormTags(t *testing.T) {
	raw := `<div>
		<p>Lead paragraph before embeds.</p>
		<iframe src="https://www.npr.org/player/embed/nx-s1-6068029/nx-s1-10034242" width="100%" height="290">Your browser does not support iframes.</iframe>
		<object data="https://example.org/player.swf"><param name="autoplay" value="0">Object fallback text.</object>
		<embed src="https://example.org/clip.swf" type="application/x-shockwave-flash">
		<p>Middle paragraph after void embed.</p>
		<textarea class="embed-code">&lt;iframe src="https://www.npr.org/player/embed/1"&gt;&lt;/iframe&gt;</textarea>
		<audio controls><source src="clip.mp3">Audio fallback text.</audio>
		<video controls><source src="clip.mp4">Video fallback text.</video>
		<form action="/subscribe">
			<label>Email</label>
			<input type="text" value='<iframe src="https://example.org/in-input"></iframe>'>
			<select><option>Daily<option>Weekly</select>
			<button type="submit">Copy embed</button>
		</form>
		<input type="email" value="standalone-void-input">
		<p>Closing paragraph after form and void input.</p>
	</div>`

	got := StripHTML(raw)
	want := "Lead paragraph before embeds. Middle paragraph after void embed. Closing paragraph after form and void input."
	if got != want {
		t.Errorf("StripHTML() =\n  %q\nwant:\n  %q", got, want)
	}
}

func TestStripHTMLAndEmbedBoilerplateEdgeCases(t *testing.T) {
	const nprIframe = `<iframe src="https://www.npr.org/player/embed/nx-s1-6068029/nx-s1-10034242" width="100%" height="290" frameborder="0" scrolling="no" title="NPR embedded audio player">`
	const nprIframeEscaped = `&lt;iframe src=&quot;https://www.npr.org/player/embed/nx-s1-6068029/nx-s1-10034242&quot; width=&quot;100%&quot; height=&quot;290&quot; frameborder=&quot;0&quot; scrolling=&quot;no&quot; title=&quot;NPR embedded audio player&quot;&gt;`

	cases := []struct {
		name string
		in   string
		want string
		html bool // true -> test StripHTML, false -> test StripEmbedBoilerplate
	}{
		{
			name: "npr_raw_unclosed_iframe_followed_by_prose",
			in:   `<p>Download Embed ` + nprIframe + `</p><p>Federal regulators approved new grid standards on Tuesday.</p>`,
			want: "Federal regulators approved new grid standards on Tuesday.",
			html: true,
		},
		{
			name: "npr_raw_closed_iframe",
			in:   `<p>Story lead.</p><div>Download Embed ` + nprIframe + `Fallback</iframe></div><p>Next paragraph.</p>`,
			want: "Story lead. Next paragraph.",
			html: true,
		},
		{
			name: "npr_html_escaped_unclosed_iframe",
			in:   `<p>Download Embed ` + nprIframeEscaped + `</p><p>Regional utilities will report outage data quarterly.</p>`,
			want: "Regional utilities will report outage data quarterly.",
			html: true,
		},
		{
			name: "npr_html_escaped_closed_iframe_in_code",
			in:   `<div class="audio-tools"><a href="/dl">Download</a> <span>Embed</span> <code>` + nprIframeEscaped + `&lt;/iframe&gt;</code></div><p>Clean story body.</p>`,
			want: "Clean story body.",
			html: true,
		},
		{
			name: "npr_double_escaped_iframe",
			in:   `Download Embed &amp;lt;iframe src=&amp;quot;https://www.npr.org/player/embed/1&amp;quot; width=&amp;quot;100%&amp;quot;&amp;gt;&amp;lt;/iframe&amp;gt; Scientists measured record ocean warmth.`,
			want: "Scientists measured record ocean warmth.",
			html: false,
		},
		{
			name: "numeric_entity_escaped_iframe",
			in:   `Embed &#60;iframe src="https://example.org/p"&#62;&#60;/iframe&#62; Clean summary text.`,
			want: "Clean summary text.",
			html: false,
		},
		{
			name: "multiline_iframe_and_paragraphs_preserved",
			in: "First paragraph of the article.\n\nDownload\nEmbed\n<iframe\n  src=\"https://www.npr.org/player/embed/nx-s1-6068029/nx-s1-10034242\"\n  width=\"100%\"\n  height=\"290\"\n>\n  Audio player fallback\n</iframe>\n\nSecond paragraph of the article.",
			want: "First paragraph of the article.\n\nSecond paragraph of the article.",
			html: false,
		},
		{
			name: "nested_iframe_and_object_tags",
			in:   `Intro. <iframe src="https://a.example">outer <iframe src="https://b.example">inner</iframe> outer2</iframe> <object data="x.swf"><embed src="y.swf"><object data="z.swf">deep</object></object> Outro.`,
			want: "Intro. Outro.",
			html: false,
		},
		{
			name: "truncated_iframe_mid_tag",
			in:   `Lawmakers reached a bipartisan budget deal. Download Embed <iframe src="https://www.npr.org/player/embed/nx-s1-6068029/nx-s1-10034242" width="100%"…`,
			want: "Lawmakers reached a bipartisan budget deal.",
			html: false,
		},
		{
			name: "npr_download_embed_before_textarea_and_input",
			in:   `<p>Toggle more options Download Embed <textarea>` + nprIframeEscaped + `</textarea></p><p>Actual journalism follows here.</p>`,
			want: "Actual journalism follows here.",
			html: true,
		},
		{
			name: "copy_embed_code_label",
			in:   `Copy embed code: ` + nprIframe + `</iframe> Public transit ridership climbed 8% this spring.`,
			want: "Public transit ridership climbed 8% this spring.",
			html: false,
		},
		{
			name: "preserve_legitimate_prose_with_embed_download_iframe_object",
			in:   `Readers can download the open dataset and embed interactive charts using an iframe element. Astronomers also tracked an object < 50 meters wide.`,
			want: `Readers can download the open dataset and embed interactive charts using an iframe element. Astronomers also tracked an object < 50 meters wide.`,
			html: false,
		},
		{
			name: "preserve_download_and_embed_comma_list",
			in:   `Download, embed, and share the open-licensed report. Download embedded files from the archive.`,
			want: `Download, embed, and share the open-licensed report. Download embedded files from the archive.`,
			html: false,
		},
		{
			name: "preserve_mid_sentence_embed_before_stripped_iframe",
			in:   `The newsroom published a live embed <iframe src="https://example.org/p"></iframe> during the hearing.`,
			want: `The newsroom published a live embed during the hearing.`,
			html: false,
		},
		{
			name: "preserve_non_embed_escaped_html_tags",
			in:   `Use &lt;div&gt; to wrap article content.`,
			want: `Use &lt;div&gt; to wrap article content.`,
			html: false,
		},
		{
			name: "malformed_escaped_closing_tag_does_not_swallow_document",
			in:   "Lead.\n&lt;/iframe\nSubsequent paragraph with real prose.",
			want: "Lead.\n&lt;/iframe\nSubsequent paragraph with real prose.",
			html: false,
		},
		{
			name: "truncated_escaped_open_tag_stops_at_paragraph_break_and_preserves_entities",
			in:   "Download Embed &lt;iframe src=&quot;https://npr.org/embed/1&quot;\n\nUse &lt;div&gt; to wrap article content.",
			want: "Use &lt;div&gt; to wrap article content.",
			html: false,
		},
		{
			name: "unmatched_quote_in_iframe_does_not_swallow_later_quotes_and_gt",
			in:   `Download Embed <iframe title="NPR's> Officials said "turnout exceeded > 50 percent" on Tuesday.`,
			want: `Officials said "turnout exceeded > 50 percent" on Tuesday.`,
			html: false,
		},
		{
			name: "unclosed_textarea_and_stray_option_recover_prose",
			in:   `<option>Orphaned option<p>First paragraph.</p><textarea>&lt;iframe src="https://www.npr.org/player/embed/1"&gt;&lt;/iframe&gt;<p>Second paragraph.</p>`,
			want: "First paragraph. Second paragraph.",
			html: true,
		},
		{
			name: "standalone_download_embed_preserves_sentence_starting_with_transcript",
			in:   `Download Embed Transcript of the hearing shows broad agreement among regulators.`,
			want: `Transcript of the hearing shows broad agreement among regulators.`,
			html: false,
		},
		{
			name: "preserve_mid_sentence_embed_code_before_stripped_iframe",
			in:   `View the embed code <iframe src="https://example.org/p"></iframe> on the docs page.`,
			want: `View the embed code on the docs page.`,
			html: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			if tc.html {
				got = StripHTML(tc.in)
			} else {
				got = StripEmbedBoilerplate(tc.in)
			}
			if got != tc.want {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
			lower := strings.ToLower(got)
			if strings.Contains(lower, "<iframe") || strings.Contains(lower, "&lt;iframe") {
				t.Errorf("output still contains iframe markup: %q", got)
			}
		})
	}
}

func TestStripEmbedBoilerplateLinearOnRepeatedUnclosedTags(t *testing.T) {
	// Adversarial input with thousands of unclosed <iframe> tags must complete quickly in O(N).
	in := strings.Repeat(`<iframe src="https://example.org/x"> `, 5000) + "Final clean sentence."
	start := time.Now()
	got := StripEmbedBoilerplate(in)
	elapsed := time.Since(start)
	if got != "Final clean sentence." {
		t.Fatalf("got %q, want %q", got, "Final clean sentence.")
	}
	if elapsed > time.Second {
		t.Errorf("StripEmbedBoilerplate took %v on 5000 unclosed iframes (possible quadratic regression)", elapsed)
	}
}

func TestParseFeedStripsNPREmbedFromRSSAndJSONFeed(t *testing.T) {
	rssData := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/">
<channel>
  <title>NPR News</title>
  <item>
    <title>Coastal wetlands expand after levee restoration</title>
    <link>https://www.npr.org/2026/12/08/wetlands</link>
    <description><![CDATA[<p>Download Embed &lt;iframe src="https://www.npr.org/player/embed/nx-s1-6068029/nx-s1-10034242" width="100%" height="290" frameborder="0" scrolling="no" title="NPR embedded audio player"&gt;&lt;/iframe&gt;</p><p>Biologists recorded rebounding marsh habitats across three estuaries.</p>]]></description>
    <content:encoded><![CDATA[<div class="audio-module-tools"><a href="/dl">Download</a> <button>Embed</button><textarea>&lt;iframe src="https://www.npr.org/player/embed/nx-s1-6068029/nx-s1-10034242"&gt;&lt;/iframe&gt;</textarea></div><p>Biologists recorded rebounding marsh habitats across three estuaries.</p><p>Local agencies invited volunteers to download field guides and embed watershed maps.</p>]]></content:encoded>
  </item>
</channel></rss>`)

	items, err := ParseFeed(rssData, "https://www.npr.org/rss/rss.php")
	if err != nil || len(items) != 1 {
		t.Fatalf("ParseFeed(RSS) failed: len=%d err=%v", len(items), err)
	}
	for label, val := range map[string]string{"Excerpt": items[0].Excerpt, "Content": items[0].Content} {
		if strings.Contains(strings.ToLower(val), "iframe") || strings.Contains(strings.ToLower(val), "download embed") {
			t.Errorf("RSS %s leaked embed markup: %q", label, val)
		}
		if !strings.Contains(val, "rebounding marsh habitats") {
			t.Errorf("RSS %s missing article prose: %q", label, val)
		}
	}
	if !strings.Contains(items[0].Content, "download field guides and embed watershed maps") {
		t.Errorf("RSS Content stripped legitimate prose mentioning download/embed: %q", items[0].Content)
	}

	jsonData := []byte(`{
  "version": "https://jsonfeed.org/version/1.1",
  "title": "Public Radio Wire",
  "items": [{
    "url": "https://www.npr.org/2026/12/08/rail",
    "title": "Regional rail electrification finishes phase one",
    "summary": "Download Embed <iframe src=\"https://www.npr.org/player/embed/1/2\" width=\"100%\" height=\"290\"> Commuter trains began electric service Monday.",
    "content_text": "Download Embed <iframe src=\"https://www.npr.org/player/embed/1/2\" width=\"100%\" height=\"290\"></iframe> Commuter trains began electric service Monday."
  }]
}`)
	jsonItems, err := ParseFeed(jsonData, "https://www.npr.org/feed.json")
	if err != nil || len(jsonItems) != 1 {
		t.Fatalf("ParseFeed(JSON) failed: len=%d err=%v", len(jsonItems), err)
	}
	if jsonItems[0].Excerpt != "Commuter trains began electric service Monday." {
		t.Errorf("JSON Feed Excerpt = %q", jsonItems[0].Excerpt)
	}
	if jsonItems[0].Content != "Commuter trains began electric service Monday." {
		t.Errorf("JSON Feed Content = %q", jsonItems[0].Content)
	}
}
