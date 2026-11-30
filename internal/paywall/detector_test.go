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
