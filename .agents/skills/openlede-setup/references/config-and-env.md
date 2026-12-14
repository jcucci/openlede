# OpenLede Configuration, CLI, Environment Variables & Web Routes

## CLI Subcommands

All subcommands accept `-config <path>` (defaults to `OPENLEDE_CONFIG`, then `./config.yaml` if present, otherwise built-in defaults).

| Command | Purpose |
|---|---|
| `openlede run [-config <path>] [-addr <addr>]` | Single-process mode: runs both the Web UI and background ingestion scheduler (best for local desktop/Linux use). |
| `openlede daemon [-config <path>]` | Continuous scheduled ingestion + SQLite refresh polling only (used by Docker `aggregator` container). Seeds once on first boot. |
| `openlede serve [-config <path>] [-addr <addr>]` | Read-only-startup Web UI only (used by Docker `web` container; does not re-seed). |
| `openlede ingest [-config <path>]` | Runs a single ingestion + daily edition build pass and exits (useful for `systemd` timers or one-off tests). |
| `openlede sync-config [-config <path>]` | Upserts `sources` and `interests` from YAML into SQLite without deleting rows already in SQLite. |
| `openlede source list [-config <path>]` | Prints all sources with ID, name, kind, enabled/paused status, health status, failure count, and URL. |
| `openlede source add [-config <path>] -url <url> [-kind <kind>] [-name <name>] [-license <lic>] [-allow-copy]` | Validates URL (with website HTML feed auto-discovery for `auto`), fetches title if `-name` omitted, and adds the source to SQLite. |
| `openlede source import [-config <path>] [-file] <path\|->` | Imports an OPML 2.0 file (up to 10 MiB), skipping duplicates and invalid URLs. |
| `openlede source export [-config <path>] [-out <path>]` | Exports all sources in SQLite as OPML 2.0 (stdout if `-out` omitted). |

---

## Environment Variables

Environment variables always override values loaded from `config.yaml` (or built-in defaults).

### Core Runtime & Scheduling

| Variable | Default | Notes |
|---|---|---|
| `TZ` | `UTC` | IANA timezone for `run_at` schedules and UI timestamps (e.g. `America/New_York`, `Europe/London`, `Pacific/Auckland`). |
| `OPENLEDE_CONFIG` | *(unset)* | Default config file path when `-config` flag is omitted. |
| `OPENLEDE_ADDR` | `127.0.0.1:8080` (`:8080` in Docker image) | HTTP listen address for `run` and `serve` (overridden by `-addr`). |
| `OPENLEDE_TITLE` | `OpenLede Daily` | Masthead title in the Web UI and OPML export title. |
| `OPENLEDE_DB` | `data/openlede.db` (`/data/openlede.db` in Docker) | SQLite database file path (WAL mode). |
| `OPENLEDE_STORAGE_DRIVER` | `sqlite` | Storage backend driver (`sqlite`). |
| `OPENLEDE_RUN_AT` | *(unset)* | Comma-separated 24-hour `HH:MM` local times in `TZ` (e.g. `06:30` or `06:30,18:00`). Takes precedence over `OPENLEDE_INTERVAL`. |
| `OPENLEDE_INTERVAL` | `6h` | Polling interval when `OPENLEDE_RUN_AT` / `schedule.run_at` is unset (Go duration >= `1m`, e.g. `4h`, `12h`, `24h`). |

### AI Summarizer (`summarizer.*`)

| Variable | Default | Notes |
|---|---|---|
| `OPENLEDE_AI_PROVIDER` | `extractive` | One of `extractive`, `ollama`, `openai`, `gemini`, `anthropic`. |
| `OPENLEDE_AI_ENDPOINT` | *(provider default)* | `ollama`: `http://127.0.0.1:11434`; `openai`: `https://api.openai.com/v1` (any OpenAI-compatible API); `gemini`: `https://generativelanguage.googleapis.com/v1beta`; `anthropic`: `https://api.anthropic.com`. |
| `OPENLEDE_AI_MODEL` | *(provider default)* | `ollama`: `llama3.2`; `openai`: `gpt-6-luna`; `gemini`: `gemini-3.5-flash-lite`; `anthropic`: `claude-haiku-5-5`. |
| `OPENLEDE_AI_DETAIL_LEVEL` | `standard` | Summary verbosity/depth: `concise`, `standard`, or `comprehensive`. |
| `OPENLEDE_AI_API_KEY` | *(empty)* | Read from env var named by `summarizer.api_key_env` (defaults to `OPENLEDE_AI_API_KEY`). Used for `openai`, `gemini`, and `anthropic`. |

- `summarizer.fallback_to_local` defaults to `true`: if the configured LLM is unreachable or errors, OpenLede falls back to `extractive` summaries and automatically retries the primary provider on future runs when it recovers.
- Cluster summaries are cached by a deterministic SHA-256 hash of topic + ordered member articles, so unchanged stories are not re-summarized.

### Optional Semantic Embeddings (`embeddings.*`)

Disabled by default (`embeddings.enabled: false`) so offline zero-LLM operation remains unchanged.

| Variable | Default | Notes |
|---|---|---|
| `OPENLEDE_EMBED_ENABLED` | `false` | Boolean (`true` / `false`). |
| `OPENLEDE_EMBED_PROVIDER` | *(unset; defaults to `ollama` when enabled)* | `ollama` (`/api/embed`), `openai` (OpenAI-compatible `/v1/embeddings`), or `none`/`off`/`disabled`. Setting a provider other than `none`/`off`/`disabled` enables embeddings automatically unless `OPENLEDE_EMBED_ENABLED` is explicitly set. |
| `OPENLEDE_EMBED_ENDPOINT` | *(provider default)* | `ollama`: `http://127.0.0.1:11434`; `openai`: `https://api.openai.com/v1`. |
| `OPENLEDE_EMBED_MODEL` | *(provider default)* | `ollama`: `nomic-embed-text`; `openai`: `text-embedding-3-small`. |
| `OPENLEDE_EMBED_API_KEY` | *(empty)* | Read from env var named by `embeddings.api_key_env`. Falls back to `OPENLEDE_AI_API_KEY` **only** when using the default env var name and the official `https://api.openai.com` endpoint. |

- Additional YAML-only tuning knobs: `embeddings.dedup_threshold` (default `0.82`), `embeddings.topic_threshold` (default `0.62`), `embeddings.timeout_seconds` (default `30`).
- **Docker/Portainer note:**
  - `deploy/portainer/stack.yml` forwards `TZ`, `OPENLEDE_RUN_AT`, `OPENLEDE_INTERVAL`, `OPENLEDE_TITLE`, and `OPENLEDE_AI_*`, but does **not** wire `OPENLEDE_EMBED_*` by default.
  - `docker-compose.yml` only forwards `TZ`, `OPENLEDE_DB`, and `OPENLEDE_RUN_AT` by default (`OPENLEDE_AI_*` lines are commented out; `OPENLEDE_INTERVAL`, `OPENLEDE_TITLE`, and `OPENLEDE_EMBED_*` are not listed). For Compose setups, configure those settings directly in the mounted `config.yaml` or uncomment/add the corresponding env vars in `docker-compose.yml`.

### Docker / Portainer Stack Variables

| Variable | Default | Notes |
|---|---|---|
| `OPENLEDE_IMAGE` | `ghcr.io/jcucci/openlede:latest` | Used by `deploy/portainer/stack.yml` (pin a semver tag like `v0.x.y` if preferred). |
| `OPENLEDE_BIND` | `0.0.0.0` | Host interface bound by `web` (`0.0.0.0` for LAN; `127.0.0.1` behind a local reverse proxy). |
| `OPENLEDE_PORT` | `8080` | Host port mapped to container `:8080`. |

### Connecting Docker `aggregator` to Ollama

- **Ollama on the same Docker host:** Both `docker-compose.yml` and `deploy/portainer/stack.yml` map `host.docker.internal:host-gateway`. Set `OPENLEDE_AI_ENDPOINT=http://host.docker.internal:11434` (and `OPENLEDE_EMBED_ENDPOINT` if using embeddings). Because Ollama has no built-in authentication, prefer binding `OLLAMA_HOST` to your Docker bridge IP (or `0.0.0.0:11434` with host firewall rules restricting TCP `11434` to the Docker bridge subnet / trusted LAN).
- **Ollama on another LAN machine:** Use `http://<ollama-lan-ip>:11434`.
- **Quick reachability test from container:**
  ```bash
  docker compose exec aggregator wget -qO- http://host.docker.internal:11434/api/tags
  ```

---

## Key `config.yaml` Tuning Knobs

| Section / Key | Default | Guidance |
|---|---|---|
| `schedule.run_immediately` | `true` | Runs an initial ingest pass on daemon/run startup. |
| `ingest.timeout_seconds` | `15` | Per-request HTTP timeout for feeds and article pages. |
| `ingest.max_items_per_feed` | `30` | Cap on items read per source per pass. |
| `ingest.max_article_age_hours` | `48` | Ignores items older than this window. |
| `ingest.fetch_article_pages` | `true` | Fetches article HTML for paywall heuristics, license checks, and richer excerpts. |
| `ingest.concurrency` | `4` | Parallel fetch workers. |
| `edition.max_stories_per_day` | `25` | Maximum stories shown in a daily edition. |
| `edition.min_relevance_score` | `1.0` | Minimum interest score required to include a story. |
| `edition.dedup_similarity` | `0.38` | Lexical similarity threshold for clustering stories about the same event. |
| `edition.include_general_match` | `false` | When `false`, unmatched articles are dropped (unless the interest tree is completely empty). |
| `edition.cross_day_lookback_days` | `7` | Prior days checked to suppress already-covered stories. |
| `edition.min_update_articles` | `2` | Minimum new corroborating articles needed for a previously covered story to resurface as an **Update**. |

---

## Web UI Routes

- `GET /` — Latest daily edition (supports topic filtering and read/saved toggles)
- `GET /editions/{date}` — Specific day's edition (`YYYY-MM-DD`)
- `GET /stories/{id}` — Story detail, corroborated source links, read/save controls, one-click **Mark paywalled**
- `GET /search` — SQLite FTS5 archive search across stories/articles
- `GET /sources` — Manage feeds/adapters, view source health/backoff, retry/toggle/delete, OPML import/export (`/sources/export.opml`), and manage paywall domain blocklist
- `GET /interests` — Add, edit, toggle, and delete hierarchical interests
- `POST /ingest` — Trigger on-demand refresh (directly in `run` mode, or via SQLite `refresh_requested` flag in two-container `serve` + `daemon` mode)
- `GET /healthz` — JSON health and run telemetry (`status`, `next_run_at`, `schedule_mode`, `schedule_spec`, `refresh_state`, `last_run`)
