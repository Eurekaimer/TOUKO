# TOUKO Agent Notes

These notes apply to every agent working in this repository. Follow the user's
current request first; keep this file current when conventions change.

## Design philosophy (user preference)

TOUKO should feel like a **small, fast, quiet tool**, not a dashboard.

- **Minimal first.** Prefer removing a control, label, border, shadow, section
  or setting over adding one. A square block with black/white/gray and clean
  left/right alignment is the baseline visual language.
- **Ghostty-like restraint.** White page, light gray sidebar, black primary
  actions, thin gray dividers. Reserve color for errors, destructive actions and
  modified state. No decorative gradients, illustrations or extra cards.
- **Clear hierarchy, not documentation dumps.** UI must be self-evident. Put
  detailed explanations, tutorials and credential rules in a circular `?` icon
  (`title` + `aria-label`) shown on hover/focus. Do not place long technical
  paragraphs inside forms or settings. Keep one primary path visible and fold
  advanced options (`<details>`) until needed.
- **Aligned, predictable layout.** Labels, fields and actions align consistently;
  no ragged columns; avoid varying heights. Gallery cards use a fixed column
  width, fixed preview ratio, single-line title/tags and fixed-height footer;
  dates stay on one line. Every card must have the same size.
- **Sidebar is navigation, not a control panel.** Keep it collapsible
  (`Ctrl+B` / `⌘B`), readable and slightly larger than compact dashboard type.
  The top bar shows only the current repository name and status dot (click to
  connect / switch; details go in the hover title); keep only the settings
  entry at the bottom. Workspace lists are borderless trees with continuous
  solid 1px lines—never boxed cards or `└`/`--` ASCII connectors. Scrollbars
  must never cover text (reserve inset/gutter).
- **No second implementation.** Browser and desktop are thin entrypoints over
  one core in `internal/`. Do not duplicate gallery, upload, publish or
  workspace logic in a frontend or another package.
- **Settings are modular, like VSCode/Zed/Tern settings.** Group controls into
  named sections and switch between them; never dump every module's fields into
  one undifferentiated form. Keep only the active panel visible.
- **Code quality:** every code file must stay under 1000 lines, with small
  functions and no more than 3 levels of nested logic; return early and extract
  helpers instead of nesting. Split frontend code by feature: CSS files load in
  order (`base`, `shell`, `controls`, `gallery`, `dialogs`, `repository`,
  `responsive`, `library`, `settings`); classic JS modules load in dependency
  order (`core` → feature modules → `events` → `bootstrap`), all top-level
  declarations share one global lexical scope, and `index.html` includes
  `static/partials/*.html` through `static.go`. Never add a new monolith.
- **Interface copies stay short and friendly.** Prefer Chinese sentences a new
  user can scan in one pass; move “why/how” underneath `?`. Keep dynamic
  status/error text short enough for a single line where possible.

## Layout and build

- `internal/` — shared core: `app`, `domain`, `index`, `repository`, `github`,
  `localgit`, `image`, `staging`, `r2`, `credential`, `webview`, `webserver`.
- `apps/desktop` — native MyGo window (`bin/touko-desktop`).
- `apps/browser` — pure-Go browser mode, no GTK/WebKit (`bin/touko-browser`).
- `cmd/touko` — CLI; `touko serve` delegates to `internal/webserver.Run`
  (`bin/touko`).
- Build: `make all` / `make desktop` / `make browser` / `make cli`; details in
  `docs/build.md`. Release script and `packaging/PKGBUILD` build all three.

## Working rules

- Do not push, commit or alter user gallery data unless explicitly asked.
- Do not change omp defaults/global settings or persistent scheduled tasks for
  a one-off request; session-only configuration stays session-only.
- Reuse existing patterns before adding dependencies or modules. Fix root
  causes; keep performance/compatibility evidence measured, not claimed.
- When UI changes, rebuild, verify in a real window, and update README/docs and
  screenshots that reference the changed surface. Keep README and `docs/` in
  sync with actual build paths and behavior.
- Run focused checks for changed packages, then the cheapest command that
  covers the changed behavior; report exact results and remaining limitations.
