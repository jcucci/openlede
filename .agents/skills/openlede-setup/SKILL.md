---
name: openlede-setup
description: >-
  Guides homelabbers and local users through deploying, configuring, verifying,
  and tuning OpenLede. Use when a user wants to install or run OpenLede locally
  or on a Docker VM (Portainer Git-stack, Docker Compose, or native Linux/systemd),
  configure timezone/scheduling, reverse proxies, Ollama/OpenAI/Gemini/Anthropic summarization,
  or semantic embeddings, build or iterate on hierarchical interests and paywall-free
  sources (RSS/Atom/JSON Feed, OPML, Reddit, Lemmy, GitHub Releases, Mastodon,
  Bluesky), or troubleshoot and back up a running OpenLede instance.
---

# OpenLede Homelab & Local Setup

Use this skill to help a user deploy, configure, verify, and iteratively tune a self-hosted **OpenLede** instance.

## Reference Guides (Load On Demand)

Read only the reference files needed for the user's current step:
- [references/config-and-env.md](./references/config-and-env.md) — CLI subcommands, `config.yaml` schema, environment variables, AI summarizer & embedding defaults, and Web UI routes.
- [references/sources-and-interests.md](./references/sources-and-interests.md) — Interest tree scoring math, weights/exclusions, source adapters (`auto`, `reddit`, `lemmy`, `github-releases`, `mastodon`, `bluesky`), seeding vs. syncing, paywall rules, and OPML workflows.
- [references/homelab-operations.md](./references/homelab-operations.md) — Portainer vs. Docker Compose vs. systemd deployment, reverse-proxy CSRF rules, smoke-test checklist, troubleshooting matrix, and WAL-safe SQLite backups.

## Guardrails

- **Never commit secrets or personal runtime files.** Keep `config.yaml`, `config.local.yaml`, `.env`, and `*.db` untracked (they are already in `.gitignore`). Never paste API keys (`OPENLEDE_AI_API_KEY`, `OPENLEDE_EMBED_API_KEY`) into committed files or logs.
- **Start offline, then layer AI.** Verify feed ingestion, topic matching, and paywall filtering with the default `extractive` summarizer first before troubleshooting Ollama, OpenAI, Gemini, Anthropic, or semantic embeddings.
- **Respect SQLite WAL mode.** Never advise copying `openlede.db` with plain `cp` while containers are running; use SQLite's online `.backup` command as UID `10001` (`openlede`) or stop both `aggregator` and `web` first.
- **Preserve the `Host` header behind reverse proxies.** OpenLede enforces CSRF protection via Go's `http.CrossOriginProtection` (`Sec-Fetch-Site` / `Origin` vs. `Host`) on all state-changing `POST` routes.
- **Respect content licensing.** Set `allow_full_copy: true` only when a source explicitly carries a permitted open license (e.g., `CC-BY-4.0`, `CC-BY-SA-4.0`, `CC-BY-ND-4.0`, `CC0-1.0`, `PUBLIC-DOMAIN`). All other sources must remain metadata + summary + canonical outbound links.
- **Understand seeding vs. syncing.** `SeedFromConfig` runs once per database (`meta.config_seeded = '1'`). `openlede sync-config` upserts YAML sources and interests into SQLite without deleting rows removed from YAML; deletions are performed via the Web UI (`/sources`, `/interests`) or on a clean database.

---

## Workflow

### Phase 1: Discovery & Deployment Plan

Before editing files or running commands, gather the user's constraints concisely (ask only what is not already known):

1. **Host & deployment style:**
   - **Portainer Git-stack** (`deploy/portainer/stack.yml`, zero host files, pulls `ghcr.io/jcucci/openlede:latest`, managed via Web UI).
   - **Docker Compose with `config.yaml`** (`docker-compose.yml`, best when iterating on YAML interests/sources as code and running `openlede sync-config`).
   - **Native Linux binary / `systemd --user`** (`make build` + `openlede run` or units under `deploy/systemd/`).
2. **Access model:** Direct LAN (`OPENLEDE_BIND=0.0.0.0`), local-only behind a reverse proxy (`OPENLEDE_BIND=127.0.0.1` + Caddy/Traefik/Nginx), or private VPN (Tailscale/WireGuard). Remind the user OpenLede is a single-user app with no built-in login screen.
3. **Timezone & schedule:** IANA `TZ` (e.g. `America/New_York`) and daily wall-clock `OPENLEDE_RUN_AT` (e.g. `06:30` or `06:30,18:00`) vs. polling `OPENLEDE_INTERVAL` (default `6h`).
4. **AI summarizer & embeddings:** Start with offline `extractive`, or configure `ollama` (local host or LAN IP), `openai`, `gemini`, or `anthropic` — plus optional semantic `embeddings`.
5. **Interests & starter sources:** Domains, hobbies, teams, tech stacks, regional news, favorite feeds/repos/communities, and topics to explicitly exclude.

Load [references/homelab-operations.md](./references/homelab-operations.md) and [references/config-and-env.md](./references/config-and-env.md) as needed to generate the deployment config or environment variable table.

### Phase 2: Deploy & Verify Baseline

1. **Prepare configuration:**
   - For **Docker Compose** or **local binary**, copy `config.example.yaml` to `config.yaml` and apply the user's timezone, schedule, interests, and starter sources *before* first boot so the database seeds cleanly without unwanted example feeds.
   - For **Portainer**, confirm `ghcr.io/jcucci/openlede:latest` is pullable (public package or configured GHCR registry credentials) and provide the exact stack environment variables to set.
2. **Bring up the service(s)** and verify baseline health:
   - Confirm `GET http://<host>:<port>/healthz` returns `{"status":"ok",...}` with populated `schedule_mode`, `next_run_at`, and `last_run` (`sources_failed`, `paywalled_skipped`).
   - Inspect `aggregator` (or `openlede run`) logs for the initial pass (`edition YYYY-MM-DD updated (scheduled): ...`, or `edition YYYY-MM-DD ready:` for one-shot `openlede ingest`) and check `sources ok`, `failed`, and `paywalled skipped`.
   - In two-container Docker setups, verify **Refresh Edition** in the Web UI triggers an ingest pass in `aggregator` via SQLite coordination within ~2 seconds.

### Phase 3: Curate Interests & Paywall-Free Sources

Read [references/sources-and-interests.md](./references/sources-and-interests.md) before authoring YAML or adding feeds.

1. **Build the hierarchical interest tree (general → specific):**
   - Start with 3–5 top-level categories (`weight: 1.0`), nested 2–3 levels deep (`1.4–1.6`, then `1.8–2.2` for high-priority entities/teams/projects).
   - Prefer specific multi-word keywords over ambiguous single words, and add `exclude` terms where unrelated topics collide.
2. **Assemble a balanced starter source set (~10–20 sources):**
   - Mix reliable paywall-free RSS/Atom/JSON feeds with targeted non-RSS adapters (`github-releases`, `reddit`, `lemmy`, `mastodon`, `bluesky`) where appropriate.
   - Avoid known paywalled domains (check OpenLede's built-in blocklist first) and only set `allow_full_copy: true` on open-licensed feeds.
3. **Validate and apply sources:**
   - When running locally or inside the container, validate feeds and auto-discover RSS/Atom links from plain website URLs via `openlede source add -url "<url>"` (or `-kind <adapter>`), or bulk-import OPML via `openlede source import`.
   - When managing via `config.yaml`, sync changes into SQLite with `openlede sync-config -config <path>` (or `docker compose exec aggregator openlede sync-config -config /app/config.yaml`) and remove retired starter items in `/sources` or `/interests`.
   - Export an OPML snapshot (`/sources/export.opml` or `openlede source export -out sources.opml`) once the source list stabilizes.

### Phase 4: Iterative Tuning, AI/Embeddings & Backup Verification

1. **Run 2–3 tuning passes:**
   - Review `/sources` (or `openlede source list`) for consecutive fetch failures, HTTP errors, or backoff; disable, fix, or replace broken feeds.
   - Review the built edition at `/` and `/stories/{id}`: mark any paywall slip-throughs with one-click **Mark paywalled** (or add to `paywall.extra_blocked_domains` / `/sources` blocked domains).
   - Tune `edition.min_relevance_score` (default `1.0`), `edition.max_stories_per_day` (default `25`), and topic keywords/exclusions until signal-to-noise feels right.
2. **Enable optional AI summarization & embeddings (when requested):**
   - Confirm LLM endpoint reachability from the `aggregator` container (e.g. `http://host.docker.internal:11434/api/tags` for host Ollama).
   - Keep `summarizer.fallback_to_local: true` so editions still build if a local LLM host is asleep or offline.
   - If enabling semantic embeddings in Portainer/Docker, note that `OPENLEDE_EMBED_*` env vars must be exposed to the `aggregator` service (or configured in mounted `config.yaml`).
3. **Verify backup readiness:**
   - Run one online WAL-safe `.backup` (or cold volume tar archive) using the commands in [references/homelab-operations.md](./references/homelab-operations.md) so the user has a verified restore path before relying on the instance daily.
