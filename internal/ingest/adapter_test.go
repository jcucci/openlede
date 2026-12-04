package ingest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type stubAdapter struct {
	kind  string
	items []FeedItem
	calls int
}

func (s *stubAdapter) Kind() string { return s.kind }

func (s *stubAdapter) Fetch(_ context.Context, _ SourceSpec) ([]FeedItem, error) {
	s.calls++
	return s.items, nil
}

func TestAdapterRegistryDispatchAndCustomRegistration(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Wire</title>
<item><title>RSS Item</title><link>https://example.org/rss-1</link></item>
</channel></rss>`)
	}))
	defer srv.Close()

	f := NewFetcher("TestAgent", 5*time.Second)
	f.AllowPrivateNetworks = true
	ctx := context.Background()

	// Standard feed kinds ("", "auto", "rss", "atom", "jsonfeed") dispatch to FeedAdapter.
	for _, kind := range []string{"", "auto", "rss", "atom", "jsonfeed"} {
		items, err := f.FetchSource(ctx, SourceSpec{URL: srv.URL + "/feed.xml", Kind: kind})
		if err != nil {
			t.Fatalf("FetchSource(kind=%q): %v", kind, err)
		}
		if len(items) != 1 || items[0].Title != "RSS Item" {
			t.Fatalf("FetchSource(kind=%q) unexpected items: %+v", kind, items)
		}
	}

	// Custom SourceAdapter (non-conditional) registers cleanly and enforces MaxItems.
	custom := &stubAdapter{
		kind: "custom-wire",
		items: []FeedItem{
			{Title: "First", URL: "https://example.org/1"},
			{Title: "Second", URL: "https://example.org/2"},
		},
	}
	f.Adapters.Register(custom)

	res, err := f.FetchSourceConditional(ctx, SourceSpec{
		URL:      "https://example.org/custom",
		Kind:     "CUSTOM-WIRE",
		MaxItems: 1,
	})
	if err != nil {
		t.Fatalf("FetchSourceConditional(custom): %v", err)
	}
	if custom.calls != 1 || len(res.Items) != 1 || res.Items[0].Title != "First" {
		t.Fatalf("unexpected custom dispatch result: calls=%d items=%+v", custom.calls, res.Items)
	}

	// Unknown kind returns ErrUnknownSourceKind.
	if _, err := f.FetchSource(ctx, SourceSpec{URL: srv.URL, Kind: "nonexistent"}); !errors.Is(err, ErrUnknownSourceKind) {
		t.Errorf("expected ErrUnknownSourceKind, got %v", err)
	}

	// NormalizeSourceKind aliases.
	aliasCases := map[string]string{
		"":                SourceKindAuto,
		"AUTO":            SourceKindAuto,
		"json":            SourceKindJSONFeed,
		"github":          SourceKindGitHubReleases,
		"github_releases": SourceKindGitHubReleases,
		"bsky":            SourceKindBluesky,
	}
	for in, want := range aliasCases {
		if got := NormalizeSourceKind(in); got != want {
			t.Errorf("NormalizeSourceKind(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRedditAdapterOfflineHTTPTest(t *testing.T) {
	const etag = `"reddit-v1"`
	var seenAccept, seenINM string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAccept = r.Header.Get("Accept")
		seenINM = r.Header.Get("If-None-Match")
		switch r.URL.Path {
		case "/r/golang/.json":
			if seenINM == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", etag)
			fmt.Fprint(w, `{
  "kind": "Listing",
  "data": {
    "children": [
      {
        "kind": "t3",
        "data": {
          "title": "Pinned Rules &amp; FAQ",
          "url": "https://example.org/rules",
          "permalink": "/r/golang/comments/pin/rules/",
          "author": "mod",
          "stickied": true,
          "created_utc": 1764800000
        }
      },
      {
        "kind": "t1",
        "data": {
          "title": "Comment object should be ignored",
          "url": "https://example.org/comment"
        }
      },
      {
        "kind": "t3",
        "data": {
          "title": "Go 1.26 &amp; Performance Benchmarks",
          "url": "https://go.dev/blog/perf?a=1&amp;b=2",
          "permalink": "/r/golang/comments/abc/perf/",
          "author": "gopher",
          "selftext": "Benchmark results across Linux workloads.",
          "created_utc": 1764840000
        }
      },
      {
        "kind": "t3",
        "data": {
          "title": "Self post using permalink fallback",
          "url": "",
          "permalink": "/r/golang/comments/def/self_post/",
          "author": "[deleted]",
          "selftext": "Discussion about SQLite WAL mode.",
          "created_utc": 1764843600
        }
      },
      {
        "kind": "t3",
        "data": {
          "title": "Bad JS URL",
          "url": "javascript:alert(1)"
        }
      }
    ]
  }
}`)
		case "/bad.json":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"status":"not a listing"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	f := NewFetcher("TestAgent", 5*time.Second)
	f.AllowPrivateNetworks = true
	ctx := context.Background()

	res, err := f.FetchSourceConditional(ctx, SourceSpec{
		URL:      srv.URL + "/r/golang/.json",
		Kind:     SourceKindReddit,
		MaxItems: 10,
	})
	if err != nil {
		t.Fatalf("FetchSourceConditional(reddit): %v", err)
	}
	if !strings.Contains(seenAccept, "application/json") {
		t.Errorf("expected JSON Accept header, got %q", seenAccept)
	}
	if res.ETag != etag {
		t.Errorf("ETag = %q, want %q", res.ETag, etag)
	}
	if len(res.Items) != 2 {
		t.Fatalf("expected 2 valid non-stickied t3 items, got %d: %+v", len(res.Items), res.Items)
	}

	first := res.Items[0]
	if first.Title != "Go 1.26 & Performance Benchmarks" || first.URL != "https://go.dev/blog/perf?a=1&b=2" || first.Author != "gopher" {
		t.Errorf("unexpected first Reddit item: %+v", first)
	}
	if first.PublishedAt != time.Unix(1764840000, 0).UTC() {
		t.Errorf("unexpected first PublishedAt: %v", first.PublishedAt)
	}

	second := res.Items[1]
	if second.URL != srv.URL+"/r/golang/comments/def/self_post/" || second.Author != "" {
		t.Errorf("unexpected second Reddit item: %+v", second)
	}

	// Conditional GET returns 304 NotModified and preserves ETag.
	res304, err := f.FetchSourceConditional(ctx, SourceSpec{
		URL:  srv.URL + "/r/golang/.json",
		Kind: SourceKindReddit,
		ETag: res.ETag,
	})
	if err != nil || !res304.NotModified || res304.ETag != etag || seenINM != etag {
		t.Fatalf("expected 304 NotModified with preserved ETag, got res=%+v err=%v seenINM=%q", res304, err, seenINM)
	}

	// Malformed JSON object rejected, and direct adapter call without source.Kind reports "reddit".
	if _, err := f.FetchSource(ctx, SourceSpec{URL: srv.URL + "/bad.json", Kind: SourceKindReddit}); err == nil {
		t.Error("expected error for non-Listing Reddit JSON")
	}
	directReddit := &RedditAdapter{Fetcher: f}
	if _, err := directReddit.Fetch(ctx, SourceSpec{URL: srv.URL + "/bad.json"}); err == nil || !strings.Contains(err.Error(), "parse reddit source") {
		t.Errorf("expected direct RedditAdapter error to mention reddit, got %v", err)
	}

	// Friendly Reddit URL normalization appends .json and raw_json=1.
	norm, err := normalizeRedditURL("https://www.reddit.com/r/selfhosted/?t=day")
	if err != nil || norm != "https://www.reddit.com/r/selfhosted.json?raw_json=1&t=day" {
		t.Errorf("normalizeRedditURL = (%q, %v)", norm, err)
	}
}

func TestLemmyAdapterOfflineHTTPTest(t *testing.T) {
	const etag = `"lemmy-v1"`
	var seenPath, seenCommunity, seenSort string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenCommunity = r.URL.Query().Get("community_name")
		seenSort = r.URL.Query().Get("sort")
		if r.URL.Path == "/api/v3/post/list" {
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", etag)
			fmt.Fprint(w, `{
  "posts": [
    {
      "post": {
        "id": 101,
        "name": "Linux 6.18 Kernel Released",
        "url": "https://kernel.example.org/6.18",
        "body": "<p>Highlights include better scheduler throughput.</p><script>bad()</script>",
        "ap_id": "https://lemmy.example/post/101",
        "published": "2026-12-04T09:15:00.123456",
        "removed": false,
        "deleted": false
      },
      "creator": {
        "name": "alice",
        "display_name": "Alice Kernel"
      }
    },
    {
      "post": {
        "id": 102,
        "name": "Removed spam post",
        "url": "https://spam.example/1",
        "removed": true
      },
      "creator": {"name": "spammer"}
    },
    {
      "post": {
        "id": 103,
        "name": "Self-hosted discussion without external URL",
        "body": "Tips for running Docker and SQLite safely.",
        "published": "2026-12-04T10:00:00Z"
      },
      "creator": {"name": "bob"}
    }
  ]
}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	f := NewFetcher("TestAgent", 5*time.Second)
	f.AllowPrivateNetworks = true
	ctx := context.Background()

	// Friendly /c/linux URL automatically rewrites to /api/v3/post/list?community_name=linux&sort=Active.
	res, err := f.FetchSourceConditional(ctx, SourceSpec{
		URL:  srv.URL + "/c/linux",
		Kind: SourceKindLemmy,
	})
	if err != nil {
		t.Fatalf("FetchSourceConditional(lemmy): %v", err)
	}
	if seenPath != "/api/v3/post/list" || seenCommunity != "linux" || seenSort != "Active" {
		t.Errorf("unexpected rewritten Lemmy request: path=%q community=%q sort=%q", seenPath, seenCommunity, seenSort)
	}
	if len(res.Items) != 2 {
		t.Fatalf("expected 2 non-removed Lemmy items, got %d: %+v", len(res.Items), res.Items)
	}

	first := res.Items[0]
	if first.Title != "Linux 6.18 Kernel Released" || first.URL != "https://kernel.example.org/6.18" || first.Author != "Alice Kernel" {
		t.Errorf("unexpected first Lemmy item: %+v", first)
	}
	if strings.Contains(first.Content, "bad()") || !strings.Contains(first.Content, "scheduler throughput") {
		t.Errorf("unexpected cleaned Lemmy content: %q", first.Content)
	}
	if first.PublishedAt.IsZero() || first.PublishedAt.Hour() != 9 || first.PublishedAt.Minute() != 15 {
		t.Errorf("expected naive ISO-8601 Lemmy timestamp parsed, got %v", first.PublishedAt)
	}

	second := res.Items[1]
	if second.URL != srv.URL+"/post/103" || second.Author != "bob" {
		t.Errorf("expected fallback /post/103 URL and bob author, got %+v", second)
	}

	// Conditional GET 304.
	res304, err := f.FetchSourceConditional(ctx, SourceSpec{
		URL:  srv.URL + "/c/linux",
		Kind: SourceKindLemmy,
		ETag: res.ETag,
	})
	if err != nil || !res304.NotModified {
		t.Fatalf("expected 304 NotModified for Lemmy, got res=%+v err=%v", res304, err)
	}
}

func TestGitHubReleasesAdapterOfflineHTTPTest(t *testing.T) {
	const etag = `W/"gh-rel-1"`
	var seenAccept string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAccept = r.Header.Get("Accept")
		switch r.URL.Path {
		case "/repos/openlede/openlede/releases":
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", etag)
			fmt.Fprint(w, `[
  {
    "html_url": "https://github.com/openlede/openlede/releases/tag/v1.4.0",
    "tag_name": "v1.4.0",
    "name": "v1.4.0 — Pluggable Adapters",
    "body": "<h2>Highlights</h2><p>Added non-RSS source adapters for Lemmy, Reddit, GitHub, Mastodon, and Bluesky.</p><script>x()</script>",
    "draft": false,
    "published_at": "2026-12-04T12:00:00Z",
    "author": {"login": "jcucci"}
  },
  {
    "html_url": "https://github.com/openlede/openlede/releases/tag/v1.5.0-draft",
    "tag_name": "v1.5.0-draft",
    "name": "Draft Release",
    "draft": true
  },
  {
    "html_url": "https://github.com/openlede/openlede/releases/tag/v1.3.0",
    "tag_name": "v1.3.0",
    "name": "",
    "body": "Tag-only title fallback.",
    "created_at": "2026-12-03T08:00:00Z",
    "author": {"login": "release-bot"}
  }
]`)
		case "/repos/openlede/openlede/releases/latest":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{
  "html_url": "https://github.com/openlede/openlede/releases/tag/v1.4.0",
  "tag_name": "v1.4.0",
  "name": "v1.4.0 Latest",
  "body": "Single release object.",
  "published_at": "2026-12-04T12:00:00Z",
  "author": {"login": "jcucci"}
}`)
		case "/empty-obj":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	f := NewFetcher("TestAgent", 5*time.Second)
	f.AllowPrivateNetworks = true
	ctx := context.Background()

	res, err := f.FetchSourceConditional(ctx, SourceSpec{
		URL:  srv.URL + "/repos/openlede/openlede/releases",
		Kind: SourceKindGitHubReleases,
	})
	if err != nil {
		t.Fatalf("FetchSourceConditional(github-releases): %v", err)
	}
	if !strings.Contains(seenAccept, "application/vnd.github+json") {
		t.Errorf("expected GitHub Accept header, got %q", seenAccept)
	}
	if len(res.Items) != 2 {
		t.Fatalf("expected 2 non-draft releases, got %d: %+v", len(res.Items), res.Items)
	}
	if res.Items[0].Title != "v1.4.0 — Pluggable Adapters" || res.Items[0].Author != "jcucci" {
		t.Errorf("unexpected release[0]: %+v", res.Items[0])
	}
	if strings.Contains(res.Items[0].Content, "x()") || !strings.Contains(res.Items[0].Content, "Pluggable") && !strings.Contains(res.Items[0].Content, "non-RSS source adapters") {
		t.Errorf("unexpected release[0] content: %q", res.Items[0].Content)
	}
	if res.Items[1].Title != "v1.3.0" {
		t.Errorf("expected tag_name fallback title v1.3.0, got %q", res.Items[1].Title)
	}

	// Single /releases/latest object works too.
	latest, err := f.FetchSource(ctx, SourceSpec{
		URL:  srv.URL + "/repos/openlede/openlede/releases/latest",
		Kind: "github", // alias test
	})
	if err != nil || len(latest) != 1 || latest[0].Title != "v1.4.0 Latest" {
		t.Fatalf("unexpected /releases/latest result: items=%+v err=%v", latest, err)
	}

	// Conditional GET 304.
	res304, err := f.FetchSourceConditional(ctx, SourceSpec{
		URL:  srv.URL + "/repos/openlede/openlede/releases",
		Kind: SourceKindGitHubReleases,
		ETag: res.ETag,
	})
	if err != nil || !res304.NotModified {
		t.Fatalf("expected 304 NotModified for GitHub releases, got res=%+v err=%v", res304, err)
	}

	// Empty JSON object rejected.
	if _, err := f.FetchSource(ctx, SourceSpec{URL: srv.URL + "/empty-obj", Kind: SourceKindGitHubReleases}); err == nil {
		t.Error("expected error for empty JSON object in GitHub releases")
	}

	// Friendly github.com URL normalization (without double-escaping special path chars).
	cases := map[string]string{
		"https://github.com/golang/go":                 "https://api.github.com/repos/golang/go/releases",
		"https://github.com/golang/go/releases":        "https://api.github.com/repos/golang/go/releases",
		"https://github.com/golang/go/releases/latest": "https://api.github.com/repos/golang/go/releases/latest",
		"https://github.com/org/caf%C3%A9/releases":    "https://api.github.com/repos/org/caf%C3%A9/releases",
	}
	for in, want := range cases {
		got, err := normalizeGitHubReleasesURL(in)
		if err != nil || got != want {
			t.Errorf("normalizeGitHubReleasesURL(%q) = (%q, %v), want %q", in, got, err, want)
		}
	}
}

func TestMastodonAdapterOfflineHTTPTest(t *testing.T) {
	const etag = `"masto-v1"`
	var lookupINM, statusesINM string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/accounts/lookup":
			lookupINM = r.Header.Get("If-None-Match")
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Query().Get("acct") {
			case "alice":
				fmt.Fprint(w, `{"id":"42","username":"alice"}`)
			case "evil":
				fmt.Fprint(w, `{"id":"../admin"}`)
			default:
				http.NotFound(w, r)
			}
		case "/api/v1/accounts/42/statuses":
			statusesINM = r.Header.Get("If-None-Match")
			if statusesINM == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", etag)
			fmt.Fprint(w, `[
  {
    "id": "1",
    "url": "https://mastodon.example/@alice/1",
    "created_at": "2026-12-04T11:00:00.000Z",
    "spoiler_text": "Wayland 2.0 Notes",
    "content": "<p>We shipped <strong>Wayland</strong> improvements today.</p>",
    "account": {"username": "alice", "acct": "alice", "display_name": "Alice Dev"}
  },
  {
    "id": "2",
    "url": "https://mastodon.example/@alice/2",
    "created_at": "2026-12-04T11:05:00.000Z",
    "reblog": {
      "id": "99",
      "url": "https://fosstodon.example/@bob/99",
      "created_at": "2026-12-04T10:30:00.000Z",
      "content": "<p>Check out this SQLite deep dive.</p>",
      "account": {"username": "bob", "acct": "bob@fosstodon.example", "display_name": ""},
      "card": {
        "url": "https://sqlite.example.org/wal",
        "title": "SQLite WAL Deep Dive",
        "description": "How concurrent readers and writers work."
      }
    }
  }
]`)
		case "/api/v1/timelines/tag/golang":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[
  {
    "id": "10",
    "url": "https://mastodon.example/@gopher/10",
    "created_at": "2026-12-04T12:00:00Z",
    "content": "<p>Writing clean Go interfaces is a joy.</p>",
    "account": {"username": "gopher", "acct": "gopher"}
  }
]`)
		case "/api/v1/timelines/tag/café":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[
  {
    "id": "11",
    "url": "https://mastodon.example/@barista/11",
    "created_at": "2026-12-04T12:05:00Z",
    "content": "<p>Unicode hashtag without double escaping.</p>",
    "account": {"username": "barista", "acct": "barista"}
  }
]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	f := NewFetcher("TestAgent", 5*time.Second)
	f.AllowPrivateNetworks = true
	ctx := context.Background()

	// Friendly /@alice profile URL resolves account ID via lookup then fetches statuses.
	res, err := f.FetchSourceConditional(ctx, SourceSpec{
		URL:  srv.URL + "/@alice",
		Kind: SourceKindMastodon,
	})
	if err != nil {
		t.Fatalf("FetchSourceConditional(mastodon profile): %v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("expected 2 Mastodon items, got %d: %+v", len(res.Items), res.Items)
	}
	if res.Items[0].Title != "Wayland 2.0 Notes" || res.Items[0].Author != "Alice Dev" {
		t.Errorf("unexpected Mastodon item[0]: %+v", res.Items[0])
	}
	if res.Items[1].Title != "SQLite WAL Deep Dive" || res.Items[1].URL != "https://fosstodon.example/@bob/99" || res.Items[1].Author != "bob@fosstodon.example" {
		t.Errorf("unexpected unwrapped reblog item[1]: %+v", res.Items[1])
	}

	// Conditional GET sends If-None-Match ONLY to statuses, NOT to /accounts/lookup.
	res304, err := f.FetchSourceConditional(ctx, SourceSpec{
		URL:  srv.URL + "/@alice",
		Kind: SourceKindMastodon,
		ETag: res.ETag,
	})
	if err != nil || !res304.NotModified {
		t.Fatalf("expected 304 NotModified for Mastodon statuses, got res=%+v err=%v", res304, err)
	}
	if lookupINM != "" || statusesINM != etag {
		t.Errorf("expected lookup If-None-Match empty and statuses=%q, got lookup=%q statuses=%q", etag, lookupINM, statusesINM)
	}

	// Friendly /tags/golang and Unicode /tags/café URLs rewrite without double percent-encoding.
	tagItems, err := f.FetchSource(ctx, SourceSpec{
		URL:  srv.URL + "/tags/golang",
		Kind: SourceKindMastodon,
	})
	if err != nil || len(tagItems) != 1 || tagItems[0].Title != "Writing clean Go interfaces is a joy." {
		t.Fatalf("unexpected Mastodon tag items: %+v err=%v", tagItems, err)
	}
	unicodeTagItems, err := f.FetchSource(ctx, SourceSpec{
		URL:  srv.URL + "/tags/caf%C3%A9",
		Kind: SourceKindMastodon,
	})
	if err != nil || len(unicodeTagItems) != 1 || unicodeTagItems[0].Title != "Unicode hashtag without double escaping." {
		t.Fatalf("unexpected Mastodon Unicode tag items: %+v err=%v", unicodeTagItems, err)
	}

	// Path-traversal account ID from lookup is rejected.
	if _, err := f.FetchSource(ctx, SourceSpec{URL: srv.URL + "/@evil", Kind: SourceKindMastodon}); err == nil {
		t.Error("expected error for invalid Mastodon account ID with path traversal")
	}
}

func TestBlueskyAdapterOfflineHTTPTest(t *testing.T) {
	const etag = `"bsky-v1"`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/xrpc/app.bsky.feed.getAuthorFeed":
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", etag)
			fmt.Fprint(w, `{
  "feed": [
    {
      "post": {
        "uri": "at://did:plc:abc123/app.bsky.feed.post/3kxyz789",
        "author": {
          "did": "did:plc:abc123",
          "handle": "alice.bsky.social",
          "displayName": "Alice Bluesky"
        },
        "record": {
          "text": "New Linux Wayland benchmarks are live!\nSecond line with details.",
          "createdAt": "2026-12-04T13:00:00.000Z"
        },
        "embed": {
          "external": {
            "uri": "https://example.org/wayland-bench",
            "title": "Wayland Benchmarks 2026",
            "description": "Frame pacing and latency results."
          }
        },
        "indexedAt": "2026-12-04T13:00:01.000Z"
      }
    },
    {
      "post": {
        "uri": "at://did:plc:def456/app.bsky.feed.post/3kmedia1",
        "author": {
          "did": "did:plc:def456"
        },
        "record": {
          "text": "",
          "createdAt": "2026-12-04T13:10:00.000Z"
        },
        "embed": {
          "media": {
            "external": {
              "uri": "https://example.org/embed-only",
              "title": "Embedded Article Title",
              "description": "Summary from recordWithMedia embed."
            }
          }
        }
      }
    }
  ]
}`)
		case "/bad":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"error":"InvalidRequest"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	f := NewFetcher("TestAgent", 5*time.Second)
	f.AllowPrivateNetworks = true
	ctx := context.Background()

	res, err := f.FetchSourceConditional(ctx, SourceSpec{
		URL:  srv.URL + "/xrpc/app.bsky.feed.getAuthorFeed?actor=alice.bsky.social",
		Kind: SourceKindBluesky,
	})
	if err != nil {
		t.Fatalf("FetchSourceConditional(bluesky): %v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("expected 2 Bluesky items, got %d: %+v", len(res.Items), res.Items)
	}

	first := res.Items[0]
	if first.Title != "New Linux Wayland benchmarks are live!" {
		t.Errorf("first.Title = %q", first.Title)
	}
	if first.URL != "https://bsky.app/profile/alice.bsky.social/post/3kxyz789" {
		t.Errorf("first.URL = %q", first.URL)
	}
	if first.Author != "Alice Bluesky" || !strings.Contains(first.Content, "Wayland Benchmarks 2026") {
		t.Errorf("unexpected first Bluesky item: %+v", first)
	}

	second := res.Items[1]
	if second.Title != "Embedded Article Title" || second.URL != "https://bsky.app/profile/did:plc:def456/post/3kmedia1" || second.Author != "did:plc:def456" {
		t.Errorf("unexpected second Bluesky item: %+v", second)
	}

	// Conditional GET 304.
	res304, err := f.FetchSourceConditional(ctx, SourceSpec{
		URL:  srv.URL + "/xrpc/app.bsky.feed.getAuthorFeed?actor=alice.bsky.social",
		Kind: SourceKindBluesky,
		ETag: res.ETag,
	})
	if err != nil || !res304.NotModified {
		t.Fatalf("expected 304 NotModified for Bluesky, got res=%+v err=%v", res304, err)
	}

	// Error object rejected.
	if _, err := f.FetchSource(ctx, SourceSpec{URL: srv.URL + "/bad", Kind: SourceKindBluesky}); err == nil {
		t.Error("expected error for non-feed Bluesky JSON")
	}

	// Friendly bsky.app profile & feed URL normalization.
	profileNorm, err := normalizeBlueskyURL("https://bsky.app/profile/alice.bsky.social")
	if err != nil || profileNorm != "https://public.api.bsky.app/xrpc/app.bsky.feed.getAuthorFeed?actor=alice.bsky.social&filter=posts_no_replies" {
		t.Errorf("normalizeBlueskyURL(profile) = (%q, %v)", profileNorm, err)
	}
	feedNorm, err := normalizeBlueskyURL("https://bsky.app/profile/did:plc:abc123/feed/whats-hot")
	if err != nil || !strings.HasPrefix(feedNorm, "https://public.api.bsky.app/xrpc/app.bsky.feed.getFeed?feed=") {
		t.Errorf("normalizeBlueskyURL(feed) = (%q, %v)", feedNorm, err)
	}

	// Non-post AT-URIs must not produce broken /post/ URLs.
	if got := blueskyPostWebURL("at://did:plc:abc123/app.bsky.feed.generator/whats-hot", "alice.bsky.social", "did:plc:abc123", nil); got != "" {
		t.Errorf("expected empty URL for non-post AT-URI, got %q", got)
	}
	if got := blueskyPostWebURL("at://did:plc:abc123/app.bsky.feed.post/3kxyz/extra", "alice.bsky.social", "did:plc:abc123", nil); got != "" {
		t.Errorf("expected empty URL for extra-segment AT-URI, got %q", got)
	}

	// Nil Fetcher returns clean errors without panicking, and default registry is cached once.
	var nilFetcher *Fetcher
	if _, err := nilFetcher.FetchSource(ctx, SourceSpec{URL: srv.URL, Kind: SourceKindBluesky}); err == nil {
		t.Error("expected error from nil Fetcher.FetchSource")
	}
	if _, err := nilFetcher.ValidateSource(ctx, srv.URL, SourceKindBluesky); err == nil {
		t.Error("expected error from nil Fetcher.ValidateSource")
	}
	bare := &Fetcher{Client: f.Client, AllowPrivateNetworks: true}
	if bare.adapterRegistry() != bare.adapterRegistry() {
		t.Error("expected bare Fetcher.adapterRegistry() to cache default registry across calls")
	}
}

func TestAllAdaptersEnforceSSRFProtection(t *testing.T) {
	var hits atomic.Int32
	secretSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer secretSrv.Close()

	// Strict default Fetcher (AllowPrivateNetworks == false) must block loopback across every adapter.
	strict := NewFetcher("TestAgent", 5*time.Second)
	ctx := context.Background()

	cases := []SourceSpec{
		{URL: secretSrv.URL + "/rss.xml", Kind: SourceKindAuto},
		{URL: secretSrv.URL + "/r/golang/.json", Kind: SourceKindReddit},
		{URL: secretSrv.URL + "/c/linux", Kind: SourceKindLemmy},
		{URL: secretSrv.URL + "/repos/owner/repo/releases", Kind: SourceKindGitHubReleases},
		{URL: secretSrv.URL + "/@alice", Kind: SourceKindMastodon},
		{URL: secretSrv.URL + "/tags/golang", Kind: SourceKindMastodon},
		{URL: secretSrv.URL + "/xrpc/app.bsky.feed.getAuthorFeed?actor=a", Kind: SourceKindBluesky},
	}
	for _, spec := range cases {
		if _, err := strict.FetchSource(ctx, spec); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("FetchSource(%s, %s): expected ErrBlockedAddress, got %v", spec.Kind, spec.URL, err)
		}
		if _, err := strict.ValidateSource(ctx, spec.URL, spec.Kind); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("ValidateSource(%s, %s): expected ErrBlockedAddress, got %v", spec.Kind, spec.URL, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 requests reaching loopback server under SSRF protection, got %d", hits.Load())
	}
}

func TestValidateSourceNonRSSAdapters(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/jcucci/openlede/releases":
			fmt.Fprint(w, `[{"html_url":"https://github.com/jcucci/openlede/releases/tag/v1.0.0","tag_name":"v1.0.0"}]`)
		case "/api/v3/post/list":
			fmt.Fprint(w, `{"posts":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	f := NewFetcher("TestAgent", 5*time.Second)
	f.AllowPrivateNetworks = true
	ctx := context.Background()

	gh, err := f.ValidateSource(ctx, srv.URL+"/repos/jcucci/openlede/releases", "github")
	if err != nil {
		t.Fatalf("ValidateSource(github): %v", err)
	}
	if gh.Kind != SourceKindGitHubReleases || gh.Title != "jcucci/openlede Releases" || gh.Discovered {
		t.Errorf("unexpected GitHub ValidateSource result: %+v", gh)
	}

	lemmy, err := f.ValidateSource(ctx, srv.URL+"/c/selfhosted", SourceKindLemmy)
	if err != nil {
		t.Fatalf("ValidateSource(lemmy): %v", err)
	}
	if lemmy.Kind != SourceKindLemmy || !strings.HasPrefix(lemmy.Title, "!selfhosted@") {
		t.Errorf("unexpected Lemmy ValidateSource result: %+v", lemmy)
	}

	if _, err := f.ValidateSource(ctx, srv.URL+"/repos/jcucci/openlede/releases", "not-a-kind"); !errors.Is(err, ErrUnknownSourceKind) {
		t.Errorf("expected ErrUnknownSourceKind, got %v", err)
	}
}
