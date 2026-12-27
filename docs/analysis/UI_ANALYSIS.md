# UI analysis: self-service (React SPA) and its BFF boundary

Task: `task/analysis-ui.json`. Baseline: `main` at 45a2b9e (after PR #209). Method: read-only
review of `services/self-service/ui` and `services/self-service/bff`, following the expectations of the
`ui-architecture-review` skill (`.claude/skills/ui-architecture-review/SKILL.md`, concern areas A-G).
Nothing in the code was changed. All paths below are relative to the repository root unless
they start with `src/` (= `services/self-service/ui/src/`).

Conventions: **Verified** = observed in code or a command run for this report. **Documented
intent** = what a doc says. **Unverified** = not checked or not checkable here. Severity is a
judgement of impact on maintainability, reuse and operability, not a security rating.

## 0. Scope, sources and how this was verified

| Item | Evidence |
|---|---|
| UI architecture doc (the standard) | `services/self-service/docs/ARCHITECTURE.md` (sections 2, 3.1, 4.1, 4.2, 7) |
| Repo-level architecture | `docs/ARCHITECTURE.md` (read, not edited) |
| Lint | `yarn lint` clean; `yarn lint:classes`: "No banned utility classes found." |
| Build | `yarn build` OK, 1915 modules transformed (output in section 9) |
| Unit tests | `yarn vitest --run --coverage`: 109 files / 629 tests pass, coverage thresholds (100%) enforced by `vitest.config.ts`. Coverage summary from my own re-run (round 2): Statements 100% (1904/1904), Branches 100% (1537/1537), Functions 100% (769/769), Lines 100% (1749/1749); the reviewer's independent run gave the same totals |
| Storybook build | `yarn build-storybook` **fails** (finding F2) |
| Screenshots | Reused from the PR #209 reviewer's smoke test: `_artifacts/coverage-100-demo-ui-pr209/*.png` (in the shared worktree folder `/workspaces/tmf-solution/.worktrees/tmf-ai-demo/_artifacts/`). **Backend, BFF and Auth0 were mocked there** (no Auth0 credentials in this environment); they show rendering, not real integration. I looked at `01-parties-list.png` and `13-debug-console.png` only; the others were not re-inspected. |
| Not done | No live run against a real BFF/Auth0/RabbitMQ (docker compose was out of scope), no real accessibility audit (axe/Lighthouse), no screen-reader or keyboard walkthrough. |

## 1. Findings, ordered by severity

### High

**F2. Storybook cannot be built: mixed Storybook major versions (regression from Dependabot PR #114).**
- **Root cause (verified):** commit `bffbcd9` (2026-12-20, Dependabot PR #114, "bump storybook from 10.6.2 to 11.0.7") changed only `services/self-service/ui/package.json` and `yarn.lock` (`git show --stat bffbcd9`). It moved `storybook` (and `@storybook/addon-vitest`) to 11.x while `@storybook/react-vite`, `@storybook/builder-vite`, `@storybook/addon-a11y` and `@storybook/addon-docs` stayed on 10.x. The reviewer built Storybook successfully on `bffbcd9^` and it fails after, so this is a recent regression, not a long-standing state. (I reproduced the failure on current main; I did not re-build `bffbcd9^` myself.)
- `yarn build-storybook` fails with `SyntaxError: The requested module 'storybook/internal/mocking-utils' does not provide an export named 'babelParser'` (run for this report).
- Installed versions (from `node_modules/*/package.json`): `storybook` 11.0.7 and `@storybook/addon-vitest` 11.0.7, but `@storybook/react-vite` and `@storybook/builder-vite` 10.4.1, `@storybook/addon-a11y` and `@storybook/addon-docs` 10.3.6. The ranges in `services/self-service/ui/package.json` mix `^10` and `^11` (e.g. `storybook ^11.0.7`, `@storybook/react-vite ^10.4.1`).
- Storybook is therefore a dead tool today, yet it is documented as the place to exercise reusable components (skill concern E/G). `package.json` is a sharedArea; fixing it needs its own task.
- Independently: `vitest.config.ts` excludes `*.stories.*` and configures no Storybook test project, although `.storybook/main.ts` lists `@storybook/addon-vitest`; story-based tests are not run (verified by config reading).

**F3. The design system is largely not what the app uses; the app's layout shell is duplicated.**
- `src/design-system/components/layout/{Sidebar,TopBar,Footer}.tsx` are imported only by their stories and `layout.test.tsx`. The app uses a different, app-specific `src/components/layout/Sidebar.tsx` (198 lines vs 212 lines in the design-system copy; `src/components/layout/Sidebar.tsx:7` even imports the design-system `Sidebar.css`). `TopBar` and `Footer` have zero non-test, non-story users (grep for the identifiers outside `design-system/`, tests and stories).
- `ButtonArea` has zero users outside the design system (same grep); `IconButtonArea` 5, `IconButton` 7, `DateInput` 7, `EmptyState` 7, `PageLoader` 8 importing files.
- Impact: two sources of truth for the sidebar (changes to one do not reach the other), dead code that is nevertheless held at 100% coverage, and a misleading Storybook. Also, `src/components/` (sharedArea) mixes shell concerns (`layout/`, `auth/`) that the skill expects to live either in features or the design system.

### Medium

**F4. Deletion polling is hand-rolled and duplicated outside TanStack Query.**
`PartyListPage.tsx:55-130` and `PartyDetailPage.tsx:25-85` each implement a recursive `setTimeout` poll (up to 10 attempts, 1 s apart) that calls `apiClient.get('/api/parties/{id}')` directly (through `await import('../../api/client')` at `PartyListPage.tsx:66` and `PartyDetailPage.tsx:35`) and branches on `Deleted`/`Active`/`DeletionPending`/404. Skill concern D asks for TanStack Query rather than ad hoc fetching; `useSagaStatus` (`src/features/ordering/api.ts:94-`) already polls through TanStack Query (`refetchInterval`) and would be a suitable pattern to follow (a recommendation; no doc states it as the intended one). The dynamic import targets a module that other files import statically, so it cannot create a separate chunk (not confirmed from the bundle; reasoning from the import graph). The two copies also differ slightly (list invalidates the `parties` key, detail navigates).

**F5. Auth token is injected through a module-level variable set from an effect; early-request race is plausible (unverified).**
`src/api/client.ts:7-12,21-31` holds `authToken` in a module variable, set by `AuthTokenSync` (`src/components/auth/AuthTokenSync.tsx:8-`) after an async `getAccessTokenSilently()`. `main.tsx:23-30` renders `AuthTokenSync` as a sibling before the router. Queries started by `ProvisioningGate`/pages after `isAuthenticated` flips can fire before the token resolves, in which case the first request goes out without `Authorization`; `QueryClient` has `retry: 1` (`main.tsx:15-16`), which may mask this. Not reproduced (no Auth0 here). Positive: token injection is centralised in one interceptor and no feature sets headers itself (grep).

**F6. No application-level error handling: no error boundary, no 404 route.**
No `errorElement`, `ErrorBoundary` or `path: '*'` exists under `src/` (grep, test files excluded). An unmatched URL or a render exception falls to React Router's default error screen. The 401 interceptor only logs (`src/api/client.ts:38-41`): there is no re-login or token refresh on 401.

**F7. Blocking native dialogs for destructive actions and errors.**
`confirm(...)` in 9 places (`CategoryListPage.tsx:44`, `CatalogListPage.tsx:30`, `PartyListPage.tsx:104,124`, `CustomerListPage.tsx:45`, `CustomerDetailPage.tsx:47`, `SpecificationListPage.tsx:29`, `OfferingListPage.tsx:29`, `PartyDetailPage.tsx:72`) and `alert(...)` in 3 places (`CheckoutPage.tsx:22,39` and `CustomerOnboardPage.tsx:42`; grep over non-test `.tsx`, re-run in round 2), while a toast system exists (`design-system/components/common/Toast*.tsx`, used by Party pages and QualifyPage). Inconsistent feedback; native dialogs are unstyled, untestable by role and not accessible in the design system's terms. A reusable `ConfirmDialog` is the obvious extraction (Radix Dialog is already a dependency, see F9).

**F8. Hard-coded "API online" status.**
`src/components/layout/Sidebar.tsx:171-180` always renders a green dot, `role="status"`, `title="API connection online"` and "API online" with no health check behind it (no hook or query is referenced there). It can show "online" while the BFF is down. Visible in `01-parties-list.png`.

**F9. Documented stack items that are not used.**
| Documented (`services/self-service/docs/ARCHITECTURE.md` s.2/4.1) | Code reality (grep over `src/`) |
|---|---|
| Radix UI primitives | *(Resolved by ui-016, PR #574.)* At analysis time `@radix-ui/react-dialog`, `-dropdown-menu`, `-slot` were in `package.json` but no file imported `@radix-ui` (modals were hand-made: `LogInteractionModal.tsx` used `div.modal-overlay` with no `role="dialog"`/focus handling). `-dropdown-menu` and `-slot` are now removed; `@radix-ui/react-dialog` stays and is used by `Modal` (`src/components/dialogs/Modal.tsx`). `services/self-service/docs/ARCHITECTURE.md` now names only Radix Dialog |
| TanStack Virtual | *(Resolved by ui-016, PR #574.)* `@tanstack/react-virtual` was in `package.json` with no import; it is removed, and the architecture doc no longer lists it |
| Context + `useReducer` for global UI state (theme, sidebar, toasts) | Only two contexts: `AuthContext` (`src/auth/context.ts:57`) and `NotificationContext` (`Toast.tsx:15`); **no `useReducer`**; sidebar collapse is `useState` in `Layout.tsx`; no theme switching |
| Playwright E2E | `playwright` and `@vitest/browser-playwright` are devDependencies; no E2E suite exists (open follow-up: `task/coverage-100-demo-ui-followups.json`, repo-level Playwright smoke harness) |
| BFF handles OAuth2/OIDC, "UI redirects to BFF for login" (s.3.1) | The SPA uses Auth0 directly (`@auth0/auth0-react`, `src/auth/client.tsx:60-75`); the BFF only validates JWTs (s.4.2 of the same doc says this, so the doc contradicts itself) |
| Go 1.24+ (BFF) | Out of scope here (root toolchain is 1.26.3 per `.claude/harness.json` setup) |
| "TanStack Table + Virtual" grid | Table used in the four list pages (`CatalogListPage.tsx:94`, `OfferingListPage.tsx:101`, `SpecificationListPage.tsx:108`, `CustomerListPage.tsx`) via the `src/hooks/useReactTable.ts` wrapper; `PartyListPage` and `CategoryListPage` use plain tables (not checked in detail) |
Impact: unused dependencies add install/audit surface; the architecture doc misleads new contributors. `package.json` is a sharedArea; the doc is `services/self-service/docs/ARCHITECTURE.md` (not a sharedArea, but not edited here).

**F10. CI for self-service does not run lint, tests, or storybook.**
`.github/workflows/self-service-ci.yml` (inspected by grep for `yarn|lint|test|storybook|playwright`) only builds and pushes Docker images and runs semantic-release. The Dockerfile runs `yarn install --immutable` and `yarn build` (`services/self-service/ui/Dockerfile`), which includes `tsc -b` (`package.json` `build` script) but not eslint or vitest. The 100% coverage and lint gates exist locally (`scripts/coverage-gate.sh`, harness checks) but are not evidenced in this workflow. Other workflows were not read in full (unverified whether a different workflow gates the UI).

### Low

**F1. (Re-graded from High to Low; resolved for the docker-compose/standalone path by ui-020.) The UI's nginx had no `/ws` location or `Upgrade` headers; it now proxies `/ws/` with them. In Kubernetes the ingress bypasses the UI nginx anyway.**
- The UI builds `ws(s)://<host>/ws/debug` from `apiUrl || window.location.origin` (`getWebSocketUrl` in `src/features/debug/useDebugWebSocket.ts`; since ui-020 `apiBaseUrl` is gone and nginx proxies `/ws/`) and sends the JWT as a subprotocol (`:74`; the BFF reads it, `services/self-service/bff/internal/transport/http/websocket.go:128-131`).
- **Kubernetes route (verified, read in the tmf-gitops repo):** `clusters/dev/release/apps/tmf-platform-ingress.yaml` (Ingress `tmf-platform`, class `nginx`) routes, for both hosts `tmf.home.arpa` and `tmf.rohekood.com`, path `/api` (Prefix) and path `/ws` (Prefix) to service `tmf-platform-bff:8080`, and `/` (Prefix) to `tmf-platform-self-service:80`. So `/ws/debug` reaches the BFF and ingress-nginx handles WebSocket upgrades natively. The UI container's nginx `/api/` proxy is bypassed in this deployment. (Earlier draft of this report wrongly said the route was unverified and graded this High; that was an error because tmf-gitops had not been inspected.) Not verified: a live WebSocket handshake through the ingress.
- **Current state (verified, after ui-020):** `services/self-service/ui/nginx.conf` proxies `/api/` and `/ws/` to `${BFF_HOST}:8080` and serves everything else as the SPA (`try_files ... /index.html`). The `/ws/` location uses HTTP/1.1 with `Upgrade`/`Connection` headers, passes `Host` as `$http_host` (keeps the port), passes `Origin` and `Sec-WebSocket-Protocol` through unchanged (the BFF's origin check and `tmf.v1` subprotocol selection need all three) and sets a 1 h read/send timeout. So in `docker-compose.yml` (service `self-service`, port 80:80, `BFF_HOST: bff`) `API_URL` is `""` (same origin) and the browser reaches the BFF for both `/api/` and `/ws/debug` through the UI's nginx; no BFF origin needs to be set in `API_URL`. `docker-entrypoint.d/40-generate-config.sh` writes `API_URL` (with the Auth0 settings) into `config.js`, and `runtime.ts` treats empty as the page's own origin and strips a trailing slash or `/api`. Not verified: a live WebSocket handshake through this nginx (compose was not run). *(Pre-ui-020 snapshot, superseded: nginx proxied only `/api/` with no `/ws/` location, and `/ws/debug` worked in compose only if `VITE_API_URL`/`API_URL` pointed at the BFF origin. `.env.example` files still show `VITE_API_URL=http://localhost:8080` for the Vite dev server and build-time fallback; `services/self-service/ui/Dockerfile` does not consume `VITE_API_URL`, so only the runtime `API_URL` reaches the container.)*
- Doc intent: `services/self-service/docs/ARCHITECTURE.md` section 3 shows the browser calling the BFF directly over HTTPS and says nothing about WebSockets (a doc gap, not a deployment defect).

**F11. Two lockfiles.** `services/self-service/ui/yarn.lock` (used by the Dockerfile, Yarn 4) and `package-lock.json` coexist (`ls`). Risk of drift; `packageManager` says `yarn@4.0.2`. *(Resolved by ui-015: `package-lock.json` removed.)*

**F12. `/api/api/` URL rewriting hack** in the request interceptor (`src/api/client.ts:23-25`, test `client.test.ts:26`) papers over a base-URL/path double-prefix when `API_URL` already ends in `/api`; also two near-duplicate runtime settings, `API_URL` and `API_BASE_URL` (`src/config/runtime.ts`, chart `releases/charts/self-service/templates/deployment.yaml:35-37`), used for different things (`apiUrl` -> axios base; `apiBaseUrl || apiUrl` -> WebSocket). *(Resolved by ui-020: the rewrite hack and `API_BASE_URL`/`apiBaseUrl` were removed; `API_URL` is the only setting and `runtime.ts` strips a trailing `/api`. The text above is a pre-ui-020 snapshot.)*

**F13. Orphan and leftover files.** `src/features/auth/LoginPage.tsx` (+ `.css`, test) is not referenced by the router or any other file (grep for `LoginPage`); `src/assets/react.svg`, `public/vite.svg` and `index.html` (`<title>ui</title>`, favicon `/vite.svg`) are scaffold leftovers. The README is the unmodified Vite template (`README.md`), so the skill's expected `README.md` source offers no project guidance. *(Resolved by ui-015: `LoginPage` and its css/tests removed.)*

**F14. Cart/session state in browser storage read during render.** `CartBadge.tsx:6`, `CartPage.tsx:13` and `QualifyPage.tsx:79` read `localStorage` directly (`CART_ID_KEY`, centralised in `features/ordering/storage.ts:5`), not through a hook/state; changes in another tab or after `setItem` do not re-render `CartBadge` by themselves. Auth0 tokens are stored in `localStorage` with refresh tokens (`src/auth/client.tsx:71-72`), a documented choice (`ARCHITECTURE.md` s.4.2 "localStorage or HTTP-only cookies") with the usual XSS trade-off.

**F15. Type safety shortcuts.** Non-null assertions in query hooks (`fetchX(id!)`, `cartId!`; 9 occurrences by grep outside tests), already tracked by `task/coverage-100-demo-ui-followups.json`. `console.error`/`console.warn` used as the only error report in ~15 places (grep) with no central logger.

**F16. Large components.** `PartyFormPage.tsx` is 805 lines (recently split into `formFromParty()`/`payloadFromForm()` in PR #209 but still one file with its sections in `parties/components/`); `CustomerOnboardPage.tsx` 326, `PartyListPage.tsx` 344, `PartyDetailPage.tsx` 299.

## 2. Architecture map (concern areas A-G)

### A. Routing and app structure (verified)
- Single `createBrowserRouter` in `src/router.tsx:47-367`; all 28 pages are `React.lazy` (`:9-42`) each wrapped in its own `<Suspense fallback={<PageLoader />}>`, repeated 28 times (a small wrapper component would remove ~100 lines).
- Tree: `Layout` (`:50`) > public `order/qualify` (`:59`) and `IndexRedirect` (`:54`, authenticated -> `/parties`, anonymous -> `/order/qualify`); everything else under `RequireAuth` (`:68`) > `complete-profile` (outside the gate, `:73`) and `ProvisioningGate` (`:82`) > routes below.
- Routes: `/parties[/new|/:id|/:id/edit]`, `/customers[...]`, `/catalog/{catalogs,categories,specifications,offerings}[/new|/:id|/:id/edit]`, `/order/{cart,checkout,status/:sagaId,confirmation/:orderId}`, `/debug`.
- Provider order (`src/main.tsx:23-30`): `AuthProvider` > `AuthTokenSync` > `NotificationProvider` > `QueryClientProvider` > `RouterProvider`. Query defaults `staleTime` 60 s, `retry` 1 (`:15-16`).
- Guards: `RequireAuth` starts login preserving `returnTo`, or falls back to `/order/qualify` when Auth0 is disabled (`components/auth/RequireAuth.tsx:34`); `ProvisioningGate` redirects to `/complete-profile` unless the resolved customer status is `ready` or the resolve failed (`ProvisioningGate.tsx:22`). Leftovers: dead `App.tsx/App.css` were already removed in #209 (skill's "dead entry artifacts" check now passes for those; see F13 for others).
- Layout concerns are separated from route content (`Layout.tsx` has `<Outlet/>` inside `<main>`, `:65`). No skip link was found (grep for `skip`).

### B. Feature modularity (verified)
`src/features/{auth,catalog,customers,debug,ordering,parties,provisioning}`; each holds pages, `api.ts` (except `debug`, `auth`), `types.ts`, a `components/` subfolder and co-located CSS. Cross-feature code: `src/lib/format.ts` (dates, times and money, fixed `en-IE` locale), `src/hooks/useReactTable.ts` (a wrapper whose own comment says it silences React Compiler `incompatible-library` warnings), `src/types/customer.ts` (outside `features/customers/types.ts`; one more place for customer types, usage not exhaustively checked). The `catalog` feature carries four sub-domains (catalogs, categories, specifications, offerings) in one folder with 24 exports in a single 259-line `api.ts`. Boundaries are readable today; the catalog folder is the first candidate to split.

### C. API and BFF boundary (verified)
- One axios instance (`src/api/client.ts:13-20`); only `src/features/*/api.ts` plus the two polling pages (F4) import it; `QualifyPage.tsx:3` imports only `isAxiosError`. No `fetch(` in `src/`. Base URL and Auth0 settings come from runtime `window.__APP_CONFIG__` (generated by `docker-entrypoint.d/40-generate-config.sh` into `config.js`, loaded by `index.html`) with `VITE_*` fallback (`src/config/runtime.ts`): good for one image across environments.
- The browser knows nothing of RabbitMQ; it reaches REST under `/api/*` and `ws /ws/debug`. Debug messages shown in the console expose service/topic names from RabbitMQ (that is what the page displays; whether this is acceptable outside development is unverified) (`DebugConsolePage`, `13-debug-console.png`).
- Contract check: every REST path called by the UI exists in the BFF route table (`bff/internal/transport/http/*_handlers.go` `RegisterRoutes`): parties (incl. `DELETE .../purge`), customers (incl. `/{id}/interactions`), catalogs/categories/specifications/offerings CRUD, `/api/me/customer`, `/api/me/provision`, `/api/qualification/check`, `/api/qualification/session/{id}`, `/api/cart/items`, `/api/cart/{id}`, `/api/cart/{id}/items/{itemId}`, `/api/orders/checkout`, `/api/orders/saga/{id}`. The BFF also exposes `PATCH /api/parties/{id}` and `GET /ws/events`, which the UI does not use (no `apiClient.patch`, no `/ws/events`). Request/response *shapes* were not compared field by field (unverified); the UI types are hand-written in `features/*/types.ts`, there is no generated client or shared schema.
- Auth: public routes are only the qualification endpoints (`main.go` auth comment: "Check Availability (qualification) endpoints are public"), matching the public `/order/qualify` route; everything else requires a JWT.

### D. State management (verified)
- Server state: TanStack Query in `features/*/api.ts` (8 files use `useQuery/useMutation`, 42 `queryKey` uses, 26 `invalidateQueries` calls, none of `onMutate` optimistic updates). Exceptions: F4.
- Query keys are strings plus params, defined per feature (`PARTIES_KEY`, `CATALOGS_KEY`, `['cart', id]`, `['sagaStatus', id]`); no central key factory.
- Client state: `useState` locally; contexts only for auth and notifications; cart id and qualification resume address in `localStorage`/`sessionStorage` (F14).
- WebSocket state is a bespoke hook with capped exponential backoff (1 s to 30 s) and manual retry (`useDebugWebSocket.ts`); `useDebugWebSocket.ts` was last changed in #209 (per `git log`; that the change fixed an unmount-reconnect bug is from the PR description and not re-checked).

### E. Design system, styling and reuse
- `src/design-system/components/{common,layout}`: ButtonArea, IconButton(Area), DateInput, EmptyState, PageLoader, Toast*, Sidebar/TopBar/Footer. Mostly primitives, but Sidebar/TopBar/Footer are shell compositions and unused (F3).
- Styling is vanilla CSS, as documented: 31 `.css` files, **0** CSS Modules (`find`), a 541-line global `src/index.css` with 43 custom properties (`:root`, `index.css:7`), 227 `var(--` uses elsewhere, feature-level CSS co-located per page. Banned Tailwind/Bootstrap utility classes are guarded by `scripts/check-dead-classes.mjs` (`yarn lint:classes` passes). Not run in `yarn lint` or CI (no CI step runs it).
- Consistency gaps (grep): 212 hard-coded hex colours in CSS/TSX outside `index.css` (largest: `PartyDetailPage.css` 25, `Sidebar.css` 24, `PartyListPage.css` 20, `CategoryPicker.css` 20, `CategoryListPage.css` 15), 59 inline `style={{` in non-test code (largest: `CategoryPicker.tsx` 6, `OrderStatusPage.tsx` 5), only 12 `@media` rules. Single dark theme (no `prefers-color-scheme`, screenshots show dark only). Whether the hex values are tokens duplicated verbatim was not analysed.
- Dates, times and money are formatted in one fixed `en-IE` locale (`src/lib/format.ts`: `formatDate` `14 Jun 2026`, `formatDateTime`, `formatTime` `09:25:04.007`, `formatMoney` `€1,234.50`) regardless of user locale (documented in the file); no `toLocale*` call remains in features. `new Date(` still appears 6 times outside the helper, only for ISO timestamps and parsing, not display.
- Icons: `lucide-react`, imported in 53 files.
- Visual evidence: `_artifacts/coverage-100-demo-ui-pr209/01-parties-list.png` (sidebar groups Management / Product Catalog / Ordering / Developer, table with type chips, status, row actions); `13-debug-console.png` (three-pane console, filters panel appears to overlap the sidebar edge; may be intended, not investigated). Mocked backend.

### F. Accessibility and UX (partial, no audit performed)
Verified by grep only:
- 42 `aria-*`/`role=` uses in non-test TSX; loading and error blocks on list/detail pages use `role="status"`/`role="alert"` (e.g. `CustomerListPage.tsx:150,154`, `PartyListPage.tsx:283,287`); toasts are `role="alert"` (`ToastItem.tsx:12`); `EmptyState` has a role.
- Forms: 109 `<label` vs 65 `htmlFor` (rest may wrap inputs or be unlabeled; not checked per control).
- Tables: 6 `<table>` elements, **0** `scope=`/`<caption>`/`aria-sort`.
- Dialogs: `LogInteractionModal` has no `role="dialog"`, `aria-modal`, focus trap or Escape handling (see its markup, `LogInteractionModal.tsx:42-`); native `confirm()` elsewhere (F7). Radix Dialog is installed but unused (F9).
- Icon-only buttons: some have `aria-label` (`LogoutButton.tsx`, `Layout.tsx` menu toggle) and some only `title`/none (e.g. the close button in `LogInteractionModal.tsx`); not enumerated.
- Loading/empty/error: list pages (catalog x4, customers, parties, cart) handle all three; the Debug Console, `OrderConfirmationPage` and `LoginPage` (removed in ui-015) have no loading/error branch (grep counts in section 7); save errors in the edit forms are logged with `console.error` (e.g. `OfferingEditForm.tsx:69`, `SpecificationEditForm.tsx:58`, `CustomerEditForm.tsx:59`); whether each also shows the user a message was not checked (F15).
- `Storybook addon-a11y` is configured (`.storybook/main.ts`) but Storybook does not build (F2), so no automated a11y results exist.

### G. Tests and tooling (verified)
- Vitest + jsdom + React Testing Library, `globals: true`, setup in `src/test/setup.ts` (Node 26 web-storage fix), shared `src/test/queryWrapper.tsx`. 109 test files / 629 tests; coverage 100% on statements/branches/functions/lines by thresholds over `src/**/*.{ts,tsx}` (`vitest.config.ts`).
- Tests exist for the shell, auth, every feature and the design system.
- Style vs `ARCHITECTURE.md` s.7 (role-first queries, `user-event`, no `querySelector`/`fireEvent`): `getByTestId/queryByTestId` 59 uses, `querySelector` 35 uses in test files, `fireEvent` in 45 files (greps), so the document's own rules are not followed uniformly. Several tests mock whole modules (`vi.mock('../../auth/context', ...)`) rather than rendering the real provider. The open follow-up `task/coverage-100-demo-ui-followups.json` covers exact payload assertions in PartyFormPage tests.
- Flakiness observed: with the machine under heavy load (load average 64, other agents running) one full run had 6 files / 7 tests fail by the default 5 s timeout (e.g. `layout.test.tsx` "renders custom company and safe external links"); the immediate rerun passed 629/629. Not a logic failure, but there is no configured `testTimeout` margin.
- Scripts match the stack (`dev`, `build` = `tsc -b && vite build`, `lint`, `lint:classes`, `test`, `storybook`, `build-storybook`), apart from the broken Storybook (F2). No `test:coverage` script; coverage is run via `scripts/coverage-gate.sh`.
- Stories: 10 `*.stories.tsx` for 9 design-system components plus `CategoryPicker`; no stories for feature components (`PartyPicker`, `PriceEditor`, `MessageFeed`, ...). None of them can be built now (F2).

## 3. Compliance summary by concern area

| Area | Status | Notes |
|---|---|---|
| A Routing | Mostly conforms | lazy page loading everywhere; guards separate; no 404/error route (F6); repetitive Suspense wrappers |
| B Feature modularity | Conforms | catalog folder is large; stray `src/types/customer.ts` |
| C API/BFF boundary | Conforms with caveats | single client and interceptor; every UI path exists in the BFF; `/ws` routed to the BFF by the tmf-gitops ingress and, since ui-020, by the UI nginx used in compose (F1, resolved); two pages bypass the hooks (F4) |
| D State | Partly | Query used consistently except polling; contexts narrow; doc's `useReducer` not used (F9) |
| E Design system/reuse | Weak | duplicated Sidebar, unused TopBar/Footer/ButtonArea, hex colours and inline styles, Storybook broken (F2, F3) |
| F Accessibility/UX | Partial, unaudited | roles present on states; modal and tables lack semantics; native dialogs (F7); hard-coded status (F8) |
| G Tests/tooling | Strong gate, uneven style | 100% enforced; test style diverges from doc; no E2E; CI does not run them (F10) |

## 4. Open questions for the owners

1. (Answered, F1) `/ws/debug` is routed to the BFF by the tmf-gitops ingress. Resolved by ui-020: the compose/standalone nginx now also proxies `/ws/` with `Upgrade` headers.
2. (Open, F2) Factually, 10.x was the state before the Dependabot bump (#114, commit `bffbcd9`); nothing in the repo records which major the owners want. Recommendation: either revert `storybook` and `@storybook/addon-vitest` to 10.x, or upgrade all `@storybook/*` packages to 11 together. Owners to choose.
3. Should `services/self-service/docs/ARCHITECTURE.md` be updated to the actual stack (Auth0 in the SPA, no Radix/Virtual/reducer in use) or should the code adopt the documented parts (F9)?
4. Is `LoginPage.tsx` intended to be routed (F13)? *(`LoginPage` removed in ui-015.)*

## 5. Suggested follow-up tasks (not created here)

Each is a candidate for the board; they overlap shared areas where noted.
1. Fix Storybook version skew and wire story tests into Vitest (touches `package.json`, sharedArea) - F2.
2. Consolidate layout: delete or adopt design-system `Sidebar/TopBar/Footer`, remove `ButtonArea` if unused (touches `src/components/`, sharedArea) - F3.
3. `useDeletionStatus` hook on TanStack Query replacing both polling loops - F4.
4. `ConfirmDialog` (Radix Dialog) replacing `confirm()/alert()` and accessible `LogInteractionModal` - F7, F9.
5. Router: `errorElement`, `*` route, shared `LazyPage` wrapper - F6, section 2.A.
6. Real BFF health indicator or remove "API online" - F8.
7. Add UI lint, `lint:classes`, vitest and (once it works) storybook build to `self-service-ci.yml` (`.github/workflows/` is a humanMergePath) - F10.
8. Remove unused dependencies / update the architecture doc - F9; remove `package-lock.json`, `LoginPage`, scaffold assets - F11, F13. *(`package-lock.json` and `LoginPage` removed in ui-015.)*
9. Token-ize colours and drop inline styles; table and form a11y pass; run axe in the (future) Playwright harness - section 2.E/F.
10. Already on the board: payload-assertion tests, non-null assertion removal, Playwright smoke harness (`task/coverage-100-demo-ui-followups.json`).

## 6. Reusable component candidates

From existing code that appears in several features and could be promoted (or is already in the design system):
- Already reusable: `PageLoader`, `EmptyState`, `IconButton(Area)`, `DateInput`, Toast.
- Candidates: list-page scaffold (search bar, table, loading/error/empty cards, same markup repeated in 6 list pages: `CatalogListPage`, `OfferingListPage`, `SpecificationListPage`, `CustomerListPage`, `PartyListPage`, `CategoryListPage`); status chips (party type/status, connection status); `ConfirmDialog`/`Modal`; page header with title, subtitle and primary action; `LazyPage` route wrapper; picker components (`PartyPicker`, `CategoryPicker`) and the section editors in `parties/components` and `customers/components` (list + form pairs).

## 7. Appendix: evidence commands (re-runnable)

```
cd services/self-service/ui
yarn install --immutable && yarn build && yarn lint && yarn lint:classes
yarn vitest --run --coverage
yarn build-storybook            # fails, see F2
grep -rn "@radix-ui\|react-virtual" src            # empty at analysis time; since ui-016 (PR #574) only Modal.tsx imports @radix-ui/react-dialog and react-virtual is gone
grep -rn "confirm(\|alert(" src --include=*.tsx | grep -v test
for c in ButtonArea TopBar Footer; do grep -rlw $c src | grep -v 'test\.\|stories\|design-system'; done
```
Per-page state handling counts (grep of `isLoading|isPending|PageLoader`, `isError|error`, `EmptyState|No .* found`): zero loading/error/empty matches in `DebugConsolePage.tsx`, `OrderConfirmationPage.tsx`, `LoginPage.tsx` (removed in ui-015); zero error matches in `CategoryEditPage.tsx` and `CheckoutPage.tsx` (the latter uses `alert`).

## 8. Notes on process

Reused screenshots only; backend, BFF and Auth0 were mocked in them. Docker compose was not started. Processes started for this report (vitest, yarn build, storybook) have exited; no preview server or browser was left running.

## 9. Bundle size (from `yarn build`, Vite 8.2.6)

- Totals: 1915 modules transformed, 61 JS chunks, `dist/` 1.1 MB on disk (`du -sh dist`).
- Entry chunk `dist/assets/index-Cd6SkgSJ.js`: **478.82 kB (147.35 kB gzip)**, the largest. Next: `client-Drq_zCO7.js` 58.89 kB (21.87 kB gzip), `lib-Dc1Upj00.js` 49.49 kB (12.95 kB), `useMutation-Dr9PM7GY.js` 28.98 kB (8.91 kB). Largest page chunks: `PartyFormPage` 17.79 kB (3.35 kB gzip), `PartyDetailPage` 11.59 kB, `CustomerDetailPage` 11.34 kB, `DebugConsolePage` 10.89 kB. Global CSS `index-Ct0LjcU3.css` 20.63 kB (5.06 kB gzip) plus per-page CSS chunks.
- Vite emitted no chunk-size warning (the only non-asset lines were `index.html 1.04 kB` and `built in 760ms`/`4.62s`).
- Reading: code splitting by page works. The 479 kB entry is not analysed by contents (no bundle visualizer was run; unverified which libraries dominate; plausible candidates are React, React Router, Auth0 SDK, TanStack Query/Table, Axios and lucide icon runtime). `@radix-ui` and `react-virtual` did not enter the bundle at analysis time since they were unused (F9), so removing them (ui-016, PR #574) affected install size only; `@radix-ui/react-dialog` now enters the bundle through `Modal`.
