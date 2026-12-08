# OpenLede UI Design & Penpot MCP Iteration Workflow

OpenLede uses **Penpot** connected to AI coding agents via the official **Penpot MCP server** (`penpot/penpot-mcp` / Penpot Remote MCP) for fast, visual human + AI design iteration before and during implementation in `internal/web/static/style.css` and `internal/web/templates/*.html`.

---

## 1. Penpot Workspace Structure (`OpenLede UI`)

Keep the `OpenLede` project's primary design file (`OpenLede UI`) organized into four pages:

| Page | Purpose |
| --- | --- |
| **`Tokens & Components`** | Live color swatches, typography scale, buttons, theme toggle, pills/badges, code chips, and story card states bound to Light/Dark tokens. |
| **`Desktop (1440px)`** | As-built baseline frames of OpenLede's desktop views (`01` Daily Edition through `08` Auth & Admin). |
| **`Mobile (390px)`** | As-built baseline frames at the `<= 640px` mobile breakpoint (`M01` Daily Edition through `M05` Search & Sources). |
| **`Explorations`** | Sandbox for side-by-side layout/component prototypes for upcoming UI issues (`#59`, `#61`, `#62`, `#64`, etc.). |

### Live Light / Dark Design Tokens
Tokens in Penpot are organized into three sets and one theme group (`Color Mode`):
- **`Global`**: Font families (`Inter`, `Source Serif 4`, `JetBrains Mono`), editorial type scale, radii (`4px`–`999px`), spacing, and layout widths.
- **`Light`**: All 34 color tokens from `:root[data-theme="light"]` in `internal/web/static/style.css`.
- **`Dark`**: Exact matching 34 color tokens from `:root[data-theme="dark"]` in `internal/web/static/style.css`.
- **Themes (`Color Mode`)**: `Light` (`Global` + `Light`) and `Dark` (`Global` + `Dark`). Toggling the active theme in Penpot's **Tokens** panel flips every screen between Light and Dark mode live.

---

## 2. Keeping CSS Tokens & Penpot in Sync

`internal/web/static/style.css` is the source of truth for OpenLede's CSS custom properties.

Regenerate the Penpot-importable W3C DTCG JSON snapshot at `docs/design/tokens.json` whenever `:root` theme variables change:

```bash
make export-tokens
```

This runs `scripts/penpot-tokens/main.go`, which:
1. Parses `:root`, `:root[data-theme="light"]`, and `:root[data-theme="dark"]` from `internal/web/static/style.css`.
2. Verifies **strict Light/Dark parity** (also enforced automatically in CI via `go test ./...` in `scripts/penpot-tokens/main_test.go`).
3. Writes deterministic W3C DTCG JSON with `Global`, `Light`, `Dark` sets, `$metadata`, and `$themes` to `docs/design/tokens.json`.

To import updated tokens into Penpot manually, open **Tokens → Tools → Import JSON** and select `docs/design/tokens.json` (or ask your connected AI agent to upsert changed tokens directly via Penpot MCP).

---

## 3. Connecting Penpot MCP to Your AI Agent

> **Security Rule — Zero Credentials in Git**
> Never commit Penpot MCP keys, `userToken` URLs, or personal `mcp_config.json` files into this repository. Keep MCP credentials strictly in machine-local user configuration (e.g., `~/.gemini/config/mcp_config.json`).

### Option A: Penpot Hosted Remote MCP (`design.penpot.app` — Recommended)

Requires zero local Node daemons or plugin manifests:

1. In Penpot (`https://design.penpot.app`), open **Your Account → Integrations → MCP Server** and enable it.
2. Generate an **MCP Key** and copy your Streamable HTTP URL (`https://design.penpot.app/mcp/stream?userToken=...`).
3. Add it to your **machine-local** AI client config:
   - **Antigravity (`agy`)** — `~/.gemini/config/mcp_config.json`:
     ```json
     {
       "mcpServers": {
         "penpot": {
           "url": "https://design.penpot.app/mcp/stream?userToken=YOUR_MCP_KEY"
         }
       }
     }
     ```
     Then run `/mcp` inside `agy` to load the server without restarting.
   - **Claude Code / Cursor / other MCP clients**: Point a Streamable HTTP server named `penpot` to the same URL (or use Penpot's OAuth URL `https://design.penpot.app/mcp/stream` for clients with native remote MCP OAuth).
4. Open `OpenLede UI` in your browser and click **MCP → Connect** in Penpot's top toolbar. Keep the tab open while iterating.

### Option B: Local / Self-Hosted `penpot/penpot-mcp`

For self-hosted Penpot instances or fully local WebSocket execution (requires Node.js 22+ and `npm`/`npx`):

1. Start the official Penpot MCP + Plugin server locally:
   ```bash
   npx -y @penpot/mcp@stable
   ```
   *(Or clone `https://github.com/penpot/penpot-mcp` and run `npm install && npm run bootstrap`.)*
2. In your Penpot file, open **Plugins → Load from URL** and load `http://localhost:4400/manifest.json`, then click **Connect to MCP server** inside the plugin panel.
3. Point your local MCP client config to the Streamable HTTP endpoint `http://localhost:4401/mcp`:
   ```json
   {
     "mcpServers": {
       "penpot": {
         "url": "http://localhost:4401/mcp"
       }
     }
   }
   ```

---

## 4. Bidirectional Human + AI Iteration Loop

*(This workflow is also enforced for frontend/UI GitHub issues via [AGENTS.md](../AGENTS.md) and the workspace skill [`.agents/skills/openlede-ui-design/SKILL.md`](../.agents/skills/openlede-ui-design/SKILL.md).)*

1. **Code → Design**: Keep baseline screens in `Desktop (1440px)` and `Mobile (390px)` aligned with `style.css` and `internal/web/templates/*.html`. Run `make export-tokens` when tokens change.
2. **Explore in Penpot (`Explorations`)**: Ask the AI agent to generate 2–3 distinct layout or component explorations bound to OpenLede's live tokens, then visually inspect them in Light and Dark modes.
3. **Human Tweak & Selection**: Directly adjust spacing, copy, or hierarchy in Penpot—or select any shape and ask the agent to inspect `penpot.selection` and iterate on it.
   - *Tip for nested Flex boards:* A single click selects the outer artboard. Use **`Ctrl + Click`** (`Cmd + Click` on macOS) to deep-select any nested card, button, or text layer directly, or double-click to drill down layer by layer.
4. **Design → Code**: Once converged, have the agent read back exact spacing/typography/layout specs (`penpot.generateStyle`, `shape.tokens`, and `export_shape` visual verification) and map them back to OpenLede's semantic CSS custom properties (`var(--surface)`, `var(--accent-soft)`, etc.) in `internal/web/static/style.css` and `internal/web/templates/*.html`.

### Practical Tips for Reliable Penpot MCP Calls
- **Batch token bindings**: When building large screens via `execute_code`, collect shapes per `(tokenName, property)` and apply them in batches via `token.applyToShapes(shapes, [prop])` rather than calling `shape.applyToken(...)` dozens of times individually. This keeps calls well under the hosted MCP gateway's ~30s timeout.
- **Recovering from a timeout**: If a large remote call ever returns `Gateway Timeout`, toggle **MCP → Disconnect / Connect** (or refresh the Penpot tab and click **MCP → Connect**) before issuing the next call.
- **Always visually verify**: Use `export_shape` on specific board IDs (PNG) after creating or updating designs to verify wrapping, spacing, and flex auto-height before handing back to the user.

---

## 5. Validated First Iteration: Issue #59 Desktop Layout Spec (`Option C v2`)

As the end-to-end validation of this workflow, three `1440px` desktop layout concepts for **#59** were prototyped on the **`Explorations`** page (`Option A` Sticky Left Rail, `Option B` Broadsheet 2-Column Grid, and `Option C` Split Master-Detail Desk) and refined into the converged **`#59 Option C v2 — Converged Desktop Spec (1440px)`**:

### Agreed Layout & Visual Specs
- **Desktop Breakpoint (`>= 1080px`)**:
  - `.wrap` expands to `max-width: 1340px` (`padding: 20px 24px 40px`) on the Daily Edition desktop view.
  - **Compact Single-Row Masthead**: `OpenLede` (`28px` serif) + inline nav (`Daily Edition`, `Search`, `Sources`, `Interests`, optional `Admin`) on the left; inline status + monthly AI spend (`#64`), 3-way `Light | Dark | System` toggle, and compact `Refresh Edition` CTA on the right, over a `2px solid var(--text)` rule.
  - **Split Master-Detail Workspace**: CSS Grid `grid-template-columns: 420px minmax(0, 1fr); gap: 24px; align-items: start;`.
    - **Left Story Queue (`420px`)**: Sticky filter header (`Edition` selector, `Topic` dropdown, `All / Unread / Saved` pills) above scannable story cards:
      - *Active selected card*: `background: var(--accent-soft)`, `border: 1px solid var(--accent)`, `border-left: 3px solid var(--accent)`, `border-radius: 10px`.
      - *Unread card*: `background: var(--surface)`, `border: 1px solid var(--border)`.
      - *Read card* (aligning with `#62`): `background: var(--surface-subtle)`, muted serif title (`color: var(--muted)`), `✓ Read` meta indicator + `Read` badge.
      - Optional subtle footer keyboard shortcut hint (`j/k next · m mark read · s save · r reader`).
    - **Right Live Reading Pane (`minmax(0, 1fr)`, ~`896px` at `1440px`)**: Sticky/scrollable `var(--surface)` card (`padding: 26px 32px`, `border-radius: 10px`) displaying the selected story's topic eyebrow (`Story N of M`), `28px` serif H1, metadata + inline actions (`Mark read`, `Save`, primary `Reader View`), optimal reading-measure prose (`max-width: 680px` / `~66ch`, `1.04rem` / `1.74` line-height), and an embedded `var(--surface-subtle)` **Non-Paywalled Sources** panel with per-source `Reader View` and `Open ↗` actions.
- **Tablet & Mobile Fallback (`< 1080px` & `<= 640px`)**:
  - Gracefully collapses back to the single-column `Daily Edition` → `/stories/{id}` flow with canonical URLs preserved (progressive enhancement: selecting a story in the desktop queue updates the right pane via URL query/fetch or progressive JS while keeping `/stories/{id}` directly linkable and functional without JS).
