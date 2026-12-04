package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// fetchAdapterJSON fetches targetURL through f's SSRF-safe HTTP client with conditional GET
// headers, handles HTTP 304 Not Modified, and parses the JSON body with parse.
func (f *Fetcher) fetchAdapterJSON(
	ctx context.Context,
	kind string,
	targetURL string,
	accept string,
	source SourceSpec,
	parse func(body []byte, finalURL string) ([]FeedItem, error),
) (FeedFetchResult, error) {
	if f == nil {
		return FeedFetchResult{}, errors.New("adapter missing fetcher")
	}
	cond := ConditionalHeaders{
		ETag:         source.ETag,
		LastModified: source.LastModified,
	}
	resp, err := f.fetchResponseWithHeaders(ctx, targetURL, accept, cond)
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
	items, err := parse(resp.Body, resp.FinalURL)
	if err != nil {
		errKind := kind
		if errKind == "" {
			errKind = NormalizeSourceKind(source.Kind)
		}
		return res, fmt.Errorf("parse %s source %q: %w", errKind, source.URL, err)
	}
	if source.MaxItems > 0 && len(items) > source.MaxItems {
		items = items[:source.MaxItems]
	}
	res.Items = items
	return res, nil
}

func derivePostTitle(text string, maxChars int) string {
	for _, line := range strings.Split(text, "\n") {
		line = CleanWhitespace(line)
		if line != "" {
			return Truncate(line, maxChars)
		}
	}
	return ""
}

// --- Reddit JSON Adapter ---

// RedditAdapter fetches posts from Reddit public JSON listing endpoints
// (e.g. https://www.reddit.com/r/golang/.json or https://www.reddit.com/r/golang).
type RedditAdapter struct {
	Fetcher *Fetcher
}

func (a *RedditAdapter) Kind() string {
	return SourceKindReddit
}

func (a *RedditAdapter) Fetch(ctx context.Context, source SourceSpec) ([]FeedItem, error) {
	res, err := a.FetchConditional(ctx, source)
	if err != nil {
		return nil, err
	}
	return res.Items, nil
}

func (a *RedditAdapter) FetchConditional(ctx context.Context, source SourceSpec) (FeedFetchResult, error) {
	targetURL, err := normalizeRedditURL(source.URL)
	if err != nil {
		return FeedFetchResult{}, err
	}
	return a.Fetcher.fetchAdapterJSON(ctx, a.Kind(), targetURL, AcceptJSON, source, ParseRedditJSON)
}

func normalizeRedditURL(rawURL string) (string, error) {
	u, err := ValidateHTTPURL(rawURL)
	if err != nil {
		return "", err
	}
	host := strings.ToLower(u.Hostname())
	isRedditHost := host == "reddit.com" || strings.HasSuffix(host, ".reddit.com")
	if isRedditHost {
		if !strings.HasSuffix(strings.ToLower(u.Path), ".json") {
			p := strings.TrimRight(u.Path, "/")
			if p == "" {
				u.Path = "/.json"
			} else {
				u.Path = p + ".json"
			}
		}
		q := u.Query()
		if q.Get("raw_json") == "" {
			q.Set("raw_json", "1")
			u.RawQuery = q.Encode()
		}
	}
	return u.String(), nil
}

type redditListingDoc struct {
	Kind string `json:"kind"`
	Data struct {
		Children []struct {
			Kind string `json:"kind"`
			Data struct {
				Title        string  `json:"title"`
				URL          string  `json:"url"`
				Permalink    string  `json:"permalink"`
				Author       string  `json:"author"`
				Selftext     string  `json:"selftext"`
				SelftextHTML string  `json:"selftext_html"`
				CreatedUTC   float64 `json:"created_utc"`
				Stickied     bool    `json:"stickied"`
			} `json:"data"`
		} `json:"children"`
	} `json:"data"`
}

// ParseRedditJSON parses a Reddit Listing JSON payload into normalized FeedItems.
func ParseRedditJSON(data []byte, baseURL string) ([]FeedItem, error) {
	trimmed := bytes.TrimSpace(stripUTF8BOM(data))
	if len(trimmed) == 0 {
		return nil, errors.New("empty Reddit JSON response")
	}
	var doc redditListingDoc
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return nil, err
	}
	if !strings.EqualFold(doc.Kind, "Listing") && doc.Data.Children == nil {
		return nil, errors.New("unexpected Reddit JSON payload: missing Listing children")
	}
	var base *url.URL
	if baseURL != "" {
		base, _ = url.Parse(baseURL)
	}

	out := make([]FeedItem, 0, len(doc.Data.Children))
	for _, child := range doc.Data.Children {
		if child.Kind != "" && child.Kind != "t3" {
			continue
		}
		post := child.Data
		if post.Stickied {
			continue
		}
		title := CleanWhitespace(html.UnescapeString(post.Title))
		link := resolveHTTPURL(base, html.UnescapeString(post.URL))
		if link == "" {
			link = resolveHTTPURL(base, html.UnescapeString(post.Permalink))
		}
		if title == "" || link == "" {
			continue
		}
		content := CleanWhitespace(html.UnescapeString(post.Selftext))
		if content == "" && strings.TrimSpace(post.SelftextHTML) != "" {
			content = StripHTML(html.UnescapeString(post.SelftextHTML))
		}
		author := strings.TrimSpace(post.Author)
		if author == "[deleted]" || author == "[removed]" {
			author = ""
		}
		var publishedAt time.Time
		if post.CreatedUTC > 0 {
			publishedAt = time.Unix(int64(post.CreatedUTC), 0).UTC()
		}
		out = append(out, FeedItem{
			Title:       title,
			URL:         link,
			Author:      author,
			PublishedAt: publishedAt,
			Excerpt:     Truncate(content, 400),
			Content:     content,
		})
	}
	return out, nil
}

// --- Lemmy JSON Adapter ---

// LemmyAdapter fetches posts from Lemmy HTTP API v3 (/api/v3/post/list) or
// friendly community URLs (https://instance.example/c/community).
type LemmyAdapter struct {
	Fetcher *Fetcher
}

func (a *LemmyAdapter) Kind() string {
	return SourceKindLemmy
}

func (a *LemmyAdapter) Fetch(ctx context.Context, source SourceSpec) ([]FeedItem, error) {
	res, err := a.FetchConditional(ctx, source)
	if err != nil {
		return nil, err
	}
	return res.Items, nil
}

func (a *LemmyAdapter) FetchConditional(ctx context.Context, source SourceSpec) (FeedFetchResult, error) {
	targetURL, err := normalizeLemmyURL(source.URL)
	if err != nil {
		return FeedFetchResult{}, err
	}
	return a.Fetcher.fetchAdapterJSON(ctx, a.Kind(), targetURL, AcceptJSON, source, ParseLemmyJSON)
}

func normalizeLemmyURL(rawURL string) (string, error) {
	u, err := ValidateHTTPURL(rawURL)
	if err != nil {
		return "", err
	}
	trimmedPath := strings.Trim(u.Path, "/")
	parts := strings.Split(trimmedPath, "/")
	if len(parts) >= 2 && strings.EqualFold(parts[0], "c") && parts[1] != "" && !strings.Contains(strings.ToLower(u.Path), "/api/") {
		q := u.Query()
		if q.Get("community_name") == "" {
			q.Set("community_name", parts[1])
		}
		if q.Get("sort") == "" {
			q.Set("sort", "Active")
		}
		u.Path = "/api/v3/post/list"
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}

type lemmyPostListDoc struct {
	Posts []struct {
		Post struct {
			ID        int64  `json:"id"`
			Name      string `json:"name"`
			URL       string `json:"url"`
			Body      string `json:"body"`
			ApID      string `json:"ap_id"`
			Published string `json:"published"`
			Updated   string `json:"updated"`
			Removed   bool   `json:"removed"`
			Deleted   bool   `json:"deleted"`
		} `json:"post"`
		Creator struct {
			Name        string `json:"name"`
			DisplayName string `json:"display_name"`
		} `json:"creator"`
	} `json:"posts"`
}

// ParseLemmyJSON parses a Lemmy /api/v3/post/list JSON payload into normalized FeedItems.
func ParseLemmyJSON(data []byte, baseURL string) ([]FeedItem, error) {
	trimmed := bytes.TrimSpace(stripUTF8BOM(data))
	if len(trimmed) == 0 {
		return nil, errors.New("empty Lemmy JSON response")
	}
	var doc lemmyPostListDoc
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return nil, err
	}
	if doc.Posts == nil {
		return nil, errors.New("unexpected Lemmy JSON payload: missing posts array")
	}
	var base *url.URL
	if baseURL != "" {
		base, _ = url.Parse(baseURL)
	}

	out := make([]FeedItem, 0, len(doc.Posts))
	for _, entry := range doc.Posts {
		p := entry.Post
		if p.Removed || p.Deleted {
			continue
		}
		title := CleanWhitespace(html.UnescapeString(p.Name))
		link := resolveHTTPURL(base, p.URL)
		if link == "" {
			link = resolveHTTPURL(base, p.ApID)
		}
		if link == "" && base != nil && p.ID > 0 {
			link = resolveHTTPURL(base, fmt.Sprintf("/post/%d", p.ID))
		}
		if title == "" || link == "" {
			continue
		}
		author := CleanWhitespace(entry.Creator.DisplayName)
		if author == "" {
			author = strings.TrimSpace(entry.Creator.Name)
		}
		content := StripHTML(p.Body)
		out = append(out, FeedItem{
			Title:       title,
			URL:         link,
			Author:      author,
			PublishedAt: parseFeedTime(p.Published, p.Updated),
			Excerpt:     Truncate(content, 400),
			Content:     content,
		})
	}
	return out, nil
}

// --- GitHub Releases Adapter ---

// GitHubReleasesAdapter fetches repository releases from the GitHub REST API
// (accepting either api.github.com/repos/<owner>/<repo>/releases or github.com/<owner>/<repo>[/releases]).
type GitHubReleasesAdapter struct {
	Fetcher *Fetcher
}

func (a *GitHubReleasesAdapter) Kind() string {
	return SourceKindGitHubReleases
}

func (a *GitHubReleasesAdapter) Fetch(ctx context.Context, source SourceSpec) ([]FeedItem, error) {
	res, err := a.FetchConditional(ctx, source)
	if err != nil {
		return nil, err
	}
	return res.Items, nil
}

func (a *GitHubReleasesAdapter) FetchConditional(ctx context.Context, source SourceSpec) (FeedFetchResult, error) {
	targetURL, err := normalizeGitHubReleasesURL(source.URL)
	if err != nil {
		return FeedFetchResult{}, err
	}
	return a.Fetcher.fetchAdapterJSON(ctx, a.Kind(), targetURL, AcceptGitHubJSON, source, ParseGitHubReleasesJSON)
}

func normalizeGitHubReleasesURL(rawURL string) (string, error) {
	u, err := ValidateHTTPURL(rawURL)
	if err != nil {
		return "", err
	}
	host := strings.ToLower(u.Hostname())
	if host == "github.com" || host == "www.github.com" {
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
			owner := parts[0]
			repo := strings.TrimSuffix(parts[1], ".git")
			if owner != "." && owner != ".." && repo != "" && repo != "." && repo != ".." {
				apiPath := fmt.Sprintf("/repos/%s/%s/releases", owner, repo)
				if len(parts) >= 4 && strings.EqualFold(parts[2], "releases") && strings.EqualFold(parts[3], "latest") {
					apiPath += "/latest"
				}
				apiURL := &url.URL{
					Scheme:   "https",
					Host:     "api.github.com",
					Path:     apiPath,
					RawQuery: u.RawQuery,
				}
				return apiURL.String(), nil
			}
		}
	}
	return u.String(), nil
}

type githubReleaseDoc struct {
	HTMLURL     string `json:"html_url"`
	TagName     string `json:"tag_name"`
	Name        string `json:"name"`
	Body        string `json:"body"`
	Draft       bool   `json:"draft"`
	Prerelease  bool   `json:"prerelease"`
	CreatedAt   string `json:"created_at"`
	PublishedAt string `json:"published_at"`
	Author      struct {
		Login string `json:"login"`
	} `json:"author"`
}

// ParseGitHubReleasesJSON parses either a GitHub releases JSON array or a single /releases/latest object.
func ParseGitHubReleasesJSON(data []byte, baseURL string) ([]FeedItem, error) {
	trimmed := bytes.TrimSpace(stripUTF8BOM(data))
	if len(trimmed) == 0 {
		return nil, errors.New("empty GitHub releases JSON response")
	}

	var releases []githubReleaseDoc
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &releases); err != nil {
			return nil, err
		}
	case '{':
		var single githubReleaseDoc
		if err := json.Unmarshal(trimmed, &single); err != nil {
			return nil, err
		}
		if single.HTMLURL == "" && single.TagName == "" {
			return nil, errors.New("unexpected GitHub release JSON object: missing html_url and tag_name")
		}
		releases = []githubReleaseDoc{single}
	default:
		return nil, errors.New("unexpected GitHub releases JSON payload")
	}

	var base *url.URL
	if baseURL != "" {
		base, _ = url.Parse(baseURL)
	}

	out := make([]FeedItem, 0, len(releases))
	for _, rel := range releases {
		if rel.Draft {
			continue
		}
		title := CleanWhitespace(html.UnescapeString(rel.Name))
		if title == "" {
			title = CleanWhitespace(rel.TagName)
		}
		link := resolveHTTPURL(base, rel.HTMLURL)
		if title == "" || link == "" {
			continue
		}
		content := StripHTML(rel.Body)
		out = append(out, FeedItem{
			Title:       title,
			URL:         link,
			Author:      strings.TrimSpace(rel.Author.Login),
			PublishedAt: parseFeedTime(rel.PublishedAt, rel.CreatedAt),
			Excerpt:     Truncate(content, 400),
			Content:     content,
		})
	}
	return out, nil
}

// --- Mastodon Public Feed Adapter ---

// MastodonAdapter fetches public Mastodon statuses from direct API endpoints
// (/api/v1/accounts/<id>/statuses, /api/v1/timelines/tag/<tag>, /api/v1/timelines/public)
// or friendly profile/tag URLs (https://instance.example/@user, https://instance.example/tags/<tag>).
type MastodonAdapter struct {
	Fetcher *Fetcher
}

func (a *MastodonAdapter) Kind() string {
	return SourceKindMastodon
}

func (a *MastodonAdapter) Fetch(ctx context.Context, source SourceSpec) ([]FeedItem, error) {
	res, err := a.FetchConditional(ctx, source)
	if err != nil {
		return nil, err
	}
	return res.Items, nil
}

func (a *MastodonAdapter) FetchConditional(ctx context.Context, source SourceSpec) (FeedFetchResult, error) {
	if a.Fetcher == nil {
		return FeedFetchResult{}, errors.New("mastodon adapter missing fetcher")
	}
	targetURL, err := resolveMastodonStatusesURL(ctx, a.Fetcher, source.URL)
	if err != nil {
		return FeedFetchResult{}, err
	}
	return a.Fetcher.fetchAdapterJSON(ctx, a.Kind(), targetURL, AcceptJSON, source, ParseMastodonJSON)
}

func resolveMastodonStatusesURL(ctx context.Context, fetcher *Fetcher, rawURL string) (string, error) {
	u, err := ValidateHTTPURL(rawURL)
	if err != nil {
		return "", err
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")

	// Friendly tag URL: https://instance.example/tags/<tag>
	if len(parts) == 2 && strings.EqualFold(parts[0], "tags") && parts[1] != "" && parts[1] != "." && parts[1] != ".." {
		tagURL := &url.URL{
			Scheme:   u.Scheme,
			Host:     u.Host,
			Path:     "/api/v1/timelines/tag/" + parts[1],
			RawQuery: u.RawQuery,
		}
		return tagURL.String(), nil
	}

	// Friendly profile URL: https://instance.example/@username
	if len(parts) == 1 && strings.HasPrefix(parts[0], "@") && len(parts[0]) > 1 {
		acct := strings.TrimPrefix(parts[0], "@")
		lookupQ := url.Values{}
		lookupQ.Set("acct", acct)
		lookupURL := &url.URL{
			Scheme:   u.Scheme,
			Host:     u.Host,
			Path:     "/api/v1/accounts/lookup",
			RawQuery: lookupQ.Encode(),
		}
		resp, err := fetcher.fetchResponse(ctx, lookupURL.String(), AcceptJSON)
		if err != nil {
			return "", fmt.Errorf("mastodon account lookup %q: %w", acct, err)
		}
		var acctDoc struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(stripUTF8BOM(resp.Body)), &acctDoc); err != nil {
			return "", fmt.Errorf("parse mastodon account lookup %q: %w", acct, err)
		}
		id := strings.TrimSpace(acctDoc.ID)
		if id == "" || id == "." || strings.ContainsAny(id, `/\?#`) || strings.Contains(id, "..") {
			return "", fmt.Errorf("mastodon account lookup %q returned invalid account id", acct)
		}
		q := u.Query()
		if q.Get("exclude_replies") == "" {
			q.Set("exclude_replies", "true")
		}
		statusesURL := &url.URL{
			Scheme:   u.Scheme,
			Host:     u.Host,
			Path:     "/api/v1/accounts/" + id + "/statuses",
			RawQuery: q.Encode(),
		}
		return statusesURL.String(), nil
	}

	return u.String(), nil
}

type mastodonStatusDoc struct {
	ID          string             `json:"id"`
	URL         string             `json:"url"`
	URI         string             `json:"uri"`
	CreatedAt   string             `json:"created_at"`
	Content     string             `json:"content"`
	SpoilerText string             `json:"spoiler_text"`
	Account     mastodonAccountDoc `json:"account"`
	Card        *mastodonCardDoc   `json:"card"`
	Reblog      *mastodonStatusDoc `json:"reblog"`
}

type mastodonAccountDoc struct {
	Username    string `json:"username"`
	Acct        string `json:"acct"`
	DisplayName string `json:"display_name"`
}

type mastodonCardDoc struct {
	URL         string `json:"url"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// ParseMastodonJSON parses a Mastodon public statuses JSON array into normalized FeedItems.
func ParseMastodonJSON(data []byte, baseURL string) ([]FeedItem, error) {
	trimmed := bytes.TrimSpace(stripUTF8BOM(data))
	if len(trimmed) == 0 {
		return nil, errors.New("empty Mastodon JSON response")
	}
	if trimmed[0] != '[' {
		return nil, errors.New("unexpected Mastodon JSON payload: expected array of statuses")
	}
	var statuses []mastodonStatusDoc
	if err := json.Unmarshal(trimmed, &statuses); err != nil {
		return nil, err
	}
	var base *url.URL
	if baseURL != "" {
		base, _ = url.Parse(baseURL)
	}

	out := make([]FeedItem, 0, len(statuses))
	for i := range statuses {
		target := &statuses[i]
		if target.Reblog != nil {
			target = target.Reblog
		}
		link := resolveHTTPURL(base, target.URL)
		if link == "" {
			link = resolveHTTPURL(base, target.URI)
		}
		if link == "" {
			continue
		}

		body := StripHTML(target.Content)
		spoiler := CleanWhitespace(html.UnescapeString(target.SpoilerText))
		var cardTitle, cardDesc string
		if target.Card != nil {
			cardTitle = CleanWhitespace(html.UnescapeString(target.Card.Title))
			cardDesc = CleanWhitespace(html.UnescapeString(target.Card.Description))
		}

		var contentParts []string
		if spoiler != "" {
			contentParts = append(contentParts, spoiler)
		}
		if body != "" {
			contentParts = append(contentParts, body)
		}
		if cardTitle != "" && !strings.Contains(strings.ToLower(body), strings.ToLower(cardTitle)) {
			contentParts = append(contentParts, cardTitle)
		}
		if cardDesc != "" && !strings.Contains(strings.ToLower(body), strings.ToLower(cardDesc)) {
			contentParts = append(contentParts, cardDesc)
		}
		content := strings.Join(contentParts, "\n\n")

		var title string
		switch {
		case spoiler != "":
			title = Truncate(spoiler, 120)
		case cardTitle != "":
			title = Truncate(cardTitle, 140)
		default:
			title = derivePostTitle(body, 120)
		}
		if title == "" {
			continue
		}

		author := CleanWhitespace(target.Account.DisplayName)
		if author == "" {
			author = strings.TrimSpace(target.Account.Acct)
		}
		if author == "" {
			author = strings.TrimSpace(target.Account.Username)
		}

		out = append(out, FeedItem{
			Title:       title,
			URL:         link,
			Author:      author,
			PublishedAt: parseFeedTime(target.CreatedAt),
			Excerpt:     Truncate(content, 400),
			Content:     content,
		})
	}
	return out, nil
}

// --- Bluesky Public Feed Adapter ---

// BlueskyAdapter fetches public posts from Bluesky AppView XRPC endpoints
// (app.bsky.feed.getAuthorFeed / app.bsky.feed.getFeed) or friendly profile URLs
// (https://bsky.app/profile/<handle-or-did>).
type BlueskyAdapter struct {
	Fetcher *Fetcher
}

func (a *BlueskyAdapter) Kind() string {
	return SourceKindBluesky
}

func (a *BlueskyAdapter) Fetch(ctx context.Context, source SourceSpec) ([]FeedItem, error) {
	res, err := a.FetchConditional(ctx, source)
	if err != nil {
		return nil, err
	}
	return res.Items, nil
}

func (a *BlueskyAdapter) FetchConditional(ctx context.Context, source SourceSpec) (FeedFetchResult, error) {
	targetURL, err := normalizeBlueskyURL(source.URL)
	if err != nil {
		return FeedFetchResult{}, err
	}
	return a.Fetcher.fetchAdapterJSON(ctx, a.Kind(), targetURL, AcceptJSON, source, ParseBlueskyJSON)
}

func normalizeBlueskyURL(rawURL string) (string, error) {
	u, err := ValidateHTTPURL(rawURL)
	if err != nil {
		return "", err
	}
	host := strings.ToLower(u.Hostname())
	if host == "bsky.app" || host == "www.bsky.app" {
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) == 2 && strings.EqualFold(parts[0], "profile") && parts[1] != "" {
			q := u.Query()
			q.Set("actor", parts[1])
			if q.Get("filter") == "" {
				q.Set("filter", "posts_no_replies")
			}
			apiURL := &url.URL{
				Scheme:   "https",
				Host:     "public.api.bsky.app",
				Path:     "/xrpc/app.bsky.feed.getAuthorFeed",
				RawQuery: q.Encode(),
			}
			return apiURL.String(), nil
		}
		if len(parts) == 4 && strings.EqualFold(parts[0], "profile") && strings.HasPrefix(parts[1], "did:") && strings.EqualFold(parts[2], "feed") && parts[3] != "" {
			q := u.Query()
			q.Set("feed", fmt.Sprintf("at://%s/app.bsky.feed.generator/%s", parts[1], parts[3]))
			apiURL := &url.URL{
				Scheme:   "https",
				Host:     "public.api.bsky.app",
				Path:     "/xrpc/app.bsky.feed.getFeed",
				RawQuery: q.Encode(),
			}
			return apiURL.String(), nil
		}
	}
	return u.String(), nil
}

type blueskyExternalDoc struct {
	URI         string `json:"uri"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

type blueskyEmbedDoc struct {
	External *blueskyExternalDoc `json:"external"`
	Media    *struct {
		External *blueskyExternalDoc `json:"external"`
	} `json:"media"`
}

type blueskyFeedDoc struct {
	Feed []struct {
		Post struct {
			URI    string `json:"uri"`
			Author struct {
				DID         string `json:"did"`
				Handle      string `json:"handle"`
				DisplayName string `json:"displayName"`
			} `json:"author"`
			Record struct {
				Text      string `json:"text"`
				CreatedAt string `json:"createdAt"`
			} `json:"record"`
			Embed     *blueskyEmbedDoc `json:"embed"`
			IndexedAt string           `json:"indexedAt"`
		} `json:"post"`
	} `json:"feed"`
}

// ParseBlueskyJSON parses a Bluesky getAuthorFeed / getFeed JSON response into normalized FeedItems.
func ParseBlueskyJSON(data []byte, baseURL string) ([]FeedItem, error) {
	trimmed := bytes.TrimSpace(stripUTF8BOM(data))
	if len(trimmed) == 0 {
		return nil, errors.New("empty Bluesky JSON response")
	}
	var doc blueskyFeedDoc
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return nil, err
	}
	if doc.Feed == nil {
		return nil, errors.New("unexpected Bluesky JSON payload: missing feed array")
	}
	var base *url.URL
	if baseURL != "" {
		base, _ = url.Parse(baseURL)
	}

	out := make([]FeedItem, 0, len(doc.Feed))
	for _, entry := range doc.Feed {
		post := entry.Post
		var ext *blueskyExternalDoc
		if post.Embed != nil {
			if post.Embed.External != nil {
				ext = post.Embed.External
			} else if post.Embed.Media != nil && post.Embed.Media.External != nil {
				ext = post.Embed.Media.External
			}
		}

		link := blueskyPostWebURL(post.URI, post.Author.Handle, post.Author.DID, base)
		if link == "" && ext != nil {
			link = resolveHTTPURL(base, ext.URI)
		}
		if link == "" {
			continue
		}

		rawText := strings.TrimSpace(post.Record.Text)
		text := CleanWhitespace(rawText)
		var extTitle, extDesc string
		if ext != nil {
			extTitle = CleanWhitespace(ext.Title)
			extDesc = CleanWhitespace(ext.Description)
		}

		var contentParts []string
		if text != "" {
			contentParts = append(contentParts, text)
		}
		if extTitle != "" && !strings.Contains(strings.ToLower(text), strings.ToLower(extTitle)) {
			contentParts = append(contentParts, extTitle)
		}
		if extDesc != "" && !strings.Contains(strings.ToLower(text), strings.ToLower(extDesc)) {
			contentParts = append(contentParts, extDesc)
		}
		content := strings.Join(contentParts, "\n\n")

		title := derivePostTitle(rawText, 120)
		if title == "" && extTitle != "" {
			title = Truncate(extTitle, 140)
		}
		if title == "" {
			continue
		}

		author := CleanWhitespace(post.Author.DisplayName)
		if author == "" {
			author = strings.TrimSpace(post.Author.Handle)
		}
		if author == "" {
			author = strings.TrimSpace(post.Author.DID)
		}

		out = append(out, FeedItem{
			Title:       title,
			URL:         link,
			Author:      author,
			PublishedAt: parseFeedTime(post.Record.CreatedAt, post.IndexedAt),
			Excerpt:     Truncate(content, 400),
			Content:     content,
		})
	}
	return out, nil
}

func blueskyPostWebURL(atURI, handle, did string, base *url.URL) string {
	atURI = strings.TrimSpace(atURI)
	if strings.HasPrefix(atURI, "at://") {
		rest := strings.TrimPrefix(atURI, "at://")
		parts := strings.Split(rest, "/")
		if len(parts) == 3 && parts[0] != "" && parts[1] == "app.bsky.feed.post" && parts[2] != "" {
			actor := strings.TrimSpace(handle)
			if actor == "" {
				actor = strings.TrimSpace(did)
			}
			if actor == "" {
				actor = parts[0]
			}
			rkey := parts[2]
			return fmt.Sprintf("https://bsky.app/profile/%s/post/%s", url.PathEscape(actor), url.PathEscape(rkey))
		}
		return ""
	}
	return resolveHTTPURL(base, atURI)
}
