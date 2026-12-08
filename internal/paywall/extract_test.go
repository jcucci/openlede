package paywall

import (
	"strings"
	"testing"
)

func TestExtractReadableArticleStructuredContent(t *testing.T) {
	rawHTML := `<!doctype html>
<html>
<head>
  <title>Clean Energy Breakthrough — Example Daily</title>
  <meta name="author" content="By Elena Vance">
  <script type="application/ld+json">
    {"@context":"https://schema.org","@type":"NewsArticle","headline":"Clean Energy Breakthrough","author":{"@type":"Person","name":"Elena Vance"}}
  </script>
  <style>.ad-slot { display: block; }</style>
</head>
<body>
  <header class="site-header">
    <nav><a href="/">Home</a> <a href="/world">World</a> <a href="/tech">Tech</a></nav>
  </header>
  <main>
    <article class="article-body">
      <header>
        <h1>Clean Energy Breakthrough</h1>
        <p class="article-byline">By Elena Vance</p>
      </header>

      <div class="ad-slot"><p>Advertisement: Buy widgets today and save fifty percent!</p></div>

      <p>Researchers announced a major milestone in <a href="https://example.org/grid">grid-scale storage</a> today, cutting round-trip losses across regional substations.</p>

      <h2>How the New Cell Works</h2>
      <p>Unlike legacy lithium installations, the iron-air architecture relies on abundant materials and modular enclosures built for multi-day weather events.</p>

      <blockquote>
        <p>This marks the first time utility planners can store wind output for four consecutive cloudy days at competitive cost.</p>
      </blockquote>

      <h3>Key Deployment Milestones</h3>
      <ul>
        <li>Pilot installation reached 100 megawatt-hours of continuous output during winter trials.</li>
        <li>Manufacturing partners committed to domestic assembly lines starting next spring.</li>
      </ul>

      <ol>
        <li>Complete regional interconnection safety reviews.</li>
        <li>Commission three municipal substations before autumn peak demand.</li>
      </ol>

      <div class="related-articles">
        <h2>Related Stories</h2>
        <ul>
          <li><a href="/story-1">Grid modernization outlook</a></li>
          <li><a href="/story-2">Solar tariffs explained</a></li>
          <li><a href="/story-3">Battery recycling standards</a></li>
        </ul>
      </div>

      <div class="share-buttons"><a href="#share">Share this article</a></div>
      <div hidden><p>Hidden tracking text that should never appear in reader output.</p></div>
      <div style="display: none"><p>Invisible promo text that must be stripped.</p></div>
      <script>window.evil = "inline script payload";</script>

      <h2>More From Example Daily</h2>
    </article>

    <aside class="sidebar">
      <p>Most Popular: Ten stories you missed this week across global markets.</p>
    </aside>
  </main>
  <footer>
    <p>Already a subscriber? Sign in to manage your account.</p>
  </footer>
</body>
</html>`

	article := ExtractReadableArticle(rawHTML)

	if article.Title != "Clean Energy Breakthrough" {
		t.Errorf("Title = %q, want %q", article.Title, "Clean Energy Breakthrough")
	}
	if article.Byline != "Elena Vance" {
		t.Errorf("Byline = %q, want %q", article.Byline, "Elena Vance")
	}
	if !article.HasReadableContent() {
		t.Fatalf("expected HasReadableContent() = true, got blocks=%+v", article.Blocks)
	}

	// Expected blocks in order:
	// 0: paragraph ("Researchers announced...")
	// 1: heading L2 ("How the New Cell Works")
	// 2: paragraph ("Unlike legacy...")
	// 3: blockquote ("This marks the first time...")
	// 4: heading L3 ("Key Deployment Milestones")
	// 5: unordered list (2 items)
	// 6: ordered list (2 items)
	// Notice: duplicate <h1>, byline, ad-slot, related-articles, share-buttons, hidden divs, script,
	// sidebar, footer, and trailing orphan heading "More From Example Daily" must all be stripped.
	if len(article.Blocks) != 7 {
		t.Fatalf("got %d blocks, want 7:\n%+v", len(article.Blocks), article.Blocks)
	}

	if article.Blocks[0].Kind != BlockParagraph || !strings.Contains(article.Blocks[0].Text, "grid-scale storage today,") {
		t.Errorf("block[0] unexpected (check inline link spacing): %+v", article.Blocks[0])
	}
	if article.Blocks[1].Kind != BlockHeading || article.Blocks[1].Level != 2 || article.Blocks[1].Text != "How the New Cell Works" {
		t.Errorf("block[1] unexpected: %+v", article.Blocks[1])
	}
	if article.Blocks[2].Kind != BlockParagraph || !strings.Contains(article.Blocks[2].Text, "iron-air architecture") {
		t.Errorf("block[2] unexpected: %+v", article.Blocks[2])
	}
	if article.Blocks[3].Kind != BlockBlockquote || !strings.Contains(article.Blocks[3].Text, "four consecutive cloudy days") {
		t.Errorf("block[3] unexpected: %+v", article.Blocks[3])
	}
	if article.Blocks[4].Kind != BlockHeading || article.Blocks[4].Level != 3 || article.Blocks[4].Text != "Key Deployment Milestones" {
		t.Errorf("block[4] unexpected: %+v", article.Blocks[4])
	}
	if article.Blocks[5].Kind != BlockList || article.Blocks[5].Ordered || len(article.Blocks[5].Items) != 2 {
		t.Errorf("block[5] unexpected unordered list: %+v", article.Blocks[5])
	}
	if article.Blocks[6].Kind != BlockList || !article.Blocks[6].Ordered || len(article.Blocks[6].Items) != 2 {
		t.Errorf("block[6] unexpected ordered list: %+v", article.Blocks[6])
	}

	plain := article.PlainText()
	for _, forbidden := range []string{
		"Buy widgets today",
		"Grid modernization outlook",
		"Share this article",
		"Hidden tracking text",
		"Invisible promo text",
		"inline script payload",
		"Most Popular",
		"Already a subscriber",
		"More From Example Daily",
	} {
		if strings.Contains(plain, forbidden) {
			t.Errorf("extracted text must not contain boilerplate %q; got:\n%s", forbidden, plain)
		}
	}
}

func TestExtractReadableArticleBylineSources(t *testing.T) {
	t.Run("DOM rel=author", func(t *testing.T) {
		doc := `<html><body><article>
			<div class="meta"><a rel="author" href="/authors/sam">Samira Patel</a></div>
			<p>Independent engineers published open benchmarks measuring compiler throughput across three architectures.</p>
		</article></body></html>`
		got := ExtractReadableArticle(doc)
		if got.Byline != "Samira Patel" {
			t.Errorf("Byline = %q, want %q", got.Byline, "Samira Patel")
		}
	})

	t.Run("JSON-LD multiple authors", func(t *testing.T) {
		doc := `<html><head><script type="application/ld+json">{"@type":"Article","author":[{"name":"Alice Chen"},{"name":"Bob Diaz"}]}</script></head>
		<body><article><p>A detailed collaborative investigation into municipal fiber deployments and open-access networks.</p></article></body></html>`
		got := ExtractReadableArticle(doc)
		if got.Byline != "Alice Chen, Bob Diaz" {
			t.Errorf("Byline = %q, want %q", got.Byline, "Alice Chen, Bob Diaz")
		}
	})

	t.Run("ignores URL-only meta author", func(t *testing.T) {
		doc := `<html><head><meta property="article:author" content="https://example.org/profile/123"></head>
		<body><article><span class="byline">Written by Marcus Cole</span><p>Open-source maintainers released a long-term support version focused on memory safety.</p></article></body></html>`
		got := ExtractReadableArticle(doc)
		if got.Byline != "Marcus Cole" {
			t.Errorf("Byline = %q, want %q", got.Byline, "Marcus Cole")
		}
	})
}

func TestExtractReadableArticleEmptyAndJSShells(t *testing.T) {
	cases := []struct {
		name string
		html string
	}{
		{"empty", ""},
		{"nav-only", `<html><body><nav><a href="/">Home</a><a href="/news">News</a></nav><footer>Copyright 2026</footer></body></html>`},
		{"spa-shell", `<html><body><div id="root"><p>Please enable JavaScript to view this article.</p></div><script>bootApp()</script></body></html>`},
		{"link-farm-only", `<html><body><main><ul><li><a href="/1">Link One</a></li><li><a href="/2">Link Two</a></li><li><a href="/3">Link Three</a></li></ul></main></body></html>`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			art := ExtractReadableArticle(tc.html)
			if art.HasReadableContent() {
				t.Errorf("%s: expected HasReadableContent() = false, got blocks=%+v", tc.name, art.Blocks)
			}
		})
	}
}

func TestDetectorAnalyzeCatchesInArticlePaywallGate(t *testing.T) {
	d := NewDetector(nil, nil)
	paywallHTML := `<html><body><article>
		<h1>Exclusive Investigation</h1>
		<p>This opening teaser paragraph is long enough to look like a real story introduction for readers.</p>
		<div class="paywall-gate subscribe-box">
			<p>Subscribe to continue reading this exclusive report and unlock full archive access.</p>
		</div>
	</article></body></html>`

	res := d.Analyze("https://example.org/exclusive", 200, paywallHTML, "", false)
	if res.Status != StatusPaywalled {
		t.Errorf("expected StatusPaywalled for in-article paywall-gate, got %q (reason=%q)", res.Status, res.Reason)
	}

	dialogPaywallHTML := `<html><body><article>
		<h1>Exclusive Modal Report</h1>
		<p>This opening teaser paragraph is long enough to look like a real story introduction for readers.</p>
		<dialog open><p>Subscribe to continue reading this exclusive report.</p></dialog>
	</article></body></html>`
	dialogRes := d.Analyze("https://example.org/dialog-exclusive", 200, dialogPaywallHTML, "", false)
	if dialogRes.Status != StatusPaywalled {
		t.Errorf("expected StatusPaywalled for <dialog> paywall gate, got %q (reason=%q)", dialogRes.Status, dialogRes.Reason)
	}
}

func TestExtractReadableArticleFallbackBRParagraphs(t *testing.T) {
	rawHTML := `<html><body><main><div class="post-content">
		First paragraph written in legacy HTML without paragraph tags but with plenty of substantive prose for readers.<br>
		<br>
		Second paragraph separated by newline-spaced double line breaks so the fallback extractor splits it cleanly.
	</div></main></body></html>`

	art := ExtractReadableArticle(rawHTML)
	if !art.HasReadableContent() {
		t.Fatalf("expected fallback extraction to succeed, got %+v", art)
	}
	if len(art.Blocks) != 2 {
		t.Fatalf("expected 2 fallback paragraphs, got %d: %+v", len(art.Blocks), art.Blocks)
	}
}

func TestExtractReadableArticleTokenBoundaryNoiseClasses(t *testing.T) {
	// Classes like "lead-content", "thread-content", "read-container", "head-wrapper"
	// contain substrings "ad-content"/"ad-container"/"ad-wrapper" and must NOT be stripped.
	rawHTML := `<html><body><main class="read-container">
		<div class="head-wrapper"><div class="lead-content">
			<p>Lead paragraph inside lead-content must be preserved in full for readers.</p>
		</div></div>
		<div class="thread-content">
			<p>Second paragraph inside thread-content must also remain intact without false-positive stripping.</p>
		</div>
		<div class="ad-content"><p>Actual ad-content box must still be stripped cleanly.</p></div>
		<div class="ad-wrapper"><p>Actual ad-wrapper box must also be stripped cleanly.</p></div>
	</main></body></html>`

	art := ExtractReadableArticle(rawHTML)
	plain := art.PlainText()
	if !strings.Contains(plain, "Lead paragraph inside lead-content") {
		t.Errorf("lead-content was falsely stripped; got:\n%s", plain)
	}
	if !strings.Contains(plain, "Second paragraph inside thread-content") {
		t.Errorf("thread-content was falsely stripped; got:\n%s", plain)
	}
	if strings.Contains(plain, "Actual ad-content") || strings.Contains(plain, "Actual ad-wrapper") {
		t.Errorf("real ad-content/ad-wrapper should be stripped; got:\n%s", plain)
	}
}

func TestExtractReadableArticlePrefersInnerArticleOverOuterWrapper(t *testing.T) {
	rawHTML := `<html><body>
		<div class="page-content">
			<div class="hero-blurb"><p>Unrelated homepage hero callout announcing a webinar series next month for enterprise buyers.</p></div>
			<article>
				<p>Primary article opening paragraph covering municipal water infrastructure upgrades across the valley.</p>
				<p>Second paragraph detailing transparent engineering benchmarks and public budget allocations for next year.</p>
			</article>
			<section class="other-card"><p>Unrelated sibling card summarizing another story on the site that should not be mixed in.</p></section>
		</div>
	</body></html>`

	art := ExtractReadableArticle(rawHTML)
	plain := art.PlainText()
	if !strings.Contains(plain, "municipal water infrastructure") || !strings.Contains(plain, "public budget allocations") {
		t.Fatalf("expected inner <article> content, got:\n%s", plain)
	}
	if strings.Contains(plain, "Unrelated homepage hero") || strings.Contains(plain, "Unrelated sibling card") {
		t.Errorf("outer wrapper sibling prose leaked into extracted article:\n%s", plain)
	}
}

func TestExtractReadableArticleStripsNPREmbedAndAudioWidgets(t *testing.T) {
	rawHTML := `<!doctype html>
<html>
<head><title>Ocean Currents Study — NPR</title></head>
<body>
  <main>
    <article class="storytext">
      <h1>Ocean Currents Shift Faster Than Projected</h1>

      <div id="primaryaudio" class="bucketwrap resaudio">
        <div class="audio-module">
          <h2 class="audio-module-title">Listen to the story</h2>
          <div class="audio-module-tools">
            <button class="audio-module-tools-toggle">Toggle more options</button>
            <ul class="audio-module-more-tools">
              <li class="audio-tool audio-tool-download"><a href="https://ondemand.npr.org/audio.mp3">Download</a></li>
              <li class="audio-tool audio-tool-embed">
                <button>Embed</button>
                <div class="audio-embed-overlay">
                  <label class="embed-label">
                    <span class="embed-label-text">Embed</span>
                    <b class="embed-url">
                      <input type="text" value='<iframe src="https://www.npr.org/player/embed/nx-s1-6068029/nx-s1-10034242" width="100%" height="290" frameborder="0" scrolling="no" title="NPR embedded audio player">' readonly>
                    </b>
                  </label>
                  <code class="embed-code">&lt;iframe src="https://www.npr.org/player/embed/nx-s1-6068029/nx-s1-10034242" width="100%" height="290" frameborder="0" scrolling="no" title="NPR embedded audio player"&gt;&lt;/iframe&gt;</code>
                </div>
              </li>
              <li class="audio-tool audio-tool-transcript"><a href="#transcript">Transcript</a></li>
            </ul>
          </div>
        </div>
      </div>

      <iframe src="https://www.npr.org/player/embed/nx-s1-6068029/nx-s1-10034242" width="100%" height="290">Fallback audio player text.</iframe>
      <p>Download Embed &lt;iframe src="https://www.npr.org/player/embed/nx-s1-6068029/nx-s1-10034242" width="100%" height="290" frameborder="0" scrolling="no" title="NPR embedded audio player"&gt;</p>

      <p>Oceanographers analyzing two decades of buoy measurements found accelerating shifts in North Atlantic circulation patterns this winter.</p>
      <p>The consortium invited universities to download the raw telemetry archive and embed interactive current maps in classroom curricula.</p>
      <p>Lead researchers noted additional sensor arrays will deploy next autumn.<span class="embed-code">&lt;iframe src="https://www.npr.org/player/embed/inline"&gt;&lt;/iframe&gt;</span></p>
    </article>
  </main>
</body>
</html>`

	art := ExtractReadableArticle(rawHTML)
	if !art.HasReadableContent() {
		t.Fatalf("expected readable content, got %+v", art)
	}
	plain := art.PlainText()
	readable := ExtractReadableText(rawHTML)

	for label, text := range map[string]string{"PlainText": plain, "ExtractReadableText": readable} {
		for _, forbidden := range []string{
			"<iframe",
			"&lt;iframe",
			"npr.org/player/embed",
			"NPR embedded audio player",
			"Download Embed",
			"Toggle more options",
			"Fallback audio player text",
			"Listen to the story",
		} {
			if strings.Contains(text, forbidden) {
				t.Errorf("%s leaked embed/widget boilerplate %q:\n%s", label, forbidden, text)
			}
		}
		if !strings.Contains(text, "North Atlantic circulation patterns") {
			t.Errorf("%s missing lead paragraph:\n%s", label, text)
		}
		if !strings.Contains(text, "download the raw telemetry archive and embed interactive current maps") {
			t.Errorf("%s falsely stripped legitimate prose mentioning download/embed:\n%s", label, text)
		}
		if !strings.Contains(text, "additional sensor arrays will deploy next autumn.") {
			t.Errorf("%s missing paragraph adjacent to inline embed-code:\n%s", label, text)
		}
	}
}

func TestExtractReadableTextRawFallbackStripsEmbeds(t *testing.T) {
	// Minimal HTML without <p> tags that triggers raw/fallback extraction.
	rawHTML := `<html><body><main>
		<textarea>&lt;iframe src="https://www.npr.org/player/embed/1"&gt;&lt;/iframe&gt;</textarea>
		<iframe src="https://www.npr.org/player/embed/2">Iframe fallback</iframe>
		<div>Download Embed &lt;iframe src="https://www.npr.org/player/embed/3" width="100%" height="290"&gt; City transit planners finalized the electric bus depot schedule for spring.</div>
	</main></body></html>`

	got := ExtractReadableText(rawHTML)
	if strings.Contains(strings.ToLower(got), "iframe") || strings.Contains(got, "Download Embed") {
		t.Errorf("ExtractReadableText fallback leaked embed markup: %q", got)
	}
	if !strings.Contains(got, "electric bus depot schedule for spring.") {
		t.Errorf("ExtractReadableText fallback lost article prose: %q", got)
	}
}
