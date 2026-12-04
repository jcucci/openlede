package ingest

import (
	"strings"
	"testing"
	"time"
)

func TestOPMLMarshalAndParseRoundTrip(t *testing.T) {
	created := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	entries := []OPMLEntry{
		{Name: `RNZ Sport & "News"`, URL: "https://www.rnz.co.nz/rss/sport.xml?a=1&b=2"},
		{Name: "The Go Blog", URL: "https://go.dev/blog/feed.atom", HTMLURL: "https://go.dev/blog/"},
		{Name: "OpenLede Releases", URL: "https://github.com/jcucci/openlede/releases", Kind: SourceKindGitHubReleases},
		{Name: "Lemmy Linux", URL: "https://lemmy.world/c/linux", Kind: SourceKindLemmy},
	}

	raw, err := MarshalOPML("OpenLede Daily Sources", entries, created)
	if err != nil {
		t.Fatalf("MarshalOPML: %v", err)
	}
	xmlStr := string(raw)
	if !strings.HasPrefix(xmlStr, `<?xml version="1.0" encoding="UTF-8"?>`) {
		t.Errorf("expected XML header, got:\n%s", xmlStr)
	}
	if !strings.Contains(xmlStr, `<opml version="2.0">`) {
		t.Errorf("expected OPML 2.0 root element, got:\n%s", xmlStr)
	}
	if !strings.Contains(xmlStr, `<dateCreated>Fri, 04 Dec 2026 12:00:00 GMT</dateCreated>`) {
		t.Errorf("expected RFC 822 GMT dateCreated, got:\n%s", xmlStr)
	}

	parsed, err := ParseOPML(raw)
	if err != nil {
		t.Fatalf("ParseOPML(roundtrip): %v", err)
	}
	if parsed.Title != "OpenLede Daily Sources" {
		t.Errorf("Title = %q, want %q", parsed.Title, "OpenLede Daily Sources")
	}
	if parsed.DuplicateInFile != 0 || parsed.InvalidURLs != 0 {
		t.Errorf("expected 0 duplicates/invalid on roundtrip, got dup=%d invalid=%d", parsed.DuplicateInFile, parsed.InvalidURLs)
	}
	if len(parsed.Entries) != 4 {
		t.Fatalf("expected 4 entries, got %d", len(parsed.Entries))
	}
	if parsed.Entries[0].Name != `RNZ Sport & "News"` || parsed.Entries[0].URL != "https://www.rnz.co.nz/rss/sport.xml?a=1&b=2" || parsed.Entries[0].Kind != SourceKindRSS {
		t.Errorf("entry[0] mismatch: %+v", parsed.Entries[0])
	}
	if parsed.Entries[1].Name != "The Go Blog" || parsed.Entries[1].URL != "https://go.dev/blog/feed.atom" || parsed.Entries[1].HTMLURL != "https://go.dev/blog/" {
		t.Errorf("entry[1] mismatch: %+v", parsed.Entries[1])
	}
	if parsed.Entries[2].Kind != SourceKindGitHubReleases {
		t.Errorf("expected github-releases kind preserved across OPML roundtrip, got %+v", parsed.Entries[2])
	}
	if parsed.Entries[3].Kind != SourceKindLemmy {
		t.Errorf("expected lemmy kind preserved across OPML roundtrip, got %+v", parsed.Entries[3])
	}
}

func TestParseOPMLNestedFoldersDuplicatesAndInvalidURLs(t *testing.T) {
	opmlData := []byte("\xef\xbb\xbf" + `<?xml version="1.0" encoding="UTF-8"?>
<opml version="2.0">
  <head>
    <title>My Subscriptions</title>
  </head>
  <body>
    <outline text="Sports" title="Sports">
      <outline text="Rugby">
        <outline type="rss" text="RNZ Sport" title="RNZ Sport Full" xmlUrl="https://www.rnz.co.nz/rss/sport.xml" htmlUrl="https://www.rnz.co.nz/sport"/>
      </outline>
    </outline>
    <outline text="Tech">
      <outline type="atom" text="Go Blog" xmlurl="https://go.dev/blog/feed.atom"/>
      <outline type="rss" text="Duplicate RNZ" xmlUrl="https://www.rnz.co.nz/rss/sport.xml"/>
      <outline text="JSON Wire" type="json" XMLURL="http://wire.example.org/feed.json"/>
      <outline text="Bad JS" xmlUrl="javascript:alert(1)"/>
      <outline text="Bad File" xmlUrl="file:///etc/passwd"/>
      <outline text="Bad FTP" xmlUrl="ftp://ftp.example.org/feed.xml"/>
      <outline text="Relative Bad" xmlUrl="/local/feed.xml"/>
    </outline>
    <outline xmlUrl="https://minimal.example.org/rss.xml"/>
  </body>
</opml>`)

	res, err := ParseOPML(opmlData)
	if err != nil {
		t.Fatalf("ParseOPML: %v", err)
	}
	if res.Title != "My Subscriptions" {
		t.Errorf("Title = %q, want My Subscriptions", res.Title)
	}
	if res.DuplicateInFile != 1 {
		t.Errorf("DuplicateInFile = %d, want 1", res.DuplicateInFile)
	}
	if res.InvalidURLs != 4 {
		t.Errorf("InvalidURLs = %d, want 4", res.InvalidURLs)
	}
	if len(res.Entries) != 4 {
		t.Fatalf("expected 4 valid unique entries, got %d: %+v", len(res.Entries), res.Entries)
	}

	if res.Entries[0].Name != "RNZ Sport Full" || res.Entries[0].Kind != "rss" {
		t.Errorf("unexpected entry[0]: %+v", res.Entries[0])
	}
	if res.Entries[1].Name != "Go Blog" || res.Entries[1].Kind != "atom" {
		t.Errorf("unexpected entry[1]: %+v", res.Entries[1])
	}
	if res.Entries[2].Name != "JSON Wire" || res.Entries[2].Kind != "jsonfeed" {
		t.Errorf("unexpected entry[2]: %+v", res.Entries[2])
	}
	if res.Entries[3].Name != "https://minimal.example.org/rss.xml" || res.Entries[3].Kind != "auto" {
		t.Errorf("unexpected entry[3]: %+v", res.Entries[3])
	}
}

func TestParseOPMLRejectsInvalidDocuments(t *testing.T) {
	cases := map[string]string{
		"empty":         "",
		"not xml":       "hello world",
		"wrong root":    `<?xml version="1.0"?><rss version="2.0"><channel></channel></rss>`,
		"missing body":  `<?xml version="1.0"?><opml version="2.0"><head><title>No Body</title></head></opml>`,
		"truncated xml": `<?xml version="1.0"?><opml version="2.0"><body><outline text="broken"`,
	}
	for name, body := range cases {
		if _, err := ParseOPML([]byte(body)); err == nil {
			t.Errorf("case %q: expected error, got nil", name)
		}
	}
}
