# Curating Hierarchical Interests & Paywall-Free Sources

## How OpenLede Scores Hierarchical Interests

Understanding the matcher (`internal/topics/matcher.go`) makes it straightforward to tune an interest tree without trial-and-error guesswork:

- **Depth specificity multiplier:** `1.0 + 0.4 * (depth - 1)`
  - Depth 1 (top-level): `1.0x`
  - Depth 2 (child): `1.4x`
  - Depth 3 (grandchild): `1.8x`
- **Keyword scoring per matched term:**
  - Title match: `2.5 * weight * specificity`
  - Body/excerpt match (if not already matched in title): `1.0 * weight * specificity`
- **Multi-node bonus:** Matching multiple related nodes (e.g., parent + specific child) adds `+0.35` per additional matched node.
- **Exclusions (`exclude`):**
  - If an `exclude` term appears in the **title**, that node and its entire subtree are vetoed.
  - If an `exclude` term appears only in the **body**, that branch is vetoed *unless* the node or a descendant explicitly matches a keyword in the title.
- **Optional semantic scoring (when `embeddings.enabled: true`):**
  - Cosine similarity `>= embeddings.topic_threshold` (default `0.62`) adds `[1.0, 2.0] * weight * specificity`, so semantic matches pass `min_relevance_score: 1.0` while explicit title keywords (`2.5x`) still outrank them.
- **Unmatched articles:** If the interest tree has at least one interest and `edition.include_general_match` is `false` (default), articles with score `< edition.min_relevance_score` (`1.0`) are excluded. If the interest tree is empty, all articles match `"General"` with score `1.0`.

### Interest Tree Design Guidelines

1. **Keep depth at 2–3 levels** with monotonic weights (for example `1.0` → `1.4` → `2.0`).
2. **Avoid overly generic single-word keywords** at the top level (e.g., `"apple"`, `"go"`, `"ai"`, `"cloud"`) that match unrelated stories; prefer phrases (`"golang"`, `"go release"`, `"apple silicon"`, `"self-hosted"`).
3. **Use `exclude` proactively** wherever topics share terminology:
   ```yaml
   interests:
     - name: "Sports"
       keywords: ["world cup", "championship", "test match"]
       weight: 1.0
       children:
         - name: "Rugby"
           keywords: ["rugby", "rugby union", "six nations", "super rugby"]
           exclude: ["rugby league", "nrl"]
           weight: 1.4
           children:
             - name: "NZ All Blacks"
               keywords: ["all blacks", "new zealand rugby", "bledisloe"]
               weight: 2.0
   ```
4. **Disabled branches (`Enabled: false` via `/interests`)** skip both the node and its descendants cleanly, making it easy to pause seasonal topics (e.g., sports off-season or conferences) without deleting them.

---

## Supported Source Kinds & URL Formats

Set `kind` in `config.yaml`, via `-kind` in `openlede source add`, or in the Web UI `/sources`.

| `kind` | What It Fetches | Accepted URL Formats |
|---|---|---|
| `auto` *(default)* | RSS, Atom, or JSON Feed (`rss`, `atom`, `jsonfeed`). Also performs HTML `<link rel="alternate">` feed auto-discovery when added via Web UI `/sources` or `openlede source add`. | Direct feed URL or a plain website homepage URL (for auto-discovery). |
| `reddit` | Public Reddit JSON listing endpoints. | `https://www.reddit.com/r/<subreddit>` or `https://www.reddit.com/r/<subreddit>/.json` |
| `lemmy` | Lemmy HTTP API v3 community posts. | Friendly URL `https://<instance>/c/<community>` (auto-normalized to `/api/v3/post/list?community_name=<community>&sort=Active`) or direct `/api/v3/post/list` URL. |
| `github-releases` | GitHub repository releases via GitHub REST API (skips drafts). | `https://github.com/<owner>/<repo>`, `https://github.com/<owner>/<repo>/releases`, `https://github.com/<owner>/<repo>/releases/latest`, or `https://api.github.com/repos/<owner>/<repo>/releases`. |
| `mastodon` | Public Mastodon account or hashtag timelines. | `https://<instance>/@<username>`, `https://<instance>/tags/<tag>`, or direct `/api/v1/accounts/<id>/statuses`, `/api/v1/timelines/tag/<tag>`, `/api/v1/timelines/public`. |
| `bluesky` | Public Bluesky author or custom generator feeds via AppView XRPC. | `https://bsky.app/profile/<handle-or-did>` (defaults to `filter=posts_no_replies`), `https://bsky.app/profile/<did>/feed/<rkey>`, or direct `https://public.api.bsky.app/xrpc/...`. |

### Practical Source Curation Tips

- **Start with 10–20 high-signal sources** spanning the user's top-level topics rather than importing dozens of noisy feeds at once.
- **Validate URLs before or during setup:** Prefer `openlede source add -url "<url>"` (which runs SSRF-safe validation, auto-discovery, and title extraction) or inspect feed output after a single `openlede ingest` pass.
- **Note GitHub API rate limits:** Unauthenticated GitHub REST API requests are rate-limited (~60/hour per IP); OpenLede uses conditional GET (`ETag` / `Last-Modified` → HTTP 304) to minimize quota usage, so avoid adding dozens of `github-releases` sources on a tight polling interval (a daily `run_at` or `6h` interval works well).
- **Note Reddit rate limiting:** Public Reddit `.json` endpoints can occasionally rate-limit datacenter IPs or aggressive user agents; monitor `/sources` health status after the first few runs.

---

## Paywall Avoidance & Content Licensing

- **Built-in blocked paywall domains** (automatically skipped):
  `wsj.com`, `ft.com`, `nytimes.com`, `economist.com`, `bloomberg.com`, `washingtonpost.com`, `thetimes.co.uk`, `telegraph.co.uk`, `theathletic.com`, `barrons.com`, `businessinsider.com`, `newyorker.com`, `theatlantic.com`, `wired.com`.
- **Extending the blocklist:**
  - In `config.yaml`: use `paywall.extra_blocked_domains` (appends to defaults without replacing them; setting `paywall.blocked_domains` overrides the default list).
  - At runtime: manage custom blocked domains on `/sources` or click **Mark paywalled** on any story page (`/stories/{id}`).
- **Live HTML heuristics:** When `ingest.fetch_article_pages: true`, OpenLede also checks HTTP 402, `schema.org` `isAccessibleForFree: false`, locked meta tags, and common paywall body phrases.
- **Full-text caching (`allow_full_copy`):**
  - Default `allowed_copy_licenses`: `CC-BY-4.0`, `CC-BY-3.0`, `CC-BY-2.5`, `CC-BY-SA-4.0`, `CC-BY-SA-3.0`, `CC-BY-ND-4.0`, `CC0-1.0`, `PUBLIC-DOMAIN`, `MIT`, `APACHE-2.0`.
  - Only set `license` + `allow_full_copy: true` for sources explicitly published under one of those open licenses (for example, Wikinews `CC-BY-2.5` or The Conversation `CC-BY-ND-4.0`).

---

## Seeding vs. Syncing & OPML Workflows

- **First-boot seeding (`SeedFromConfig`):** Runs only once when `meta.config_seeded` is not `'1'`. After that, container restarts never overwrite edits made in the Web UI.
- **Re-syncing YAML (`openlede sync-config`):** Upserts all `sources` and `interests` from `config.yaml` into SQLite. It **does not delete** sources or interests that exist in SQLite but were removed from YAML.
  - To remove old starter items after syncing: delete or pause them in `/sources` and `/interests`.
  - To start completely fresh from a new `config.yaml` during initial testing: stop containers, remove the SQLite volume/file, and boot again.
- **OPML portability:**
  - Export current sources anytime via Web UI `GET /sources/export.opml` or CLI `openlede source export -out sources.opml`.
  - Import an OPML file from another RSS reader via Web UI `/sources` or CLI `openlede source import -file feeds.opml`.
