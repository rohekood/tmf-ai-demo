# TMF Self-Service UI

React 19 + TypeScript + Vite single-page app for the TMForum self-service portal (qualification, cart, order
capture). It talks to the Go BFF (`services/self-service`) and signs users in with Auth0.

Package manager: **Yarn 4** through corepack (`packageManager` in `package.json`). Use
`yarn install --immutable`; do not create a `package-lock.json`.

`package.json` pins `node-gyp` with a `resolutions` entry (`^13.2.0`). `fsevents` (macOS-only, optional)
declares `node-gyp@latest`, which would let a lockfile re-resolve move node-gyp, and through it `tar`,
unpredictably; the pin keeps them on the patched node-gyp 13.x / tar 8.x. Dependabot only rewrites
`resolutions` entries for dependencies it already tracks; node-gyp is transitive, so it will not bump this one.

The range also blocks node-gyp 14, including a security fix shipped only there. Re-check when a Dependabot or
audit alert names node-gyp or tar: run `yarn npm info node-gyp`, raise the range by hand if needed, then
`yarn install` and check `yarn why node-gyp tar`.

Dev-only transitive advisories (`yarn npm audit --all --recursive`) are handled in the lockfile, not with
`resolutions`: every parent range already admits the patched release, so `yarn up -R <pkg>` re-resolves it
(done for `parse5`, `ws`, `semver`, `zod`). One advisory is accepted: `parse5` 7.3.0 under `@types/jsdom` 27
(GHSA-wp8c-jm64-5g84, fixed only in 8.1.1+, outside that package's `^7` range). `@types/jsdom` ships `.d.ts`
files only, so parse5 7.x is never loaded or run. It goes away when `@types/jsdom` moves to a release that
depends on `parse5@^8` (28.x and later do, but they target jsdom 28+). Revisit it when jsdom is upgraded, and re-run the
audit after each dependency bump.

## Commands

Run from `services/self-service/ui`:

| Command | What it does |
| --- | --- |
| `yarn dev` | Vite dev server with HMR |
| `yarn build` | Type-check (`tsc -b`) and production build into `dist/` |
| `yarn preview` | Serve the production build locally |
| `yarn test` | Vitest unit tests (watch mode; `yarn test --run` for one pass) |
| `yarn test:shuffle` | One pass with test order shuffled (`vitest run --sequence.shuffle`) to catch order dependence; it prints the seed, so replay a failing order with `yarn test:shuffle --sequence.seed=<seed>` |
| `yarn lint` | ESLint |
| `yarn lint:classes` | Fail on inert utility classes (`scripts/check-dead-classes.mjs`) and on hard-coded colour literals (hex, `rgb()`, `rgba()`, `hsl()`, `hsla()`, `hwb()`, `lab()`, `lch()`, `oklab()`, `oklch()`, `color()`, and named colours such as `white` in .css declarations and custom-property values) outside `src/index.css` (`scripts/check-hardcoded-colours.mjs`): use a `var(--token)`, adding one to index.css if none fits (see Colour tokens) |
| `yarn smoke` | Browser smoke (see below) |
| `yarn storybook` | Storybook on port 6006 |
| `yarn build-storybook` | Static Storybook build into `storybook-static/` |

Coverage is gated at 100% by `scripts/coverage-gate.sh ui` from the repository root.

## Source layout and import direction

Under `src/`, application code (`api/`, `auth/`, `hooks/`, `config/`, `features/`, `router.tsx`)
may import from everything below it, and dependencies are one-way:

- `lib/`: leaf utilities (formatting, storage, claims); imports nothing from the app.
- `design-system/`: reusable, app-agnostic UI primitives.
- `components/`: shared presentational building blocks and app shell pieces.

`design-system/` sits below the app: it may import `lib/` and a few leaf `components/` files
(today `components/dialogs/Modal`, `components/form/FormField`, `components/state/LoadingState`),
and must not import app code (`api/`, `auth/`, `features/`, `hooks/`, `config/`, `router`,
`components/auth`, which itself imports the design system, so allowing it would create a cycle).
Any other `components/` file (for example `components/layout`) is off limits too.

This is enforced by `src/design-system/importDirection.test.ts`, part of `yarn test`. It walks
every `.ts`/`.tsx`/`.css` file (test files included, since they obey the same direction) under `src/design-system`, resolves each relative import (static,
`export ... from` and dynamic `import()`, and in CSS `@import` and `url()`) against the file's path, and fails unless the target is
inside `design-system/`, `lib/` or one of the three leaf components above. It therefore holds at
any folder depth and catches path re-entry such as `../../../../ui/src/auth/x`. Package imports are
allowed; the project has no path aliases. The tree may contain only `.ts`, `.tsx` and `.css`
files: any other extension (`.js`, `.jsx`, `.mdx`, ...) fails the test, so nothing can bypass the
scan unseen. In CSS every specifier except `data:`, scheme URLs (`http:`, `https:`, `//`), absolute
`/` paths and `#fragment` is resolved relative to the file, bare `sub/x.png` included, and `@import`
and `url()` are matched case-insensitively. To permit a new leaf component, add it to `ALLOWED` in
the test and to the list above. To permit a legitimate new asset type (for example `.svg` or `.png`),
add its extension to `KNOWN_EXTENSIONS` in the test; if files of that type can themselves import
(like `.svg` with `<image href>` or `.css`), also add it to `SCANNED` and teach `specifiers()` how to
read its imports, otherwise leave it out of `SCANNED` so it is only allowed, not scanned.

A `no-restricted-imports` rule on `src/design-system/**` in `eslint.config.js` gives the same
feedback in the editor and in `yarn lint`, but it is only a convenience: it matches the import
string, anchored by file depth (a file D folders below `design-system/` is checked for exactly
D + 1 leading `../` before `api`, `auth`, `features`, `hooks`, `config`, `router` or
`components/auth`), and does not cover files nested more than 4 folders deep or path re-entry. If
the design system needs app data, pass it in as props.

## Colour tokens

Every colour is a custom property in `src/index.css`; other stylesheets and components only use `var(--token)`.
A translucent tint of a token is its own token named `--<base>-a<NN>`: `<base>` is the token the colour comes from
(`white` and `black` for plain white and black) and `<NN>` is the opacity as a two-digit percentage, so
`--primary-a10` is `--primary` (`#6366f1`) at 10% and `--white-a05` is white at 5%. The alpha tokens are defined
together in the `Alpha tints` block of `:root`; add a new one there rather than writing an `rgba()` elsewhere.
The older `--<status>-soft` tokens (`--primary-soft`, `--info-soft`, `--success-soft`, `--danger-soft`, `--warning-soft`)
are the one allowed exception to that naming: they are translucent status tints that predate the scheme, and keep
their names. Do not add new `-soft` rgba tokens.
Named colours (`white`, `red`, ...) are flagged in the colour-bearing declarations of .css files too: use `var(--on-solid)`
for white text on a filled colour. `transparent`, `currentColor`, `inherit`, `initial`, `unset` and `none` are fine.

## Smoke test

`yarn smoke` (`smoke/run.mjs`) drives headless Chromium through the main pages with no Auth0
credentials and no backend: it starts `vite` on a free port, seeds a fake Auth0 session, mocks
every `/api/**` call and the debug/event sockets, and writes screenshots to
`smoke/screenshots/` (git-ignored). It exits non-zero on a missing text, console error or
unmocked request, and stops the vite it started on exit, Ctrl-C (SIGINT, exit 130) or SIGTERM (exit 143), closing the browser too.

| Variable | Meaning |
| --- | --- |
| `SMOKE_BASE_URL` | Use an already running server (e.g. `http://localhost:5173`) instead of starting vite |
| `SMOKE_CHROMIUM_PATH` | Browser executable to use; wins over everything else |
| `PLAYWRIGHT_BROWSERS_PATH` | Playwright browser cache searched for the newest installed `chromium_headless_shell-*` build. When unset the platform default cache is searched (`~/.cache/ms-playwright` on Linux, `~/Library/Caches/ms-playwright` on macOS, `%LOCALAPPDATA%\\ms-playwright` on Windows); when nothing matches, Playwright's own default browser is used |
| `SMOKE_ONLY` | Regular expression; run only the scenarios whose name matches it (e.g. `SMOKE_ONLY='category-picker\|drawer' yarn smoke`), a quick loop while working on one page |

The browser lookup lives in `smoke/chromium.mjs` (with `chromium.d.mts` for TypeScript) and is shared with
`vitest.stories.config.ts` (`yarn test:stories`), which additionally honours `STORIES_CHROMIUM_PATH` ahead of
`SMOKE_CHROMIUM_PATH`.

It checks the UI only; the token it fakes is not accepted by the real BFF.

## Runtime configuration

Settings are read by `getRuntimeConfig()` in `src/config/runtime.ts`. For each value,
`window.__APP_CONFIG__` wins, then the Vite build-time variable, then an empty string.

| `window.__APP_CONFIG__` key | Build-time fallback | Meaning |
| --- | --- | --- |
| `AUTH0_DOMAIN` | `VITE_AUTH0_DOMAIN` | Auth0 tenant domain |
| `AUTH0_CLIENT_ID` | `VITE_AUTH0_CLIENT_ID` | Auth0 application client id |
| `AUTH0_AUDIENCE` | `VITE_AUTH0_AUDIENCE` | Auth0 API audience |
| `API_URL` | `VITE_API_URL` | API origin for HTTP and WebSocket (empty = the page's own origin, which nginx proxies to the BFF; a trailing `/` or `/api` is ignored) |

`index.html` loads `/config.js` before the app. In development `public/config.js` leaves every
key empty, so copy `.env.example` to `.env` and set the `VITE_*` variables. In the container,
`docker-entrypoint.d/40-generate-config.sh` regenerates `config.js` at startup from the
environment variables named like the `__APP_CONFIG__` keys (`AUTH0_DOMAIN`, `AUTH0_CLIENT_ID`,
`AUTH0_AUDIENCE`, `API_URL`), so one image serves every environment.

## API status indicator and `/readyz`

The sidebar's "API online/offline" indicator (`useApiHealth`) polls `GET /readyz` on the API origin
every 10 s (two consecutive failures show offline). In the container, `nginx.conf` proxies the exact
path `/readyz` to the BFF's readiness route, ahead of the SPA fallback (`src/nginxConf.test.ts`
guards that). The route is public and unauthenticated, and its body is only `ok` (200) or
`broker connection not ready` (503); it exposes nothing else of the BFF.

- A BFF image older than the release containing PR #402 has no `/readyz` and answers 404, so the
  indicator shows "API offline" permanently although the API works. See `services/self-service/docs/BFF_RUNBOOK.md`.
- `yarn dev`: `vite.config.ts` proxies `/api`, `/ws` and `/readyz` to `http://localhost:8080`
  (override with `DEV_PROXY_TARGET`), so the indicator works with `VITE_API_URL` empty. If
  `VITE_API_URL` is set, the browser talks to that origin directly and the proxy is not used.

## Product name

The name in the tab title, header and sidebar is `APP_NAME` (runtime, through `config.js`; the container env var of the same name) or `VITE_APP_NAME` (build time), default `TMF Self-Service`.

`yarn smoke:rate-limit` (`node smoke/rate-limit.mjs`) is a second, separate browser check of the 429 handling in `src/api/client.ts`
(same stubbing, same env variables): a 429 with `Retry-After: 1` and a `RATE_LIMITED` body is retried after the
advertised wait and the page shows the data; when every answer is 429 the page shows its friendly error state.
Screenshots: `smoke/screenshots/rate-limit-*.png`.
