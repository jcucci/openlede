# Curated Paywall-Free Source Directory

OpenLede ships an embedded, paywall-free source directory in [`internal/catalog/sources.yaml`](../internal/catalog/sources.yaml) so users can enable trustworthy newsrooms and open-licensed outlets in one click from `/sources` or during `/onboarding` Step 2.

## Curation & Licensing Criteria

Every source in the embedded catalog must satisfy all of the following:

1. **Reliable official feed**: Uses a direct, publisher-maintained RSS, Atom, or JSON Feed URL (no brittle third-party scrapers or proxy feeds).
2. **Paywall-free**: Must not match `config.Default().Paywall.EffectiveBlockedDomains()` and must pass OpenLede's `paywall.Detector` checks.
3. **Strict open-copy alignment**:
   - `allow_full_copy: true` is set **only** when the source publishes under a permissive open license in `config.Default().Paywall.AllowedCopyLicenses` (`CC-BY-*`, `CC-BY-SA-*`, `CC-BY-ND-4.0`, `CC0-1.0`, `PUBLIC-DOMAIN`) **and** permits automated syndication/caching.
   - Sources whose Creative Commons terms restrict automated wholesale copying (for example, **ProPublica** under `CC-BY-NC-ND-3.0` / "Steal Our Stories") explicitly set `allow_full_copy: false` so OpenLede links cleanly to the original reporting with summaries only.
   - Public broadcasters and reader-funded free newsrooms (NPR, PBS NewsHour, BBC, DW, France 24, Al Jazeera, CBC, ABC Australia, RNZ, The Guardian) leave `license` blank and `allow_full_copy: false`.
4. **Aligned with the interest taxonomy**: Every entry's `topics` values are validated by unit tests against [`internal/catalog/interests.yaml`](../internal/catalog/interests.yaml) so onboarding Step 2 can recommend relevant paywall-free sources automatically.

## Audited Omissions: AP News, Reuters & Live-Check Findings

Users frequently ask about adding **AP News**, **Reuters**, **Wikinews**, or **CBC News**. Every candidate in this catalog is audited against `make verify-catalog`:

| Source | Official Public RSS Status | Paywall / Reliability Status | Catalog Decision |
| --- | --- | --- | --- |
| **AP News** (`apnews.com`) | **Deprecated / removed.** Legacy official RSS endpoints were shut down; programmatic feed access is restricted to the commercial AP Media API. | Web articles are largely free to read, but no official consumer RSS feed exists. Community workarounds (Google News RSS search proxies or third-party HTML scrapers) depend on fragile intermediaries. | **Omitted** from the curated catalog to avoid shipping unofficial or brittle feeds. Users can still add any custom URL manually on `/sources`. |
| **Reuters** (`reuters.com`) | **Deprecated / removed.** Official `feeds.reuters.com` endpoints were retired. | **Paywalled / gated.** `reuters.com` enforces a consumer subscription paywall and strict anti-bot gating that breaks automated article fetching. | **Omitted** from the curated catalog so OpenLede stays paywall-free by default. |
| **Wikinews** (`en.wikinews.org`) | **`Special:NewsFeed` returns HTTP 404.** Native `Special:RecentChanges` for main-namespace articles currently yields 0 recent articles. | Open-licensed (`CC-BY-2.5`), but the feed endpoint is currently broken/empty. | **Omitted** until a reliable published-articles feed returns; replaced with active CC-BY outlets (**Our World in Data**, **The Public Domain Review**, **The Conversation**, **Global Voices**, **Wikimedia Diff**, **EFF Deeplinks**, **Fedora Magazine**). |
| **CBC News** (`cbc.ca`) | Official RSS exists at `cbc.ca/webfeed/rss/rss-topstories`, but Akamai edge rules reset/tarpit OpenLede's default aggregator `User-Agent`. | Free to read in a browser, but fails automated ingestion with OpenLede's default config. | **Omitted**; **Global News (Canada)** and **The Tyee** provide live-verified, paywall-free Canadian coverage instead. |
| **MLB Trade Rumors** (`mlbtraderumors.com`) | Active WordPress RSS (`/feed`). | Main feed occasionally injects "Front Office" subscriber-only chat/posts tagged `isAccessibleForFree=false`. | **Omitted** in favor of 100% paywall-free **ESPN (MLB)** and **CBS Sports (MLB)**. |

Instead of AP News and Reuters, the curated directory includes live-verified, paywall-free public broadcasters, open newsrooms, US sports desks, and independent tech publications.

## Live Catalog Verification

Unit tests (`go test ./internal/catalog`) run completely offline and validate schema integrity, URL validity, normalized URL uniqueness, topic references, blocked-domain exclusion, and `allow_full_copy` license alignment.

To run the opt-in live network check against every feed URL in `sources.yaml` (verifying reachability, clean feed parsing, and `paywall.Detector` checks on sampled articles):

```bash
make verify-catalog
```

To verify a subset of sources by ID, name, or URL substring:

```bash
OPENLEDE_VERIFY_SOURCE=npr,bbc,wikinews make verify-catalog
```
