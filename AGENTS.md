# OpenLede Repository Agent Guidelines

## Project Overview

OpenLede is a single-binary, zero-CGO Go web application with embedded HTML templates (`internal/web/templates/*.html`), vanilla CSS (`internal/web/static/style.css`), minimal progressive-enhancement JS (`internal/web/static/*.js`), and SQLite storage. There is no frontend build step or bundler—keep UI changes lightweight, calm, accessible, and fast.

## Frontend & UI Iteration Policy (Penpot + MCP)

When working on a GitHub issue or feature that touches `internal/web/static/style.css`, `internal/web/templates/*.html`, or UI flows:

1. **Check for an existing design spec first.** Inspect the GitHub issue comments and `docs/DESIGN_WORKFLOW.md` to see whether a converged Penpot design spec already exists (for example, `#59 Option C v2`).
2. **Use Penpot for non-trivial UI/UX work before coding.** For new layouts, responsive desktop/mobile UX changes, visual hierarchy/card state redesigns, or new screens, activate the **`openlede-ui-design`** skill (`.agents/skills/openlede-ui-design/SKILL.md`) to explore and converge on designs in Penpot (`OpenLede UI`) with the user before writing CSS/HTML.
   - *Skip Penpot* for trivial copy edits, small bugfixes, accessibility attribute fixes, or purely behavioral/backend changes where visual exploration adds no value.
3. **Preserve design tokens & theme parity.** Always style against semantic CSS custom properties (`var(--bg)`, `var(--surface)`, `var(--text)`, `var(--accent)`, etc.) in `internal/web/static/style.css` with strict Light and Dark parity (and `@media (prefers-color-scheme: dark)` mirrored).
4. **Sync tokens when CSS variables change.** Whenever `:root` theme variables in `internal/web/static/style.css` are added or modified, run `make export-tokens` to regenerate `docs/design/tokens.json` and update Penpot tokens to match.

## Security & Verification Guardrails

- **Never commit credentials or local runtime files.** Keep `config.yaml`, `*.db`, `.env`, API keys, and machine-local MCP configs (`~/.gemini/config/mcp_config.json`, Penpot `userToken` URLs) strictly outside the repository.
- **Verify before finishing.** Run `go test ./...` (which also validates Light/Dark CSS token parity via `scripts/penpot-tokens`).
