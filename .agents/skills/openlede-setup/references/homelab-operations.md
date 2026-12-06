# Homelab Deployment, Verification, Troubleshooting & Backups

## Deployment Modes

### 1. Portainer Git-Stack (Zero Host Files)

Uses `deploy/portainer/stack.yml` with two containers (`aggregator` + `web`) sharing the `openlede-data` SQLite WAL volume:
- Repository: `https://github.com/jcucci/openlede`
- Reference: `refs/heads/main`
- Compose path: `deploy/portainer/stack.yml`
- Image: `${OPENLEDE_IMAGE:-ghcr.io/jcucci/openlede:latest}`
- **Pre-flight check:** Ensure `ghcr.io/jcucci/openlede` is public on GHCR, or add GHCR credentials in Portainer's **Registries** panel before deploying.
- Set desired environment variables (`TZ`, `OPENLEDE_RUN_AT`, `OPENLEDE_INTERVAL`, `OPENLEDE_PORT`, `OPENLEDE_BIND`, `OPENLEDE_TITLE`, `OPENLEDE_AI_*`) in Portainer's Stack Environment UI.
- Starter feeds and interests from `/app/config.example.yaml` are seeded once on first boot; manage everything afterward in `/sources` and `/interests`.

### 2. Docker Compose with Local `config.yaml` (Best for YAML-Driven Iteration)

Uses `docker-compose.yml` (mounts `./config.yaml:/app/config.yaml:ro` into both `aggregator` and `web`):

```bash
cp config.example.yaml config.yaml
# Edit config.yaml with custom interests & sources BEFORE first boot
TZ=America/New_York OPENLEDE_RUN_AT=06:30 docker compose up -d --build
```

*(Optionally replace `build: .` with `image: ghcr.io/jcucci/openlede:latest` if you prefer pulling prebuilt multi-arch images instead of compiling on the VM.)*

After editing `config.yaml` later:
```bash
docker compose exec aggregator openlede sync-config -config /app/config.yaml
```
If you changed non-DB settings (schedule, AI provider, embeddings, edition thresholds, paywall defaults), restart containers so they reload the bind-mounted `config.yaml` (`docker compose up -d` alone will not restart containers on host file edits):
```bash
docker compose restart
```

### 3. Native Linux Binary / `systemd --user`

```bash
cp config.example.yaml config.yaml
make build
./bin/openlede run -config config.yaml
```

Optional user units are provided under `deploy/systemd/`:
- `openlede.service` — always-on single-process (`openlede run`)
- `openlede-ingest.service` + `openlede-ingest.timer` — oneshot daily ingestion paired with a separate `openlede serve` process

---

## Reverse-Proxy & Network Security Rules

OpenLede has **no built-in authentication** (single-user personal app):
- For LAN-only access, keep `OPENLEDE_BIND=0.0.0.0` (or bind `127.0.0.1` when fronting with a local reverse proxy on the same host).
- For remote access outside the home LAN, prefer a private VPN (Tailscale / WireGuard) or add reverse-proxy authentication (Authelia, Authentik, or HTTP Basic Auth).
- **CSRF `Host` header requirement:** OpenLede protects all state-changing `POST` endpoints (`/sources`, `/interests`, `/ingest`, story read/save/block actions) with Go's `http.CrossOriginProtection`. Every reverse proxy **must preserve the original `Host` header**:
  - **Caddy:** preserves `Host` automatically (`reverse_proxy 127.0.0.1:8080`).
  - **Traefik:** preserves `Host` by default (`passHostHeader: true`).
  - **Nginx:** explicitly set `proxy_set_header Host $http_host;` (along with `X-Forwarded-Proto $scheme`).
  - See `docs/HOMELAB.md` for complete copy-paste proxy snippets.

---

## Post-Deploy Verification & Feature Smoke Checklist

Run through these checks right after bringing up the stack:

1. **Container & `/healthz` check:**
   ```bash
   curl -fsS http://<docker-host>:8080/healthz
   ```
   Confirm `"status":"ok"`, `schedule_mode` (`run_at` or `interval`), `next_run_at`, and `last_run`.
2. **Initial ingest logs:**
   ```bash
   docker compose logs --tail=50 aggregator
   ```
   Look for `edition YYYY-MM-DD updated (scheduled):` (or `edition YYYY-MM-DD ready:` for one-shot `openlede ingest`) and inspect `sources ok`, `failed`, and `paywalled skipped`.
3. **Cross-container refresh coordination:**
   Click **Refresh Edition** in the Web UI header. Confirm header status transitions (`Refresh queued` → `Refresh in progress` → updated timestamp) as `aggregator` polls SQLite every ~2 seconds.
4. **Sources & adapters (`/sources`):**
   - Test adding a plain website URL to confirm feed auto-discovery.
   - Test at least one non-RSS adapter (`github-releases`, `reddit`, `lemmy`, `mastodon`, or `bluesky`).
   - Verify **Export OPML** (`/sources/export.opml`) downloads cleanly.
5. **Interests & ranking (`/interests`):**
   - Confirm child interests rank above broad parents and `exclude` terms suppress unwanted articles.
6. **Paywall & reader features:**
   - Test **Read** / **Saved** toggles, `/search` (SQLite FTS5), and one-click **Mark paywalled** on a story (or adding/removing a test domain on `/sources`).
7. **Cross-day dedup (day 2+):**
   - Confirm stories already covered within `cross_day_lookback_days` (default `7`) do not repeat unless they gather `min_update_articles` (default `2`) new corroborating articles.

---

## Troubleshooting Matrix

| Symptom | Likely Cause | Fix |
|---|---|---|
| `POST` actions in Web UI fail with `403 Forbidden` behind reverse proxy | Reverse proxy rewrites or strips the `Host` header, tripping `http.CrossOriginProtection` CSRF validation | Configure proxy to preserve `Host` (e.g. Nginx `proxy_set_header Host $http_host;`) and ensure HTTPS/Origin scheme matches. |
| Docker pull fails for `ghcr.io/jcucci/openlede:latest` | GHCR package is private or Portainer lacks GHCR registry auth | Make the GHCR package public on GitHub, configure GHCR registry credentials in Portainer, or build locally with `docker compose up -d --build`. |
| Edition builds with `0 stories` | Interest keywords too narrow, `edition.min_relevance_score` too high, all feeds failed, or `max_article_age_hours` (48h) excluded older feeds | Check `aggregator` logs and `/sources` health; verify at least one source fetched recent items; test broadening keywords or lowering `min_relevance_score`. |
| Ollama summaries fall back to `extractive` | Container cannot reach Ollama (`127.0.0.1` inside container is the container itself, not the Docker host) or model not pulled | Set `OPENLEDE_AI_ENDPOINT=http://host.docker.internal:11434` (or LAN IP), bind Ollama to the Docker bridge IP (or `0.0.0.0:11434` with host firewall rules restricting TCP `11434` to the Docker subnet/trusted LAN, since Ollama has no built-in auth), and ensure the model (default `llama3.2`) is pulled (`ollama pull llama3.2`). |
| Embeddings not activating in Portainer / Docker | `OPENLEDE_EMBED_*` env vars not passed into `aggregator` container, or `nomic-embed-text` model not pulled | Add `OPENLEDE_EMBED_ENABLED=true`, `OPENLEDE_EMBED_PROVIDER`, `OPENLEDE_EMBED_ENDPOINT`, `OPENLEDE_EMBED_MODEL` to `aggregator` (or configure `embeddings:` in mounted `config.yaml`) and pull the embedding model. |
| SQLite permission errors after manual backup/restore | Files in `/data` owned by `root` instead of UID/GID `10001` (`openlede`) | Stop containers and `chown -R 10001:10001 /data` inside a helper container; remove stale `openlede.db-wal` / `openlede.db-shm` before restarting after a restore. |
| Source shows repeated failures / backoff in `/sources` | Dead URL, site blocking user-agent, or temporary rate limit (e.g. Reddit/GitHub) | Inspect error message on `/sources`, click **Retry** to re-test, verify URL directly, or disable/replace the source. |
| Edited `config.yaml` changes didn't remove old sources/interests | `SeedFromConfig` only runs once; `sync-config` upserts and never deletes | Delete or pause unwanted items in `/sources` or `/interests` (or reset the SQLite volume during initial testing). |

---

## WAL-Safe SQLite Backup & Restore

Find the actual Docker volume name first:
```bash
docker volume ls | grep openlede-data
```

### Online WAL-Safe Backup (No Downtime)

Runs SQLite `.backup` as UID `10001` (`openlede`) so active `-wal`/`-shm` ownership stays intact:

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

### Restore From a `.db` Snapshot

1. Stop both `aggregator` and `web` (`docker compose stop` or stop stack in Portainer).
2. Remove stale WAL/SHM files, copy the snapshot, and restore UID/GID `10001`:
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
3. Restart the stack and verify `GET /healthz` and the Web UI.
