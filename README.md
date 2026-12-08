# OpenLede

**OpenLede** is a calm, self-hosted, paywall-free personal news aggregator and daily briefing generator written in Go.

No inbox spam, no algorithmic outrage feeds, no paywall dead-ends — just one clean daily edition you can open on demand in your browser, organized around your own general-to-specific interest tree.

## Features

- **Hierarchical Interests (General → Specific)**: Define nested topics (e.g. `Sports > Rugby > NZ All Blacks`) with keywords, exclusions (e.g. exclude `rugby league` when following union), and priority weights. Deeper, more specific matches automatically rank higher.
- **Paywall Avoidance**: Combines a configurable paywall domain blocklist with live HTTP/HTML DOM heuristics (`schema.org` `isAccessibleForFree: false`, locked `<meta>` tags, HTTP 402, body paywall phrases).
- **Respects Content Licensing**: Only stores full-text local article copies when a source or page explicitly carries a permitted open license (e.g. Creative Commons `CC-BY`, `CC-BY-SA`, `CC-BY-ND`, `CC0`, Public Domain via `rel="license"` or JSON-LD). All other sources store only metadata, a brief summary, and canonical outbound links.
- **Deduplication & Story Clustering**: Canonicalizes URLs (stripping `utm_*` and tracking params), eliminates exact duplicates, and clusters multiple articles about the same event into a single story with all non-paywalled source links.
- **Pluggable Summarization**:
  - `extractive` (default): Zero-dependency, 100% offline local sentence extraction.
  - `ollama`: Local/LAN LLM summarization via Ollama (`llama3.2`, `qwen2.5`, `gemma3`, etc.).
  - `openai`: Any OpenAI-compatible API endpoint (OpenAI, OpenRouter, Groq, vLLM, llama.cpp).
  - `gemini`: Google Gemini REST API (header auth).
  - `anthropic`: Anthropic Claude Messages API (header auth).
  - Automatic fallback to local `extractive` mode if your LLM is offline.
- **Add Sources Over Time**: Manage RSS, Atom, and JSON Feed sources via `config.yaml`, the Web UI (`/sources`), or CLI (`openlede source add ...`).
- **Built-In Family Authentication**: Enabled by default (`auth.mode: local`) with first-run `/setup` admin bootstrap, salted Argon2id passwords, SHA-256 hashed sessions, `/admin/users`, and `openlede user` CLI. Also supports trusted reverse-proxy SSO (`auth.mode: proxy` for Authelia, Authentik, Caddy, Traefik, or Tailscale) or explicit single-user opt-out (`auth.mode: none`).
- **Docker / Homelab & Local Linux Ready**: Single CGO-free binary with SQLite (WAL mode). First-class support for homelab Docker VMs (Portainer / Docker Compose with split `aggregator` + `web` containers) as well as running natively on Linux.

---

## Deployment Options

### 1. Homelab Docker VM / Portainer (Recommended for Always-On Hosting)

OpenLede ships with a zero-host-file Portainer stack in [deploy/portainer/stack.yml](deploy/portainer/stack.yml) and a buildable two-container Compose file in [docker-compose.yml](docker-compose.yml):

- **`aggregator`**: runs `openlede daemon` on a schedule, writes daily editions and run telemetry to the shared `openlede-data` SQLite volume, and executes on-demand refreshes triggered from the Web UI.
- **`web`**: runs `openlede serve` on port `8080` so you can check your daily briefing from any device on your LAN (e.g. `http://<docker-host>:8080`), view last-run stats and next scheduled run, and click **Refresh Edition** via shared SQLite coordination (no extra inter-container HTTP port).

#### Via Docker Compose (building from source)

```bash
cp config.example.yaml config.yaml
TZ=America/New_York OPENLEDE_RUN_AT=06:30 docker compose up -d --build
```

*(Bind to `127.0.0.1` instead of LAN by setting `OPENLEDE_BIND=127.0.0.1`. Set `OPENLEDE_RUN_AT` or `schedule.run_at` to one or more `HH:MM` local times like `06:30,18:00` for wall-clock daily scheduling, or leave unset to poll on `schedule.interval`.)*

#### Via Portainer Stack (Zero Host Files)

1. In Portainer, open **Stacks → Add stack → Repository**.
2. Point to this repository with Compose path `deploy/portainer/stack.yml` (or paste its contents into the Web editor).
3. Optionally set environment variables in Portainer (`TZ`, `OPENLEDE_RUN_AT`, `OPENLEDE_INTERVAL`, `OPENLEDE_PORT`, `OPENLEDE_BIND`, `OPENLEDE_TITLE`, `OPENLEDE_AI_PROVIDER`, `OPENLEDE_AI_ENDPOINT`, `OPENLEDE_AI_MODEL`, `OPENLEDE_AI_DETAIL_LEVEL`, `OPENLEDE_AI_API_KEY`).
4. Deploy — starter feeds and interests are seeded once on first boot, and you can manage sources/interests at `/sources` and `/interests` or trigger refreshes from the Web UI.

See [docs/HOMELAB.md](docs/HOMELAB.md) for the complete Portainer Git-stack walkthrough, LAN access, reverse-proxy configs (Caddy, Traefik, Nginx), and WAL-safe SQLite volume backup & restore instructions.

### 2. Local Linux Binary (Quick Dev / Desktop Testing)

```bash
cp config.example.yaml config.yaml
make run
```

Open [http://127.0.0.1:8080](http://127.0.0.1:8080) in your browser.

```bash
# Single process: web UI + background ingestion scheduler
openlede run -config config.yaml

# Run one ingestion + daily edition build pass and exit
openlede ingest -config config.yaml

# Continuous background daemon only (aggregator worker)
openlede daemon -config config.yaml

# Web reader only (reads SQLite populated by daemon/ingest)
openlede serve -config config.yaml -addr 127.0.0.1:8080

# Sync updated config.yaml sources/interests into SQLite
openlede sync-config -config config.yaml

# Add a new feed from the command line
openlede source add -name "RNZ News" -url "https://www.rnz.co.nz/rss/national.xml"
openlede source list

# Manage family accounts when auth.mode is "local" or "proxy"
openlede user list
openlede user add -username sam -name "Sam" -role member
openlede user passwd sam
openlede user disable sam
```

*(Optional Linux `systemd --user` units are also included under `deploy/systemd/` if you prefer host-native scheduling.)*

---

## Enabling AI Summaries (Ollama / OpenAI / Gemini / Anthropic)

Set via `config.yaml` or container environment variables (`OPENLEDE_AI_PROVIDER`, `OPENLEDE_AI_ENDPOINT`, `OPENLEDE_AI_MODEL`, `OPENLEDE_AI_DETAIL_LEVEL`, `OPENLEDE_AI_API_KEY`):

```yaml
summarizer:
  provider: "ollama"
  fallback_to_local: true
  detail_level: "standard" # "concise" | "standard" | "comprehensive"
  # endpoint & model auto-default per provider when omitted
  endpoint: "http://127.0.0.1:11434"
  model: "llama3.2"
```

## AI Agent Setup Skill (Claude Code, Google Antigravity, OpenAI Agents & Others)

OpenLede ships with a portable, client-agnostic Agent Skill in [`.agents/skills/openlede-setup/SKILL.md`](.agents/skills/openlede-setup/SKILL.md) (following the open Agent Skills specification) so homelabbers can interactively deploy, configure, verify, and tune their local OpenLede instance — including building a tailored hierarchical interest tree and paywall-free source list.

- **Google Antigravity & OpenAI Codex / Agents (automatic):** Clone or open this repository — `.agents/skills/openlede-setup/` is discovered automatically as a workspace skill. For global use outside the repo, copy or symlink `.agents/skills/openlede-setup` into `~/.agents/skills/openlede-setup` (or `~/.gemini/config/skills/openlede-setup` for Antigravity).
- **Claude Code:** Copy or symlink `.agents/skills/openlede-setup` into `.claude/skills/openlede-setup` (project-local) or `~/.claude/skills/openlede-setup` (global):
  ```bash
  mkdir -p ~/.claude/skills
  ln -s "$(pwd)/.agents/skills/openlede-setup" ~/.claude/skills/openlede-setup
  ```
- **Cross-agent CLI (`skills`):** Install into any supported client from GitHub:
  ```bash
  npx skills add jcucci/openlede
  ```

Once installed, ask your agent something like: *"Use the openlede-setup skill to help me deploy OpenLede on my Docker VM and build my initial topics and news sources."*

---

## Architecture & Roadmap

- See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for the data model, pipeline stages, and planned milestones.
- See [docs/DESIGN_WORKFLOW.md](docs/DESIGN_WORKFLOW.md) for the Penpot + MCP human/AI UI design iteration workflow and CSS design token sync (`make export-tokens`).

## License

MIT — see [LICENSE](LICENSE).
