# Attaché Frontend Standards (`internal/web/`)

Read `internal/web/static/css/variables.css` before editing any template, stylesheet, or script under `internal/web/`.

## Server-Rendered HTML Boundary

- Go `html/template` plus vendored htmx 4 (`hx-sse`, `<hx-partial>`, `hx-status`, `innerMorph`) renders every view of server state: Conversations, messages, streaming Markdown blocks, tool steps, presence, model picker, and confirmation dialogs.
- Browser JavaScript calls `/api/v1/*` JSON endpoints ONLY for image attachment uploads (`POST /api/v1/attachments`) and Web Push registration (`/api/v1/push/*`).
- Markdown rendering uses `goldmark` + `goldmark-highlighting/v2` + `chroma/v2` with raw HTML escaped by default (never enable `html.WithUnsafe()`).

## Four-Module Vanilla JS Budget

- Browser JavaScript lives solely in four small vanilla ES modules under `internal/web/static/js/`, targeting roughly 250 to 350 lines total:
  - `composer.js` (`<attache-composer>`): `@` and `/` autocomplete, desktop up-arrow recall, attachment upload preview chips.
  - `scroller.js` (`<attache-scroller>`): scroll-at-bottom pinning, `MutationObserver`, "Jump to latest" button.
  - `novnc-panel.js` (`<attache-novnc>`): `vendor/novnc/core/rfb.js` canvas mount, `viewOnly` toggle, mobile zoom/keyboard, clipboard paste typed as key presses, remote clipboard copied to the local one while driving.
  - `presence-push.js`: `visibilitychange` -> `POST /ui/presence`, Web Push subscription CRUD, SSE reconnect banner, delegated copy-code button handler.
- No Alpine.js, no Node/TypeScript build step, no CDN scripts, no client state store, no `renderApp()` loop, no base `Component` class, and no custom DOM-diffing helper.

## Semantic HTML Rules

- Use semantic HTML elements (`header`, `nav`, `main`, `section` only with a heading, `article`, `aside`, `footer`, `form`, `fieldset`, `label`, `ul`/`ol`, `figure`, `table`, `dialog`, `details`, `button`) and native widgets (`<dialog>`, `<details>`, `popover`) first.
- Use `div` only when no semantic element fits and a layout container is strictly required; never add wrapper `div` elements solely for styling.
- Zero inline `style` attributes.
- HTML `id` attributes exist strictly as htmx and SSE swap targets, or for native attributes that need one (`popovertarget`, `form`) — never target an `#id` in CSS.

## CSS Selector and Layout Rules

- A class names what an element is (`.sidebar`, `.message`, `.toolbar`), never how it looks.
- Maximum 1 class per element and maximum 1 `data-variant` attribute per element. No utility classes. No `!important`.
- Prefer selectors in this order: element selectors (including Custom Elements such as `attache-composer`), child combinators (`>`), native state pseudo-classes (`:disabled`, `:invalid`, `:checked`), ARIA states (`[aria-current]`, `[aria-expanded]`), then one semantic class. Style bare elements first.
- The parent controls spacing (`gap` on Grid/Flex, or `> * + *` with `margin-block-start` in flow content); a child never sets its own margin.
- Card grids use `repeat(auto-fit, minmax(min(100%, 16rem), 1fr))`.
- No fixed pixel widths or heights; use `max-inline-size`, `clamp()`, and `min-block-size: 0` on scrollable Grid/Flex children.
- Prefer container queries over media queries.

## Tokens, Colors, and Modern CSS

- Use only the CSS custom properties defined in `internal/web/static/css/variables.css`; never define new variables without approval.
- Allowed literal values: `0`, `1px` borders, unitless `line-height`, percentages, `rem` for font sizes and `minmax()` sizes, breakpoints, and `100dvh` for the full-viewport chat shell.
- No hex, `rgb`, or `hsl` colors outside `internal/web/static/css/variables.css`, with one explicit carve-out: `internal/web/static/css/chroma.css` holds Catppuccin Latte/Mocha syntax-highlighting token colors via `light-dark()` and is exempt from the color-literal and class-naming rules.
- Use native CSS nesting (max 2 levels), `:has()`, `clamp()`, logical properties (`inline-size`, `block-size`, `padding-block`, `margin-inline`), `light-dark()`, preserved `:focus-visible` outlines, and `prefers-reduced-motion` support. No preprocessors.
