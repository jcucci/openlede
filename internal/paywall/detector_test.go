package paywall

import (
	"strings"
	"testing"
)

func TestDetector(t *testing.T) {
	d := NewDetector([]string{"nytimes.com", "wsj.com"}, []string{"CC-BY-4.0", "CC0-1.0"})

	if !d.IsBlockedURL("https://www.nytimes.com/2026/11/29/world/story.html") {
		t.Error("expected nytimes.com to be blocked")
	}
	if !d.IsBlockedURL("https://nytimes.com./2026/11/29/world/story.html") {
		t.Error("expected trailing-dot nytimes.com. to be blocked")
	}
	if !d.IsBlockedURL("https://sports.wsj.com/article") {
		t.Error("expected subdomain of wsj.com to be blocked")
	}
	if d.IsBlockedURL("https://www.rnz.co.nz/news/sport/123") {
		t.Error("expected rnz.co.nz to be allowed")
	}

	// Reversed <meta> attribute order (content before property) must still be caught.
	res := d.Analyze("https://example.com/locked", 200, `<html><head><meta content="locked" property="article:content_tier"></head><body><p>Preview</p></body></html>`, "", false)
	if res.Status != StatusPaywalled {
		t.Errorf("expected paywalled via reversed meta tag, got %q", res.Status)
	}

	// JSON-LD @graph isAccessibleForFree: false.
	res = d.Analyze("https://example.com/a", 200, `<script type="application/ld+json">{"@graph":[{"@type":"NewsArticle","isAccessibleForFree": false}]}</script><p>Teaser</p>`, "", false)
	if res.Status != StatusPaywalled {
		t.Errorf("expected paywalled via JSON-LD @graph, got %q", res.Status)
	}

	// HTTP 403 must be StatusUnknown (not conflated with confirmed paywall).
	res = d.Analyze("https://example.com/403", 403, "", "", false)
	if res.Status != StatusUnknown {
		t.Errorf("expected StatusUnknown on 403, got %q", res.Status)
	}

	// Copyrighted article mentioning a CC Wikimedia photo credit (without rel="license") must NOT allow full copy!
	bodyWithPhotoCC := `<html><body><article>
<picture><img src="a.jpg" alt="photo"></picture>
<p>This copyrighted journalism article embeds a photo credited under <a href="https://creativecommons.org/licenses/by/4.0/">CC BY 4.0</a>.</p>
</article><footer>Already a subscriber? Sign in here.</footer></body></html>`
	res = d.Analyze("https://example.com/copyrighted", 200, bodyWithPhotoCC, "", false)
	if res.Status != StatusFree {
		t.Errorf("expected free (footer paywall text must not false-positive), got %q (%s)", res.Status, res.Reason)
	}
	if res.AllowCopy {
		t.Errorf("expected AllowCopy=false for non-rel=license CC link inside article prose, got license=%q", res.License)
	}
	if strings.Contains(res.ExtractedText, "a.jpg") {
		t.Errorf("expected <picture> not to be matched as <p>: %q", res.ExtractedText)
	}

	// Explicit <a rel="license"> CC-BY-4.0 permits local copy.
	res = d.Analyze("https://example.org/open", 200, `<article><p>Open reporting paragraph with enough text to pass extraction cleanly and reliably.</p></article><footer><a rel="license" href="https://creativecommons.org/licenses/by/4.0/">CC BY 4.0</a></footer>`, "", false)
	if res.Status != StatusFree || !res.AllowCopy || res.License != "CC-BY-4.0" {
		t.Errorf("expected CC-BY-4.0 allow copy, got %+v", res)
	}
}

func TestNormalizeDomainAndMerging(t *testing.T) {
	validCases := []struct {
		in   string
		want string
	}{
		{"example.com", "example.com"},
		{"  WWW.Example.COM.  ", "example.com"},
		{"https://www.nytimes.com/2026/12/04/world/story.html?ref=hp", "nytimes.com"},
		{"http://sub.wsj.com:8443/article", "sub.wsj.com"},
		{"news.example.co.uk/section/tech", "news.example.co.uk"},
		{"www.com", "www.com"},
		{"127.0.0.1", "127.0.0.1"},
		{"http://127.0.0.1:8080/post", "127.0.0.1"},
	}
	for _, tc := range validCases {
		got, err := NormalizeDomain(tc.in)
		if err != nil {
			t.Errorf("NormalizeDomain(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeDomain(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalidCases := []string{
		"",
		"   ",
		"com",
		"com.",
		"www.",
		".example.com",
		"example..com",
		"-bad.com",
		"bad-.com",
		"bad_host.com",
		"bad host.com",
		"javascript:alert(1)",
		"ftp://example.com/file",
		"https://user:pass@example.com/path",
		"*.example.com",
	}
	for _, in := range invalidCases {
		if got, err := NormalizeDomain(in); err == nil {
			t.Errorf("NormalizeDomain(%q) = %q, expected error", in, got)
		}
	}

	// URLMatchesDomain must match exact & subdomains but not suffix-collision or path mentions.
	if !URLMatchesDomain("https://www.example.com/story", "example.com") {
		t.Error("expected www.example.com to match example.com")
	}
	if !URLMatchesDomain("https://sports.example.com/story", "example.com") {
		t.Error("expected subdomain sports.example.com to match example.com")
	}
	if URLMatchesDomain("https://notexample.com/story", "example.com") {
		t.Error("expected notexample.com NOT to match example.com")
	}
	if URLMatchesDomain("https://good.org/about/example.com", "example.com") {
		t.Error("expected path mention NOT to match example.com")
	}

	// NewDetector and WithAdditionalBlockedDomains must normalize URL entries and ignore invalid/bare-TLD entries.
	base := NewDetector([]string{"https://www.wsj.com/markets", "com", "not a domain"}, []string{"CC-BY-4.0"})
	if !base.IsBlockedURL("https://wsj.com/1") {
		t.Error("NewDetector must normalize URL-formatted config entries")
	}
	if base.IsBlockedURL("https://open.com/article") {
		t.Error("NewDetector must ignore invalid bare-TLD entries like 'com'")
	}

	merged := base.WithAdditionalBlockedDomains([]string{"paywalled.example.com", "https://www.locked.example.org/a", "org", "bad host"})
	if base.IsBlockedURL("https://paywalled.example.com/1") {
		t.Error("base detector must remain immutable")
	}
	if !merged.IsBlockedURL("https://wsj.com/1") {
		t.Error("merged detector must retain base config domain")
	}
	if !merged.IsBlockedURL("https://news.paywalled.example.com/1") {
		t.Error("merged detector must block custom domain and its subdomains")
	}
	if !merged.IsBlockedURL("https://locked.example.org/2") {
		t.Error("merged detector must normalize extra domains")
	}
	if merged.IsBlockedURL("https://open.org/article") {
		t.Error("WithAdditionalBlockedDomains must ignore invalid bare-TLD entries like 'org'")
	}
	if !merged.IsCopyAllowed("CC-BY-4.0") {
		t.Error("merged detector must retain allowedCopyLicenses")
	}

	// NormalizeDomains deduplicates and sorts.
	normed := NormalizeDomains([]string{"www.wsj.com", "FT.COM.", "wsj.com", "invalid"})
	if len(normed) != 2 || normed[0] != "ft.com" || normed[1] != "wsj.com" {
		t.Errorf("NormalizeDomains = %v, want [ft.com wsj.com]", normed)
	}
}
