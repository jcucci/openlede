# Homelab & Portainer Deployment Guide

OpenLede is designed to run cleanly on an always-on homelab Docker host or VM with **zero host configuration files required**.

The Portainer stack in [`deploy/portainer/stack.yml`](../deploy/portainer/stack.yml) runs two lightweight containers sharing a single SQLite (WAL mode) named volume (`openlede-data`):

| Service | Command | Role |
|---|---|---|
| `aggregator` | `openlede daemon -config /app/config.example.yaml` | Seeds starter feeds & interests once on first boot, runs scheduled ingestion, polls SQLite for on-demand refresh requests, and writes last-run stats + next-run schedule to SQLite `meta`. |
| `web` | `openlede serve -addr :8080` | Serves the daily briefing UI, `/sources`, `/interests`, and `/healthz`. Clicking **Refresh Edition** writes a `refresh_requested` flag to SQLite that `aggregator` picks up within ~2 seconds — no extra inter-container HTTP port is needed. |

---

## 1. Portainer Git-Stack Setup (Zero Host Files)

1. In Portainer, navigate to **Stacks → Add stack**.
2. Give the stack a name (e.g. `openlede`).
3. Choose **Repository** as the build method:
   - **Repository URL**: `https://github.com/jcucci/openlede`
   - **Repository reference**: `refs/heads/main`
   - **Compose path**: `deploy/portainer/stack.yml`
   - *(Optional)* Enable **GitOps updates** (polling or webhook) to redeploy automatically on new commits/releases.
4. Under **Environment variables**, add any overrides you want (all are optional):

| Variable | Default | Description |
|---|---|---|
| `TZ` | `UTC` | IANA timezone for daily schedules and UI timestamps (e.g. `America/New_York`, `Europe/London`, `Pacific/Auckland`). |
| `OPENLEDE_RUN_AT` | *(unset)* | Daily wall-clock build times in `TZ` (`HH:MM`, comma-separated, e.g. `06:30` or `06:30,18:00`). Takes precedence over `OPENLEDE_INTERVAL`. |
| `OPENLEDE_INTERVAL` | `6h` | Polling interval when `OPENLEDE_RUN_AT` is unset (e.g. `4h`, `12h`, `24h`). |
| `OPENLEDE_PORT` | `8080` | Host port mapped to the Web UI container. |
| `OPENLEDE_BIND` | `0.0.0.0` | Host interface to bind (`0.0.0.0` for LAN access, or `127.0.0.1` when fronting with a local reverse proxy). |
| `OPENLEDE_TITLE` | `OpenLede Daily` | Masthead title displayed in the Web UI. |
| `OPENLEDE_IMAGE` | `ghcr.io/jcucci/openlede:latest` | Container image tag (pin a release tag like `ghcr.io/jcucci/openlede:v0.2.0` if preferred). |
| `OPENLEDE_AI_PROVIDER` | `extractive` | Summarizer provider: `extractive` (offline default), `ollama`, `openai`, `gemini`, or `anthropic`. |
| `OPENLEDE_AI_ENDPOINT` | *(provider default)* | Custom LLM endpoint (e.g. `http://host.docker.internal:11434` for Ollama on the Docker host, or a LAN IP). |
| `OPENLEDE_AI_MODEL` | *(provider default)* | Model name (e.g. `llama3.2`, `qwen2.5`, `gpt-6-luna`, `gemini-3.5-flash-lite`, `claude-haiku-5-5`). |
| `OPENLEDE_AI_API_KEY` | *(empty)* | API key for `openai`, `gemini`, or `anthropic` providers. |
| `OPENLEDE_AUTH_MODE` | `local` | Authentication mode: `local` (default built-in family accounts with `/setup`), `proxy` (reverse-proxy SSO headers), or `none` (explicit single-user opt-out). |
| `OPENLEDE_AUTH_SESSION_TTL` | `720h` | Session lifetime for `local` auth mode (default 30 days). |
| `OPENLEDE_AUTH_TRUSTED_PROXIES` | *(empty)* | Comma-separated proxy CIDRs (e.g. `127.0.0.1/32,172.16.0.0/12`). Required when `OPENLEDE_AUTH_MODE=proxy` (fails closed if unset); also trusts `X-Forwarded-Proto: https` and `X-Forwarded-For` in `local` mode. |
| `OPENLEDE_AUTH_PROXY_USER_HEADER` | `Remote-User` | Identity header name in `proxy` mode (e.g. set to `Tailscale-User-Login` for Tailscale Serve). |

5. Click **Deploy the stack**.
6. Wait a few seconds for the initial ingestion pass to complete, then open `http://<docker-host>:8080`.
7. Manage feeds and hierarchical interests directly from `/sources` and `/interests` — edits are stored in SQLite and are never overwritten on container restarts or upgrades.

### Remote Refresh & Status Visibility

- Click **Refresh Edition** in the Web UI header at any time to trigger an immediate ingestion pass in `aggregator` via SQLite coordination.
- The header status bar displays live state (**Refresh queued**, **Refresh in progress**, or **Next edition** schedule) alongside the last-run summary.
- The footer colophon displays the last ingestion timestamp, stories built, sources succeeded/failed, and the next scheduled run.
- `GET /healthz` stays accessible without login for Portainer healthchecks and homelab monitors (e.g. Uptime Kuma), returning `{"status":"ok"}` when auth is active (`local` or `proxy`) or full run telemetry (`status`, `next_run_at`, `schedule_mode`, `schedule_spec`, `refresh_state`, `last_run`) when `auth.mode: none`.

---

## 2. LAN Access & Network Binding

- **Direct LAN access (default)**: With `OPENLEDE_BIND=0.0.0.0` and `OPENLEDE_PORT=8080`, OpenLede is reachable from any device on your home network at `http://<docker-host-ip>:8080` (or `http://<hostname>.local:8080` if mDNS is enabled).
- **Local-only behind a reverse proxy**: If Caddy or Nginx runs directly on the same host, set `OPENLEDE_BIND=127.0.0.1` so port `8080` is not exposed directly on the LAN.
- **Remote access & family accounts**: Built-in authentication (`auth.mode: local`) is enabled by default so every family member gets isolated feeds, interests, and daily briefings with zero external SSO stack. Set `auth.mode: proxy` behind Authelia, Authentik, Caddy, Traefik, or Tailscale, or set `auth.mode: none` (`OPENLEDE_AUTH_MODE=none`) to explicitly opt out on a single-user local/private network.

### Built-In Family Authentication (`auth.mode: local`, Default)

Enabled out of the box without deploying an external SSO stack:

```yaml
auth:
  mode: "local"
  session_ttl: "720h" # 30 days
  # Set trusted_proxies if fronted by an HTTPS reverse proxy so Secure cookies
  # and per-IP rate limiting honor X-Forwarded-Proto / X-Forwarded-For:
  # trusted_proxies: ["127.0.0.1/32", "172.16.0.0/12"]
```

1. Start OpenLede and open the Web UI — when zero local-password accounts exist, you are guided to `/setup` to create the first family administrator (preserving any existing single-user feeds, interests, and editions).
2. Sign in and visit **Admin** (`/admin/users`) to add family members, set per-member timezones and roles (`admin` / `member`), reset passwords, or disable accounts.
3. You can also manage users from the CLI inside a container or on the host:
   ```bash
   openlede user list
   openlede user add -username sam -name "Sam" -timezone "America/New_York"
   openlede user passwd sam
   openlede user disable sam
   ```
4. Passwords are always hashed with Argon2id (unique 16-byte random salt per hash, bounded concurrent hashing), session tokens are stored strictly as SHA-256 hashes at rest, `POST /login` is rate-limited per IP and username, and `/healthz` stays accessible for Docker/Uptime Kuma healthchecks.

### Trusted Reverse-Proxy SSO (`auth.mode: proxy`)

If you already run Authelia, Authentik, Caddy/Traefik forward auth, or Tailscale Serve, set `auth.mode: proxy` with an explicit CIDR allowlist:

```yaml
auth:
  mode: "proxy"
  trusted_proxies:
    - "127.0.0.1/32"
    - "172.16.0.0/12"
  # Defaults strictly to Remote-User / Remote-Email / Remote-Name (no cross-family fallback).
  # For Tailscale Serve, explicitly configure:
  # proxy_headers:
  #   user: "Tailscale-User-Login"
  #   name: "Tailscale-User-Name"
```

OpenLede fails closed at startup if `auth.trusted_proxies` is empty or invalid, and rejects requests from untrusted remote IPs with `403 Forbidden` so spoofed identity headers are never accepted. New users are auto-provisioned as `member` on first visit; pre-create or promote an admin with `openlede user add -username <subject> -role admin -no-password`.

---

## 3. Reverse-Proxy Notes (Caddy / Traefik / Nginx)

> **Important (CSRF protection):** OpenLede protects all state-changing `POST` requests (`/sources`, `/interests`, `/ingest`) with Go's `http.CrossOriginProtection` (`Sec-Fetch-Site` / `Origin` vs `Host` validation). Always preserve the original `Host` header when proxying.

### Caddy

Caddy automatically preserves the `Host` header and provisions TLS certificates:

```caddyfile
news.home.arpa {
    reverse_proxy 127.0.0.1:8080
}
```

If exposing externally without a VPN, wrap it with `basic_auth` or forward auth (e.g. Authelia).

### Traefik (v3)

Attach the `web` service to your Traefik Docker network (e.g. `proxy`) and add labels to `web` (or use a Traefik dynamic file provider pointing to `http://<docker-host>:8080`):

```yaml
services:
  web:
    networks:
      - default
      - proxy
    labels:
      - "traefik.enable=true"
      - "traefik.http.routers.openlede.rule=Host(`news.home.arpa`)"
      - "traefik.http.routers.openlede.entrypoints=websecure"
      - "traefik.http.routers.openlede.tls=true"
      - "traefik.http.services.openlede.loadbalancer.server.port=8080"
      - "traefik.http.services.openlede.loadbalancer.healthcheck.path=/healthz"
```

Traefik preserves the `Host` header by default (`passHostHeader: true`).

### Nginx

Set `proxy_set_header Host $http_host;` (using `$http_host` preserves non-standard ports if applicable):

```nginx
server {
    listen 80;
    server_name news.home.arpa;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $http_host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
}
```

*(Terminate TLS on port 443 with your preferred certificate setup and redirect HTTP to HTTPS.)*

---

## 4. SQLite Volume Backup & Restore

OpenLede stores all state (sources, interests, articles, editions, stories, and metadata) in `/data/openlede.db` inside the `openlede-data` Docker volume using **SQLite WAL mode** (`openlede.db`, `openlede.db-wal`, `openlede.db-shm`).

> **Do not copy only `openlede.db` with `cp` while containers are running** — recent writes may still live in `openlede.db-wal` and produce a corrupted or incomplete backup.

First, find the exact Docker volume name created by Portainer/Compose (usually `<stack>_openlede-data`, e.g. `openlede_openlede-data`):

```bash
docker volume ls | grep openlede-data
```

### Option A: Online WAL-Safe Backup (No Downtime)

Use SQLite's `.backup` command inside a short-lived helper container running `sqlite3` as UID `10001` (`openlede`) so any `-wal`/`-shm` files touched in `/data` preserve container ownership while producing a consistent single-file snapshot:

```bash
mkdir -p ./backups
docker run --rm \
  -v openlede_openlede-data:/data \
  -v "$(pwd)/backups:/backup" \
  alpine:3.21 sh -c '
    apk add --no-cache sqlite >/dev/null &&
    adduser -D -u 10001 openlede &&
    su -s /bin/sh openlede -c "sqlite3 /data/openlede.db \".timeout 5000\" \".backup /tmp/openlede-backup.db\"" &&
    mv /tmp/openlede-backup.db "/backup/openlede-$(date +%Y%m%d-%H%M%S).db"
  '
```

*(Note: `/data` is mounted read-write so `sqlite3` can coordinate with the active `-shm` WAL index as UID `10001` without leaving root-owned files behind, and the finished snapshot is moved into `./backups`.)*

### Option B: Cold Volume Archive (Cleanest Full Snapshot)

1. Stop the stack in Portainer (or `docker compose stop`).
2. Archive the volume:

```bash
mkdir -p ./backups
docker run --rm \
  -v openlede_openlede-data:/data:ro \
  -v "$(pwd)/backups:/backup" \
  alpine:3.21 tar czf "/backup/openlede-data-$(date +%Y%m%d-%H%M%S).tar.gz" -C /data .
```

3. Start the stack again.

### Restoring a Backup

1. **Stop both `aggregator` and `web`** in Portainer (or `docker compose stop`).
2. **Restore the database file** (and remove any stale `-wal` / `-shm` files so SQLite does not replay old WAL frames onto the restored DB). OpenLede containers run as UID/GID `10001`:

**From a `.db` snapshot (Option A):**

```bash
docker run --rm \
  -v openlede_openlede-data:/data \
  -v "$(pwd)/backups:/backup:ro" \
  alpine:3.21 sh -c '
    rm -f /data/openlede.db /data/openlede.db-wal /data/openlede.db-shm &&
    cp /backup/openlede-YYYYMMDD-HHMMSS.db /data/openlede.db &&
    chown -R 10001:10001 /data
  '
```

**From a `.tar.gz` archive (Option B):**

```bash
docker run --rm \
  -v openlede_openlede-data:/data \
  -v "$(pwd)/backups:/backup:ro" \
  alpine:3.21 sh -c '
    rm -f /data/openlede.db /data/openlede.db-wal /data/openlede.db-shm &&
    tar xzf /backup/openlede-data-YYYYMMDD-HHMMSS.tar.gz -C /data &&
    chown -R 10001:10001 /data
  '
```

3. **Start the stack** and verify `http://<docker-host>:8080/healthz` returns `{"status":"ok",...}` and your editions/sources appear in the Web UI.

---

## 5. Interactive Setup with an AI Coding Agent (`openlede-setup` Skill)

If you use an AI coding agent (**Claude Code**, **Google Antigravity**, **OpenAI Codex / Agents**, or another Agent Skills-compatible client), OpenLede includes a ready-to-use setup skill at [`.agents/skills/openlede-setup/SKILL.md`](../.agents/skills/openlede-setup/SKILL.md).

The skill guides your agent through:
- Choosing Portainer Git-stack vs. Docker Compose vs. native Linux/systemd and generating matching env vars or `config.yaml`
- Wiring up reverse-proxy `Host` headers, timezone/wall-clock scheduling, and optional Ollama/OpenAI/Gemini/Anthropic summarizers & semantic embeddings
- Iteratively crafting a hierarchical interest tree (`keywords`, `exclude`, `weight`) and validating paywall-free RSS/Atom/OPML and non-RSS sources (`github-releases`, `reddit`, `lemmy`, `mastodon`, `bluesky`)
- Running post-deploy `/healthz` checks, troubleshooting, and WAL-safe SQLite backups

### Installing the Skill

- **Google Antigravity / OpenAI Codex & Agents:** Discovered automatically from `.agents/skills/openlede-setup/` when opened in this repo, or copy/symlink to `~/.agents/skills/openlede-setup` (or `~/.gemini/config/skills/openlede-setup`).
- **Claude Code:** Symlink or copy into `.claude/skills/openlede-setup` or `~/.claude/skills/openlede-setup`.
- **Any supported client via `npx skills`:** Run `npx skills add jcucci/openlede`.
