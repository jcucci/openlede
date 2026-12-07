# OpenLede Architecture & Roadmap

## Design Principles

1. **Calm, finite daily output**: One structured daily edition per day instead of an infinite scrolling feed or noisy email alerts.
2. **Open & paywall-free by default**: Filter out hard-paywalled sources automatically; link cleanly to open journalism; cache full text *only* when licensing permits.
3. **Single binary, flexible deployment**: Zero-CGO Go binary + embedded UI + SQLite (WAL mode) runs effortlessly on a single Linux machine today and splits cleanly into `aggregator` + `web` Docker containers tomorrow.
4. **Pluggable AI, never required**: Works completely offline with extractive summaries out of the box, while seamlessly upgrading to local Ollama or cloud LLM APIs.

## Pipeline Overview

```text
Sources (RSS / Atom / JSON Feed)
        │
        ▼
[1. Ingest & Canonicalize]  ──► Strip utm_* / tracking params, resolve redirects
        │
        ▼
[2. Paywall & License Gate] ──► Drop paywalled domains/pages; detect CC/open licenses
        │                       (allow_copy = true ONLY for permitted licenses)
        ▼
[3. Hierarchical Matching]  ──► Walk interest tree (Sports > Rugby > NZ All Blacks)
        │                       Apply exclusions + depth specificity bonus
        ▼
[4. Dedup & Clustering]     ──► Exact hash dedup + title/bigram Jaccard clustering
        │                       Collapse N articles on same event -> 1 Story
        ▼
[5. Pluggable Summarizer]   ──► Ollama / OpenAI / Gemini / Anthropic -> Brief + Detailed summary
        │                       (Automatic fallback to local Extractive summarizer)
        ▼
[6. Daily Edition Snapshot] ──► Saved in SQLite -> Served by Web UI (/, /stories/{id})
```

## Storage Schema (SQLite)

- `sources`: Configured feeds, license metadata, `allow_full_copy`, enabled state, last fetch timestamp.
- `interests`: Tree of user topics (`parent_id`, `path`, `keywords_json`, `exclude_json`, `weight`).
- `articles`: Deduplicated by `canonical_url`; stores `paywall_status`, `license`, `allow_copy`, `excerpt`, optional `full_text` (empty unless `allow_copy = 1`), `matched_topics_json`, and `relevance_score`.
- `editions`: One row per `YYYY-MM-DD` date.
- `stories` & `story_articles`: Clustered stories belonging to a daily edition, linked to all corroborating non-paywalled source articles.
- `meta`: Key-value coordination & state table shared between `aggregator` and `web` containers (`config_seeded`, `scheduler_state`, `refresh_requested`, `last_run_stats`).

## Roadmap

### Phase 1 — Personal MVP (Implemented)
- RSS 2.0, Atom 1.0, and JSON Feed 1.1 ingestion
- Domain blocklist + HTML/JSON-LD paywall detection + CC license detection
- Hierarchical interest tree with exclusions and specificity weighting
- Exact + Jaccard bigram story clustering
- Pluggable summarizers (`extractive`, `ollama`, `openai`, `gemini`, `anthropic`) with fallback
- Embedded editorial Web UI (editions, story details, sources, interests)
- Linux `systemd` units + 2-container `docker-compose.yml`

### Phase 2 — Smarter Discovery & Clustering
- Optional embedding-based semantic clustering & topic scoring (via Ollama `/api/embeddings` or API)
- OPML import/export for sources
- Source health tracking (backoff on failing feeds, stale-feed indicators)
- Additional source adapters (Reddit/Lemmy JSON, Mastodon, GitHub releases, Bluesky feeds)
- Feed auto-discovery (paste any website URL and auto-detect `<link rel="alternate" type="application/rss+xml">`)

### Phase 3 — Product & Multi-User Readiness (Optional)
- `store.Repository` storage abstraction decoupling `pipeline`, `web`, and CLI from concrete SQLite (`*store.Store`) while keeping SQLite as the zero-ops default (**implemented**)
- Postgres storage driver alongside SQLite, multi-user `user_id` scoping, and opt-in lightweight auth (`proxy` / `oidc` / `passkeys`) — see [ADR-0001: Multi-User Isolation and Optional Postgres Storage Readiness](adr/0001-multi-user-and-postgres-storage.md)
- Optional static-site generator mode (export daily edition to static HTML/RSS)
- Per-story feedback signals (upvote/mute topic or source) to tune relevance over time
