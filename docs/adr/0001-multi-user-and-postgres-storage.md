# ADR-0001: Multi-User Isolation and Optional Postgres Storage Readiness

- **Status:** Accepted (Phases 3A–3B implemented; Phases 3C–3D planned)
- **Date:** 2026-12-05
- **Issue:** [#14 — Multi-user and Postgres storage readiness (Phase 3 / product path)](https://github.com/jcucci/openlede/issues/14)

---

## 1. Context & Problem

OpenLede was built as a calm, personal, self-hosted daily news briefing backed by a single SQLite file (WAL mode, pure-Go `modernc.org/sqlite`, zero external services). That architecture makes local binaries and two-container homelab Docker/Portainer deployments (`aggregator` + `web`) effortless to operate.

If OpenLede expands into a family/team deployment or a hosted multi-user product, two structural limitations emerge:

1. **Concrete storage coupling:** Until this ADR, `internal/pipeline`, `internal/web`, and `cmd/openlede` depended directly on `*store.Store` (SQLite), preventing alternate backends (such as Postgres) or lightweight non-SQLite test doubles.
2. **Global single-tenant schema:** Tables such as `sources`, `interests`, `blocked_domains`, `editions`, `stories`, `published_articles`, `published_stories`, and `meta` assume a single global user (`UNIQUE(url)`, `UNIQUE(path)`, `PRIMARY KEY (edition_date)`).

### Non-Negotiable Design Constraints

- **Zero-ops SQLite remains the default forever.** Running `openlede run` or the homelab Portainer stack requires **no** external database server, **no** external IdP/SSO stack, and **no** mandatory environment variables.
- **Secure-by-default built-in auth with zero-friction opt-out.** As of Phase 3B, `auth.mode` defaults to `"local"` (built-in family accounts bootstrapped via `/setup`), with explicit opt-out to `auth.mode: "none"` for single-user local/private-network deployments and `storage.driver` remaining `"sqlite"` by default.
- **Preserve the pure-Go binary story.** Any future Postgres driver should remain pure Go (no CGO) so cross-compilation and minimal scratch/distroless container images continue to work.

---

## 2. Decision 1: Storage Abstraction (`store.Repository`)

### 2.1 Interface Composition (Implemented in Phase 3A)

`internal/store/repository.go` defines composable, domain-focused sub-interfaces that compose into `store.Repository`:

| Interface | Responsibility |
|---|---|
| `SourceRepository` | Feed CRUD, OPML bulk import, fetch health, conditional GET validators, exponential backoff |
| `InterestRepository` | Hierarchical topic tree CRUD, enable/disable, atomic descendant path updates |
| `ArticleRepository` | Article upsert, paywall marking, topic rescoring, recent article queries, pruning |
| `BlockedDomainRepository` | Custom paywall domain blocklist and retroactive article marking |
| `EmbeddingRepository` | Cached float32 vector blobs for articles and interest nodes |
| `EditionRepository` | Daily edition persistence, stories, read/saved state, archive FTS search, cross-day history |
| `RuntimeRepository` | Config seeding/sync, scheduler state, last-run telemetry, cross-process refresh coordination |
| `Repository` | Embeds `io.Closer` + all 7 domain sub-interfaces |

`*store.Store` (SQLite) satisfies `store.Repository` (verified at compile time via `var _ Repository = (*Store)(nil)`). `store.OpenFromConfig(cfg.Storage)` selects the backend, defaulting empty or `"sqlite"` `storage.driver` to `store.Open(cfg.SQLitePath)`.

All higher layers (`internal/pipeline`, `internal/web`, `cmd/openlede`) depend on `store.Repository` (or its narrower sub-interfaces), never on concrete `*store.Store`.

### 2.2 Tenant Scoping API Pattern (Planned for Phase 3B)

When multi-user mode is introduced, every user-owned query must be scoped to a tenant. Three API options were evaluated:

| Option | Shape | Pros | Cons |
|---|---|---|---|
| **A. Context-carried `user_id`** | `store.WithUserID(ctx, id)` read inside repo | Zero signature churn | Implicit; easy for a handler or background job to forget middleware and silently fall back to user 1 |
| **B. Explicit user-scoped handle** *(Recommended)* | `repo.ForUser(userID int64) Repository` (plus `UserRepository` for account lifecycle) | Explicit tenant boundary at handler/job entry; zero signature churn on existing `Repository` methods; single-user mode simply uses the default handle bound to `DefaultUserID = 1` | Requires constructing a lightweight shallow wrapper struct per request (`&Store{db: s.db, userID: id}`) |
| **C. `userID` arg on every method** | `ListSources(ctx, userID, onlyEnabled)` | Visible at every call site | Noisy across single-user code and tests; duplicates tenant plumbing everywhere |

**Recommendation:** Adopt **Option B (`ForUser(userID)`)** paired with `const DefaultUserID int64 = 1`.
- In single-user mode (`auth.mode: "none"`), `OpenFromConfig` returns a repository bound to `DefaultUserID = 1`, requiring zero changes in single-user callers.
- In multi-user mode, auth middleware binds `userRepo := s.Store.ForUser(user.ID)` onto the request (and the scheduler loops over active users, creating a `pipeline.New(cfg, baseStore.ForUser(u.ID))` per user).
- On Postgres, `ForUser` can additionally issue `SET LOCAL app.current_user_id = $1` inside transactions to enforce **Row-Level Security (RLS)** as defense-in-depth against missing `WHERE user_id = $1` predicates.

---

## 3. Decision 2: Multi-User Schema & Isolation Design

### 3.1 `users` Table & Sentinel Local User

Introduce a `users` table seeded with a deterministic sentinel row (`id = 1`) so existing single-user data maps cleanly with zero migration friction:

```sql
CREATE TABLE IF NOT EXISTS users (
    id               INTEGER PRIMARY KEY AUTOINCREMENT, -- Postgres: BIGINT GENERATED BY DEFAULT AS IDENTITY
    external_subject TEXT NOT NULL UNIQUE,              -- 'local' for single-user; OIDC 'sub' or proxy username
    email            TEXT NOT NULL DEFAULT '',
    display_name     TEXT NOT NULL DEFAULT '',
    role             TEXT NOT NULL DEFAULT 'member',    -- 'admin' | 'member'
    timezone         TEXT NOT NULL DEFAULT 'UTC',
    enabled          INTEGER NOT NULL DEFAULT 1,        -- Postgres: BOOLEAN NOT NULL DEFAULT TRUE
    created_at       TEXT NOT NULL,                     -- Postgres: TIMESTAMPTZ NOT NULL
    last_seen_at     TEXT                               -- Postgres: TIMESTAMPTZ
);

INSERT OR IGNORE INTO users (id, external_subject, display_name, role, created_at)
VALUES (1, 'local', 'Local Reader', 'admin', strftime('%Y-%m-%dT%H:%M:%SZ', 'now'));
-- Postgres: INSERT INTO users (id, external_subject, display_name, role, created_at)
--           VALUES (1, 'local', 'Local Reader', 'admin', NOW()) ON CONFLICT (id) DO NOTHING;
```

### 3.2 Scoping Matrix (User-Scoped vs. Shared Data)

| Table | Scoping | Key / Unique Constraint Change | Notes |
|---|---|---|---|
| `sources` | **User-scoped** | `UNIQUE(user_id, url)` | Each user manages their own feeds, enable/pause flags, and license preferences |
| `interests` | **User-scoped** | `UNIQUE(user_id, path)` | Per-user topic trees, weights, keywords, exclusions; parent FK validated within same `user_id` |
| `interest_embeddings` | **User-scoped** (via `interest_id`) | `PRIMARY KEY (interest_id)` | Inherits isolation via FK to `interests(id) ON DELETE CASCADE` |
| `blocked_domains` | **User-scoped** | `PRIMARY KEY (user_id, domain)` | One user's custom paywall blocklist does not alter another user's edition |
| `editions` | **User-scoped** | `PRIMARY KEY (user_id, edition_date)` | Each user receives their own daily edition per `YYYY-MM-DD` (in their timezone) |
| `stories` | **User-scoped** | `UNIQUE(user_id, edition_date, cluster_key)` | FK to `editions(user_id, edition_date)`; per-user `read_at` and `saved` flags stay directly on `stories` |
| `story_articles` | **User-scoped** (via `story_id`) | `PRIMARY KEY (story_id, article_id)` | Inherits isolation via FK to `stories(id) ON DELETE CASCADE` |
| `published_articles` | **User-scoped** | `PRIMARY KEY (user_id, edition_date, article_id, content_hash)` | Cross-day dedup is strictly per user |
| `published_stories` | **User-scoped** | `UNIQUE(user_id, edition_date, title, cluster_signature)` | Cross-day update tracking is strictly per user |
| `stories_fts` / search index | **User-scoped** | Filter joined `stories.user_id = ?` | Never leak another user's stories in archive search |
| `meta` / `runtime_state` | **Split** | Global keys (`scheduler_state`) vs per-user keys (`user:<id>:refresh_requested`, `user:<id>:last_run_stats`) or dedicated `user_runtime_state(user_id PRIMARY KEY, ...)` | Allows independent manual refreshes and run stats per user |

### 3.3 `articles` & `article_embeddings`: Two-Stage Evolution

There is a meaningful architectural trade-off between simplicity and fetch deduplication for `articles`:

- **Stage 1 — Strict Per-User Isolation (Recommended for Family / Small Team, up to ~50 users):**
  - Add `user_id INTEGER NOT NULL DEFAULT 1` to `articles` with `UNIQUE(user_id, canonical_url)`.
  - `article_embeddings` remains keyed by `article_id` (`ON DELETE CASCADE`).
  - **Why start here:** Minimal schema churn, zero risk of cross-tenant leakage of per-user `paywall_status` overrides or `allow_copy` full-text permissions, and every existing query only adds `AND user_id = ?`.
- **Stage 2 — Shared Canonical Fetch Cache (Optional for Hosted SaaS, 100+ users):**
  - Normalize into shared `feeds` (`url UNIQUE`, shared `etag`/`last_modified`/backoff) + `user_sources (user_id, feed_id, name, enabled, allow_full_copy)` + shared `articles` (`canonical_url UNIQUE`) + shared `article_embeddings`.
  - Move per-user relevance scoring out of `articles` into `user_article_scores (user_id, article_id, matched_topics_json, relevance_score)`.
  - **License & paywall safety rule for Stage 2:** Never share `full_text` from a user-specific `allow_full_copy` override across tenants; only share `full_text` when the page itself carries an automatically verified permitted open license (`CC-BY`, `CC0`, etc.). Per-user `blocked_domains` must be evaluated at scoring/render time rather than mutating the shared `articles.paywall_status`.

### 3.4 Zero-Loss SQLite Upgrade Path

Existing single-user SQLite databases upgrade automatically inside a single `BEGIN IMMEDIATE` migration transaction:
1. Create `users` table and seed `id = 1 ('local')`.
2. Recreate/migrate tables whose `UNIQUE` or `PRIMARY KEY` constraints must include `user_id` (SQLite requires table-rebuild for PK/UNIQUE changes), copying all existing rows with `user_id = 1`.
3. Verify `PRAGMA foreign_key_check` before `COMMIT`.
4. Record the migration version in a new `schema_migrations` table so the upgrade runs once.

---

## 4. Decision 3: Optional Postgres Backend Migration Plan

### 4.1 Driver & Package Structure

- **Package:** `internal/store/postgres` implementing `store.Repository` (or registered via a lightweight backend registry in `internal/store` so `cmd/openlede` does not need driver-specific branches).
- **Driver:** `github.com/jackc/pgx/v5/pgxpool` (pure Go, CGO-free, native `COPY`, prepared statement caching, `LISTEN`/`NOTIFY`, and `pgvector` compatibility).
- **Config (`storage` block, opt-in):**
  ```yaml
  storage:
    driver: "postgres"                     # default: "sqlite"
    dsn: ""                                # or OPENLEDE_POSTGRES_DSN (preferred for secrets)
    max_open_conns: 20                     # optional pool tuning
  ```
  Single-user deployments never set `driver` or `dsn` and continue using `storage.sqlite_path` (`data/openlede.db`).

### 4.2 SQLite → Postgres Feature Translation

| Current SQLite Implementation (`internal/store/store.go`) | Postgres Equivalent (`internal/store/postgres`) |
|---|---|
| `INTEGER PRIMARY KEY AUTOINCREMENT` | `BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY` |
| Positional `?` parameters | Numbered `$1, $2, ...` parameters |
| `INSERT OR IGNORE INTO ...` | `INSERT INTO ... ON CONFLICT (...) DO NOTHING` |
| `INSERT OR REPLACE INTO ...` | `INSERT INTO ... ON CONFLICT (...) DO UPDATE SET ...` |
| `TEXT` RFC3339 timestamps | `TIMESTAMPTZ` (scanned natively into `time.Time`) |
| `INTEGER` booleans (`0`/`1`) | `BOOLEAN` |
| `PRAGMA busy_timeout` + `BEGIN IMMEDIATE` | Standard MVCC `BeginTx` + row-level `SELECT ... FOR UPDATE` (for `ClaimRefreshRequest`) and `pg_advisory_lock` (for startup migrations) |
| `stories_fts` (`FTS5` virtual table + `snippet()` using `\x1e`/`\x1f`) | Denormalized `source_names TEXT NOT NULL DEFAULT ''` column on `stories` feeding a generated `search_tsv tsvector` column (or `search_tsv` updated explicitly inside `SaveEdition`, mirroring `upsertStoryFTSTx`, since Postgres generated columns cannot run subqueries across `story_articles`/`articles`/`sources`) + `GIN` index + `websearch_to_tsquery('simple', $1)` + `ts_rank_cd` + `ts_headline(..., 'StartSel=' \|\| E'\x1e' \|\| ', StopSel=' \|\| E'\x1f')` — preserves the exact `FTSSnippetStart`/`FTSSnippetEnd` HTML escaping contract |
| `article_embeddings.vector` / `interest_embeddings.vector` (`BLOB`) | `BYTEA` for drop-in parity; optional `pgvector` (`vector(N)` + HNSW index) when server-side ANN search is needed |
| `meta` table polling (`ClaimRefreshRequest` every 2s) | `refresh_jobs` queue table claimed with `SELECT ... FOR UPDATE SKIP LOCKED`, optionally accelerated by `LISTEN openlede_refresh` / `NOTIFY` |
| Single-process `PRAGMA table_info` schema checks | Versioned embedded SQL migrations (`//go:embed migrations/*.sql`) tracked in `schema_migrations (version INT PRIMARY KEY, applied_at TIMESTAMPTZ)` |
| Application-only filtering | Application `WHERE user_id = $1` **plus** optional Postgres Row-Level Security (`CREATE POLICY ... USING (user_id = current_setting('app.current_user_id')::bigint)`) |

### 4.3 Contract Testing & Data Migration

1. **Shared contract test suite:** `internal/store/storetest` exports `RunRepositoryContract(t, newRepo)` covering sources, interests, blocked domains, articles, embeddings, editions, stories, search, and runtime coordination. Both `internal/store` (SQLite) and the future `internal/store/postgres` package import and run this exact same suite (against a test Postgres instance via `OPENLEDE_TEST_POSTGRES_DSN` / Testcontainers) to guarantee behavioral parity.
2. **One-time SQLite → Postgres migration command:** Add `openlede db migrate --from sqlite:///data/openlede.db --to postgres://...` (Phase 3C) that reads all entities from SQLite via `Repository` (or dedicated export cursor), bulk-inserts them into Postgres under a target `user_id` inside a transaction, advances Postgres identity sequences for every `GENERATED BY DEFAULT AS IDENTITY` table (`SELECT setval(pg_get_serial_sequence('<table>', 'id'), COALESCE(MAX(id), 1), MAX(id) IS NOT NULL) FROM <table>` for `users`, `sources`, `interests`, `articles`, `stories`, `published_stories`), and verifies row counts before committing.

---

## 5. Decision 4: Lightweight Authentication Evaluation

Authentication is controlled by `auth.mode`, which defaults to `"local"` (secure-by-default built-in family accounts with first-run `/setup`) and can be set to `"proxy"` (trusted reverse-proxy SSO) or explicitly opted out with `"none"` for single-user local/private-network deployments.

### 5.1 Evaluated Modes

| Mode | Target Deployment | How It Works | Ops Complexity | Pros | Risks / Guardrails |
|---|---|---|---|---|---|
| **`local`** *(default, Phase 3B implemented)* | Family / household or personal self-hosted deployment without external SSO | Built-in `/setup` (first-run admin bootstrap when 0 password users exist), `/login`, `/logout`, `/admin/users` (admin-only family management), and `openlede user` CLI. Passwords hashed with Argon2id (`m=64 MiB, t=3, p=1`, unique 16-byte `crypto/rand` salt, PHC format, verified via `subtle.ConstantTimeCompare`). Opaque 32-byte `crypto/rand` session tokens stored strictly as SHA-256 hashes at rest in `sessions` table with `HttpOnly; SameSite=Lax` cookies (`Secure` auto-enabled on HTTPS / trusted `X-Forwarded-Proto: https`) | **Very Low** | Secure out of the box; zero external IdP required; works on plain LAN HTTP or HTTPS; preserves existing single-user data on upgrade | Brute-force protection via per-IP and per-username sliding-window rate limiting + bounded Argon2id concurrency on `POST /login`; last-enabled-admin disable/demotion guard; session revocation on logout, re-login, disable, and password reset |
| **`proxy`** *(Phase 3B, implemented)* | Multi-user homelab / family behind Authelia, Authentik, Caddy, Traefik, or Tailscale | Reads a single configured identity header set (defaults strictly to `Remote-User`, `Remote-Email`, `Remote-Name` with no cross-family fallback; configure `proxy_headers.user: "Tailscale-User-Login"` explicitly for Tailscale Serve), auto-provisions/looks up row in `users`, scopes request via `ForUser(user.ID)` | **Very Low** | Reuses existing homelab SSO; zero password/session storage in OpenLede; zero extra UI screens | **Critical:** Requires explicit `auth.trusted_proxies` CIDRs (e.g. `127.0.0.1/32`, `172.16.0.0/12`), fails closed at startup if unset/invalid, and rejects identity headers from untrusted remote IPs with `403` |
| **`none`** *(explicit opt-out)* | Local desktop, personal LAN / Tailscale homelab | No login, no sessions; binds all requests to `DefaultUserID = 1` | **Zero** | Zero login friction when explicitly opted out | Rely on LAN/VPN or external reverse proxy if exposed |
| **`oidc`** *(Phase 3D)* | Hosted product / team / SaaS | Authorization Code + PKCE flow against any OIDC IdP (Pocket ID, Keycloak, Authentik, Google, GitHub via Dex); stores opaque random session tokens (SHA-256 hashed at rest) in the `sessions` table with `HttpOnly; Secure; SameSite=Lax` cookies | **Medium** | Industry standard; supports orgs/SSO; no passwords stored in OpenLede | Needs `auth.public_url`, state/nonce validation, cookie secret/session expiry, and optional invite-only allowlist (`auth.allowed_domains` / `auth.allow_signup`) |
| **`passkeys`** *(Phase 3D, optional)* | Self-hosted family or small standalone hosted instance without external IdP | WebAuthn (`go-webauthn/webauthn`) credential registration + assertion ceremonies backed by `webauthn_credentials` table + sessions | **Medium–High** | Passwordless, phishing-resistant, no external IdP needed | Requires HTTPS/valid RP ID (`localhost` or real domain), invite/bootstrap flow for first admin, and recovery codes for lost authenticators |

### 5.2 Security & CSRF Compatibility

- OpenLede already wraps all routes with Go's `http.NewCrossOriginProtection()` (`Sec-Fetch-Site` / `Origin` checks) and strict security headers (`X-Frame-Options: DENY`, `CSP`, `Referrer-Policy: no-referrer`).
- All auth modes preserve this CSRF protection; OIDC/passkey cookie sessions use `SameSite=Lax; HttpOnly; Secure` (with `Secure` auto-enabled on HTTPS / `X-Forwarded-Proto: https` from trusted proxies).
- Multi-user hosted deployments should also enforce per-user resource quotas (max sources, max interests, max OPML upload size, per-user refresh cooldown) and keep existing SSRF protections (`ingest.Fetcher.AllowPrivateNetworks = false`) strictly enforced.

### 5.3 Recommended Auth Rollout Order

1. **Default (`local`, implemented in Phase 3B)** — Secure-by-default built-in salted Argon2id local login + `/setup` + `/admin/users` for personal and family homelabs without an external IdP.
2. **Reverse-proxy SSO (`proxy`, implemented in Phase 3B) & explicit opt-out (`none`)** — Fail-closed reverse-proxy header auth for homelabs running Authelia, Authentik, Caddy, Traefik, or Tailscale, plus explicit `auth.mode: "none"` for trusted single-user local setups.
3. **Hosted / team (`oidc`, Phase 3D)** — Standard path for hosted/team deployments.
4. **Optional (`passkeys`, Phase 3D)** — Add only if standalone self-hosted multi-user demand warrants maintaining WebAuthn ceremonies and account recovery.

---

## 6. Decision 5: Multi-User Ingestion & Scheduling

Today `openlede daemon` runs a single `pipeline.Pipeline` against the single global store. In multi-user mode:

- **Per-user pipeline runs:** The scheduler iterates enabled users whose `timezone` schedule is due (or who have a pending row in `refresh_jobs`), instantiates `pipeline.New(cfg, baseRepo.ForUser(u.ID))`, and runs with a bounded worker pool (`max_concurrent_users`) so one slow feed or LLM call cannot starve other users.
- **Horizontal scaling (Postgres):** Multiple `aggregator` replicas can claim user refresh jobs concurrently via `SELECT ... FOR UPDATE SKIP LOCKED` without duplicate edition builds.
- **Single-user parity:** When `auth.mode == "none"`, the scheduler runs a single pass for `DefaultUserID = 1`, keeping memory and CPU footprint identical to today.

---

## 7. Phased Roadmap

| Phase | Scope | Status |
|---|---|---|
| **Phase 3A** | Extract `store.Repository` + domain sub-interfaces, add `store.OpenFromConfig` (SQLite default), decouple `pipeline`, `web`, and `cmd/openlede`, add repository contract & interface tests, publish ADR-0001 | **Completed** |
| **Phase 3B** | Add `users` table + `user_id` scoping + `Repository.ForUser(userID)` + multi-user scheduler + built-in `auth.mode: "local"` default (Argon2id passwords, SHA-256 sessions, `/setup`, `/login`, `/logout`, `/admin/users`, `openlede user` CLI), `auth.mode: "proxy"` (fail-closed `trusted_proxies` allowlist), and explicit `auth.mode: "none"` opt-out | **Completed** |
| **Phase 3C** | Add `internal/store/postgres` (`pgxpool`), versioned `schema_migrations`, Postgres `tsvector` search, `SKIP LOCKED` refresh queue, RLS policies, and `openlede db migrate` | Planned |
| **Phase 3D** | Multi-user scheduler fan-out, per-user quotas, `auth.mode: "oidc"` (and optional passkeys), and Stage 2 shared feed/article fetch cache if hosted scale requires it | Planned |

---

## 8. Consequences & Risks

- **Positive:** `pipeline`, `web`, and `cmd/openlede` are immediately testable with lightweight non-SQLite fakes and ready for a Postgres implementation without touching business logic or HTTP handlers.
- **Positive:** Single-user SQLite deployments experience zero breaking changes, zero new dependencies, and zero additional configuration.
- **Risk — Interface drift:** As new features add persistence methods, they must be added to the appropriate sub-interface in `internal/store/repository.go` and covered by `runRepositoryContractTests` so future backends do not diverge silently.
- **Risk — Proxy header spoofing in Phase 3B:** Mitigated by requiring an explicit `trusted_proxies` CIDR list and failing closed at startup if `auth.mode == "proxy"` without trusted proxies configured.
- **Risk — SQLite table-rebuild migrations in Phase 3B:** Mitigated by backing up/testing migration paths against legacy Phase 1/2 SQLite snapshots in automated tests before enabling multi-user schema changes.
