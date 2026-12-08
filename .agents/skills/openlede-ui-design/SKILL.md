---
name: openlede-ui-design
description: >-
  Guides collaborative human + AI UI design exploration and implementation for
  OpenLede using Penpot and the Penpot MCP server. Use when working on GitHub
  issues or tasks involving layout changes, responsive desktop/mobile UX, visual
  hierarchy, card/state styling, new views, or CSS design token updates in
  internal/web/static/style.css and internal/web/templates/*.html.
---

# OpenLede UI Design Iteration (Penpot + MCP)

Use this skill whenever a frontend task or GitHub issue benefits from visual exploration or layout alignment before editing `internal/web/static/style.css` and `internal/web/templates/*.html`.

For initial Penpot MCP setup, client configuration, and token export details, see [docs/DESIGN_WORKFLOW.md](../../../docs/DESIGN_WORKFLOW.md).

---

## 1. Decide Whether to Explore in Penpot

- **Use Penpot first** when the issue involves:
  - Desktop/mobile layout architecture or breakpoints (e.g. `#59`, `#61`)
  - Visual hierarchy, card/read-state styling, or information density (e.g. `#62`, `#64`)
  - New screens, multi-panel flows, or significant component changes
- **Skip Penpot and implement directly** when:
  - The GitHub issue already has an agreed, converged Penpot spec the user is ready to build, OR
  - The change is a trivial copy tweak, minor spacing bugfix, semantic HTML/ARIA fix, or non-visual refactor.

---

## 2. Preflight Checks

1. **Read the issue & existing specs:** Check the GitHub issue body and comments plus `docs/DESIGN_WORKFLOW.md` for any converged specs or related UI issues.
2. **Inspect current code:** Read the relevant template(s) in `internal/web/templates/*.html` and styles/tokens in `internal/web/static/style.css`.
3. **Check Penpot MCP availability:**
   - If the `penpot` MCP server is available, call `high_level_overview` once (if not already read in this session) and verify `OpenLede UI` is connected (`Tokens & Components`, `Desktop (1440px)`, `Mobile (390px)`, `Explorations`).
   - If `penpot` MCP is not connected (or returns `Gateway Timeout`), briefly ask the user to open `OpenLede UI` in Penpot and click **MCP → Connect** (or toggle Disconnect/Connect) before continuing—or confirm if they want to skip Penpot for this task.

---

## 3. Explore & Refine in Penpot (`Explorations` Page)

1. **Propose 2–3 distinct, realistic options** on the **`Explorations`** page (never overwrite the as-built baseline frames on `Desktop (1440px)` or `Mobile (390px)` during exploration).
2. **Bind every shape to OpenLede's live Design Tokens** (`Global`, `Light`, `Dark` sets under `Color Mode` themes) so toggling Light ↔ Dark flips every exploration live:
   - Fonts: `Inter` (sans), `Source Serif 4` (serif), `JetBrains Mono` (mono).
   - Colors: `color.bg`, `color.surface`, `color.surface-subtle`, `color.text`, `color.muted`, `color.border`, `color.accent`, `color.accent-soft`, `color.badge.*`, etc.
3. **Penpot MCP execution guardrails:**
   - **Batch token bindings:** Cache active tokens in a `Map`, queue `(tokenName, prop) -> shapes[]` during creation, and apply once at the end via `token.applyToShapes(shapes, [prop])`. Build one screen per `execute_code` call so hosted MCP calls stay well under the ~30s gateway timeout.
   - **Clean Flex Layouts & names:** Avoid `/` in shape names, put per-side border widths (`strokeWidthTop/Right/Bottom/Left`) inside the `Stroke` object literal, and set `verticalSizing = 'auto'` on flex containers and `auto-height` text children.
   - **Always visually verify:** Call `export_shape` (`format: "png"`, specific board ID) and inspect the rendered image with `read_file` to catch clipping, wrapping, or alignment bugs before presenting to the user.
4. **Iterate with the user:**
   - Summarize trade-offs concisely and invite the user to toggle Light ↔ Dark or tweak/select elements in Penpot (remind them `Ctrl+Click` / `Cmd+Click` deep-selects nested flex cards).
   - Read user selections/edits via `penpot.selection` and extract exact layout/style specs via `penpot.generateStyle` and `shape.tokens`.
   - Refine the winning direction into a clearly named converged board (e.g., `#XX Option C v2 — Converged Spec`).

---

## 4. Record the Decision & Translate to Code

1. **Document converged specs on the GitHub issue:** Once the user approves a direction, offer to post a concise summary of the chosen Penpot board and key layout/token specs on the GitHub issue so future sessions have clear context.
2. **Implement faithfully in OpenLede's stack:**
   - Use semantic CSS custom properties (`var(--...)`) in `internal/web/static/style.css`—never hardcode raw hex values that break Light/Dark parity.
   - Preserve `@media (prefers-color-scheme: dark)` parity with `:root[data-theme="dark"]`.
   - Keep mobile (`<= 640px`) and tablet layouts clean, accessible, and progressive-enhancement friendly (zero frontend build step).
3. **Keep tokens & Penpot baselines synchronized:**
   - If `:root` CSS variables changed, run `make export-tokens` to regenerate `docs/design/tokens.json` and update Penpot's `Light`/`Dark`/`Global` token sets.
   - After UI changes are accepted, optionally refresh the corresponding baseline frame on `Desktop (1440px)` / `Mobile (390px)` so Penpot stays accurate for the next issue.
4. **Verify:** Run `go test ./...` (including `scripts/penpot-tokens` Light/Dark parity tests) and confirm zero credentials or local MCP configs are staged.
