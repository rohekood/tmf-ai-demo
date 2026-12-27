# self-service issue register (UI-NNN)

Task: `task/analysis-ui-issues.json`. Baseline: `origin/main` at 0d89394 (after PR #275). Inputs:
[UI_ANALYSIS.md](UI_ANALYSIS.md) (code/architecture, F-numbers), [UX_ANALYSIS.md](UX_ANALYSIS.md)
(browser walkthrough, H/M/L-numbers) and a fresh code read. Paths are relative to
`services/self-service/ui/src/` unless they start with another repository path.

## How this was verified, and its limits

- Every file:line below was re-read on the checked-out tree, which equals `origin/main` 0d89394
  (`nl -ba` of each file). Findings of the two analyses that main has since fixed are listed as **Fixed**
  and have no task.
- Not re-run for this register: `yarn lint`, `yarn build`, vitest and the browser console. Their results are
  taken from UI_ANALYSIS section 0 (lint, `lint:classes`, build and 629 tests green, 100% coverage at
  45a2b9e) and UX_ANALYSIS section 1 (axe and console observations, with Auth0 and the backend stubbed for
  everything behind login). No new runtime evidence was produced here; anything marked *unverified* needs
  the task's first failing test to confirm it.
- Not reproducible from code: UX M8 says axe reported `page-has-heading-one` on the order status page. The
  main render has an `<h1>` (`features/ordering/OrderStatusPage.tsx:31`); only its loading and error branches
  (`:24`, `:26`) have none. The Debug console is the real case (UI-009).
- Severity: **Major** = a core flow is broken or misleading, data loss or exclusion of users (blocker: none
  found). **Minor** = friction, inconsistency or maintainability. **Trivial** = tidiness. Milestone: Major -> M2,
  others -> M3.

## Summary

| Severity | Count | Issues |
|---|---|---|
| Blocker | 0 | |
| Major | 9 | UI-001..UI-007 (tasks / merged), UI-021, UI-025 (existing tasks) |
| Minor | 16 | UI-008..UI-014, UI-017..UI-020, UI-022..UI-024, UI-026, UI-027 |
| Trivial | 3 | UI-015, UI-016, UI-028 |
| Fixed on main (no task) | 4 | UI-029..UI-032 |

Tasks: 19 new tasks (`ui-001`, `ui-003` ... `ui-020`; there is no `ui-002` task, see below), plus items added to three
existing tasks. Dependency graph rationale is in each task's `depends_on`.

## Issues

### Major

**UI-001 Checkout ignores the user's cart (`default-cart`).** Evidence: `features/ordering/CheckoutPage.tsx:11`
(`const cartId = 'default-cart'`), used for `useCart` (`:13`) and the checkout payload (`:28`); the Cart page,
badge and Qualify page use the stored id (`features/ordering/storage.ts:6`, `CartPage.tsx:14`,
`CartBadge.tsx:6`, `QualifyPage.tsx:80`). BFF `GetCart` passes the id unchanged
(`services/self-service/bff/internal/transport/http/order_handlers.go:248`), no alias exists. Observed (UX H1):
`GET /api/cart/cart-1` then `GET /api/cart/default-cart`. Effect: empty summary and disabled Place Order
(`:94`) or the wrong cart ordered. Fix: read the stored id, empty state without one. Task:
`ui-001-checkout-uses-stored-cart` (M2).

**UI-002 Mobile drawer stays open after navigating and its toggle disappears.** Evidence:
`components/layout/Layout.tsx:41-45` (no close callback to `Sidebar`), `:54-62` (toggle not rendered while open),
`:68-74` (only the overlay closes it); `components/layout/Sidebar.tsx:17-32` (`NavItem` has no onClick), `:34-38`
(props have no close). UX H3, screenshot `ux-screenshots/mobile-after-nav-mobile.png`. Fix: close on navigate/Escape,
keep a toggle with `aria-expanded`. Task: **merged into the existing `ui-component-app-shell-followups`** (same files;
new checklist item, failing test first, M2).

**UI-003 Failed saves are silent in five forms.** Evidence: catch blocks that only `console.error`:
`features/catalog/OfferingEditForm.tsx:69-71`, `features/catalog/SpecificationEditForm.tsx:58-60`,
`features/customers/CustomerEditForm.tsx:59-61`, `features/customers/CustomerOnboardPage.tsx:66-68`,
`features/parties/PartyFormPage.tsx:136-138` (grep for `console.error` in non-test src; none of these files renders
a mutation error). `features/catalog/CatalogEditForm.tsx:87-89` shows the intended pattern (`ErrorState message=`).
Fix: show a role=alert message, keep the input. (The sixth, `LogInteractionModal.tsx:33-35`, is under UI-021.)
Found in this register's code read (UI_ANALYSIS F15 only noted `console.error` use). Task:
`ui-003-form-save-errors-visible` (M2).

**UI-004 No 404 route or error element: React Router's developer page.** Evidence: `router.tsx:47`
(`createBrowserRouter`) with no `errorElement` and no `path: '*'` (grep); UX M2 screenshot
`ux-screenshots/not-found-desktop.png`; no `<main>` landmark there (UX L3); UI_ANALYSIS F6. Fix: NotFoundPage and
RouteErrorBoundary inside the shell. Task: `ui-004-router-error-and-not-found` (M2).

**UI-005 Fourteen icon-only buttons have no accessible name.** Evidence (no `aria-label`/`title`):
`features/customers/CustomerEditForm.tsx:293,354`, `features/customers/CustomerOnboardPage.tsx:183,297`,
`features/parties/PartyFormPage.tsx:433,492,566,625,697,784`, `features/catalog/components/CharacteristicEditor.tsx:87`,
`features/catalog/components/AttachmentManager.tsx:59`, `features/catalog/components/CategoryPicker.tsx:164`,
`features/parties/components/AttachmentsSection.tsx:26` (a link). axe `button-name` critical (UX L3). Counter-example: the
Remove buttons in `PaymentMethodsForm.tsx:77` already have names. Fix: specific names, test with `getByRole`.
Task: `ui-005-icon-button-accessible-names` (M2, after ui-003: same files).

**UI-006 Colour contrast fails WCAG AA on almost every page.** Evidence (axe, UX M7): `#64748b` labels on
`#161f33` = 3.45:1; `.btn-primary` white on `#6366f1` = 4.46:1 (`index.css:255-259`, token `--primary` `index.css:32`);
`.btn-success` label (`index.css:286-289`). Root cause traced here: `#64748b` is hard-coded (38 occurrences in
17 CSS files, e.g. `features/parties/PartyDetailPage.css:94-95`), not a token; `--text-muted` is `#94a3b8`
(`index.css:28`), `--text-faint` `#74829a` (`:29`). Fix: use the tokens, adjust primary/success, re-run axe. Task:
`ui-006-contrast-tokens` (M2).

**UI-007 Disabled Add to Cart is unexplained, anonymous add silently redirects to login.** Evidence:
`features/ordering/OfferingCard.tsx:28` (disabled unless `QUALIFIED`, no reason), `features/ordering/types.ts:23`
(`constraints` never rendered), `features/ordering/QualifyPage.tsx:71-78` (redirect without notice),
`OfferingCard.tsx:22-24` (only hint); empty result gives no next step (UX H4, L5; mocked offers in the
walkthrough). Fix: show constraints/reason, label the anonymous button, next step on empty result. Task:
`ui-007-offering-eligibility-reasons` (M2).

**UI-021 Native `confirm()`/`alert()` and the non-accessible modal.** Evidence: `confirm(` at
`features/catalog/CategoryListPage.tsx:44`, `CatalogListPage.tsx:36`, `OfferingListPage.tsx:35`,
`SpecificationListPage.tsx:35`, `features/customers/CustomerDetailPage.tsx:47` (note the stray space in the text),
`CustomerListPage.tsx:37`, `features/parties/PartyDetailPage.tsx:76`, `PartyListPage.tsx:96,116`; `alert(` at
`features/ordering/CheckoutPage.tsx:23,40` and `features/customers/CustomerOnboardPage.tsx:43`;
`features/customers/components/LogInteractionModal.tsx:39-45` has no dialog role, focus handling or Escape and its
close button is unnamed. UI_ANALYSIS F7/F9, UX H2/L2. Severity Major because blocking dialogs are the only
confirmation of destructive actions. Task: **existing `ui-component-confirm-dialog`** (extended with the modal's
submit error and close-button name).

**UI-025 No lint/test/coverage gate in CI.** Evidence: `.github/workflows/self-service-ci.yml` only builds, pushes images
and releases (UI_ANALYSIS F10; other workflows not read in full). Task: **existing `ci-quality-gates`**
(`.github/workflows/` is a human-merge path).

### Minor

**UI-008 DataTable: mouse-only sorting, no header semantics, clipped on mobile.** Evidence:
`components/list/DataTable.tsx:36-41` (click handler on `<th>`, no button/`aria-sort`/`scope`), action column has an
empty header (UX L3), `components/list/DataTable.css:1-4` (`overflow: hidden`; UX M3 `cust-list-mobile.png`); no
`aria-sort`/`scope=`/`<caption>` anywhere in non-test src (grep). Task:
`ui-008-datatable-keyboard-sort-and-mobile-scroll` (M3).

**UI-009 No skip link; Debug console has no h1.** Evidence: no `skip` in src (grep); 11 sidebar stops before the first
field (UX M5); `features/debug/DebugConsolePage.tsx:56` only `<h2>`. Task:
`ui-009-skip-link-and-page-landmarks` (M3).

**UI-010 `type="tel"` inputs unstyled; input focus indicator subtle.** Evidence: `index.css:347-357` (no `tel`),
`features/provisioning/CompleteProfilePage.tsx:94-99`; `index.css:369-378` (`outline: none`, 3px glow) vs
`:127-136`. UX M4, M6 (ratio not measured). Task: `ui-010-form-control-styles-tel-focus` (M3).

**UI-011 Cart and order-status pages: poor error states, no live region.** Evidence:
`features/ordering/CartPage.tsx:32`, `OrderStatusPage.tsx:26` (bare alerts, no retry/link),
`components/state/ErrorState.tsx:33-43` (no retry), no `aria-*` in `OrderStepTracker.tsx`; failure text is the raw
backend `errorReason` (`OrderStatusPage.tsx:38-46`); list pages still show `Failed to load <x>: Request failed with
status code 500` (`components/state/variants.ts`, since replaced). UX M1, M8. Task: `ui-011-ordering-feedback-states` (M3). *(Fixed: the Cart and order-status pages, the list-page error text and the list-page Retry are all resolved, see "Fixed on main".)*

**UI-012 Checkout: ungrouped payment radios, no review of what is ordered.** Evidence:
`features/ordering/CheckoutPage.tsx:56-75` (no fieldset), `:32` (fixed token `tok_visa_demo`); UX H2/L3. Payment
entry is probably an intentional demo stub (UX says so). Task: `ui-012-checkout-review-details` (M3).

**UI-013 "API online" is hard-coded.** Evidence: `components/layout/Sidebar.tsx:173-180`; BFF has no health
endpoint (no `health` in `services/self-service/bff`). UI_ANALYSIS F8, UX L1, requested by
`ui-component-app-shell-followups`. Task: `ui-013-api-health-indicator` (M3; depends on
`gap-020-health-endpoints-probes`).

**UI-014 Token injected from an effect (possible race) and 401 only logs.** Evidence: `api/client.ts:7-12,26-28,38-41`,
`components/auth/AuthTokenSync.tsx:8-23`, `main.tsx:15-16,23-27`. *Unverified* (no Auth0 here; UI_ANALYSIS F5/F6).
Task: `ui-014-auth-token-readiness-and-401` (M3; first step is a failing test).
Behaviour of the fix (follow-ups in `ui-014-auth-token-readiness-and-401-followups`):
- The readiness gate (`holdRequestsUntilAuthReady` / `markAuthReady`) is bounded: after 15 s
  (`AUTH_READY_TIMEOUT_MS`) it opens, logs an error and requests go out unauthenticated, so public pages never hang on a
  stuck identity provider. `AuthTokenSync` also re-holds during the render in which the session turns authenticated
  (in-page login), so no request leaves between that state change and the token sync.
- 401 handling: an authenticated request that gets a 401 refreshes the token once and retries; if that fails or the retry
  is 401 again, `redirectToLogin` starts the login once. It is guarded by a 30 s cooldown (sessionStorage key
  `auth.401-login-redirect-at`) so a backend that rejects valid tokens cannot cause a redirect loop. Consequences, accepted
  on purpose: a second legitimate re-login within 30 s of the first is suppressed (the 401 is only logged as
  `Unauthorized after re-login; not redirecting again.`), and concurrent 401s that arrive after the first redirect only log.
  No code change: the redirect leaves the page anyway, and a shorter or smarter cooldown would reopen the loop risk.
  If sessionStorage is unusable (it throws) the cooldown cannot be remembered across page loads, so `redirectToLogin` does
  not redirect at all: it logs `Unauthorized and sessionStorage is unavailable; ...` and the 401 reaches the caller.
- After the Auth0 login callback `onRedirectCallback` (`auth/client.tsx`) only follows `appState.returnTo` when it is a
  same-origin path (starts with `/`, not `//`, not `/\`; `auth/returnTo.ts`), otherwise it goes to `/`. The dev
  local login uses the same check.

**UI-017 Developer-facing copy, unformatted prices, mixed locales.** Evidence: `components/layout/Layout.tsx:51-52`
(`Managed via Golang BFF & RabbitMQ`), prices `OfferingCard.tsx:15-18`, `CartPage.tsx:64`, `CheckoutPage.tsx:84,89`
(vs `features/catalog/OfferingDetailPage.tsx:21` using `Intl.NumberFormat`), `OrderConfirmationPage.tsx:19`
(`Return to Dashboard`), `features/debug/components/MessageFeed.tsx:40` (`et-EE`, before UI-017). UX L4. Open product question,
not tasked: customer self-service and back-office pages share one navigation (`Sidebar.tsx`); role-based visibility
depends on `gap-010-jwt-roles-scopes-authorization`. Task: `ui-017-copy-and-number-formatting` (M3).

**UI-018 Cart id read from localStorage during render.** Evidence: `CartBadge.tsx:6`, `CartPage.tsx:14`,
`QualifyPage.tsx:80,86` (UI_ANALYSIS F14). Task: `ui-018-cart-id-hook` (M3).

**UI-019 Hard-coded colours and inline styles.** Evidence (grep, non-test, outside `index.css`): 171 hex literals,
50 `style={{`; UI_ANALYSIS section E counted 212/59 before later refactors. Task:
`ui-019-css-tokens-and-inline-styles` (M3; `#64748b` is UI-006).

**UI-020 `/ws` not proxied by the UI nginx; duplicated API base settings and a `/api/api/` hack.** Evidence:
`services/self-service/ui/nginx.conf:4-16`, `api/client.ts:23-25`, `config/runtime.ts:27-28`,
`releases/charts/self-service/templates/deployment.yaml:35-37`, `docker-compose.yml:60,65`,
`features/debug/useDebugWebSocket.ts:23-28`. UI_ANALYSIS F1 (low; Kubernetes ingress bypasses it), F12. Task:
`ui-020-runtime-config-and-ws-proxy` (M3).

**UI-022 Hand-rolled party deletion polling.** Evidence: `features/parties/PartyListPage.tsx` and
`PartyDetailPage.tsx` (UI_ANALYSIS F4; the `console.error("Error checking status")` at `PartyListPage.tsx:89` and
`PartyDetailPage.tsx:69`). Task: **existing `ui-component-deletion-polling`**.

**UI-023 Heading order h1 -> h3 on detail pages.** Evidence: `features/parties/PartyDetailPage.tsx:143,199,232,258`
(UX L3). Task: **existing `ui-component-detail-section`** (checklist item added).

**UI-024 Architecture doc disagrees with the code (Radix, Virtual, `useReducer`, BFF-login).** Evidence: UI_ANALYSIS
F9 table. Task: **existing `gap-027-documentation-drift`** (resolved there: `services/self-service/docs/ARCHITECTURE.md` now matches the code); the unused packages themselves are UI-016 (resolved by ui-016, PR #574).

**UI-026 No browser smoke/E2E harness in the repo; non-null assertions.** Evidence: UI_ANALYSIS F9 (Playwright
row) and F15 (`cartId!` in `CartPage.tsx:22`, `id!` in query hooks, 11 `id!`/`Id!` uses in non-test src). Task:
**existing `coverage-100-demo-ui-followups`** (UI-018 also removes `cartId!`).

**UI-027 Repeated route Suspense boilerplate (31 `<Suspense fallback={<PageLoader />}>` in `router.tsx`) and large
components** (`features/parties/PartyFormPage.tsx` 799 lines, `PartyDetailPage.tsx` 294, `CustomerOnboardPage.tsx` 324).
Reusable-component extraction is out of scope here: **existing `ui-component-lazy-route`** and
`ui-component-form-field`; no new task.

### Trivial

**UI-015 Scaffold leftovers and an orphaned page.** Evidence: `features/auth/LoginPage.tsx` (+css, 2 tests)
referenced only by itself; `assets/react.svg`, `public/vite.svg`, `index.html:5,7` (`<title>ui</title>`), template
README, `package-lock.json` next to `yarn.lock` (`packageManager: yarn@4.0.2`). UI_ANALYSIS F11, F13. Task:
`ui-015-remove-scaffold-leftovers` (M3). *(Resolved by ui-015: `LoginPage` and `package-lock.json` removed.)*

**UI-016 Unused dependencies.** Evidence: `package.json:18-20` (`@radix-ui/*`), `:23` (`@tanstack/react-virtual`);
no import in src (grep). UI_ANALYSIS F9. Task: `ui-016-remove-unused-dependencies` (M3; waits for
`ui-component-confirm-dialog`, which may adopt Radix Dialog). *(Resolved by ui-016, PR #574: `@radix-ui/react-dropdown-menu`, `@radix-ui/react-slot` and `@tanstack/react-virtual` removed from `package.json`; `@radix-ui/react-dialog` stays and is used by `Modal`.)*

**UI-028 Test style drifts from `services/self-service/docs/ARCHITECTURE.md` section 7** (`getByTestId`, `querySelector`,
`fireEvent`; UI_ANALYSIS G). Not tasked: the 100% gate passes and the style is fixed opportunistically when a test is
touched by the tasks above (reviewers should hold new tests to the doc).

## Fixed on main (no task)

| Id | Finding | Fixed by | Evidence on main |
|---|---|---|---|
| UI-029 | Storybook build broken by mixed 10.x/11.x (UI_ANALYSIS F2) | `ui-component-storybook-repair` (closed, `task/done/`) | `package.json:33-37,52,56` all `^11.0.7`. Follow-ups remain in `ui-component-storybook-repair-followups` |
| UI-030 | Duplicated app shell: design-system Sidebar/TopBar/Footer, unused ButtonArea (F3) | `ui-component-app-shell` (#244) | `design-system/components/layout/` no longer exists |
| UI-031 | Page header repeated per page (REUSABLE_COMPONENTS) | `ui-component-page-header` (#250) | `components/PageHeader/PageHeader.tsx` used by Cart/Checkout pages. Remaining header variants: `ui-component-page-header-followups` |
| UI-032 | Hand-copied loading/error ladders on list/detail pages (F6 second part, UX M1 first part) | `ui-component-state-cards` (#248) and follow-ups #270, #274; list scaffold `ui-component-list-scaffold` (#252) | `components/state/{Loading,Error}State.tsx`, `components/list/DataTable.tsx:24-25`. Cart/Status pages are done (UI-011). Lists now show friendly error text and a Retry wired to each list's refetch (`DataTable` `onRetry`, required), fixed in `ui-011-ordering-feedback-states-followups-followups` (#526) |
| UI-011 | Cart and order-status pages: poor error states, no live region (UX M1, M8); list-page raw error text and missing Retry | `ui-011-ordering-feedback-states` (#459); follow-ups `ui-011-ordering-feedback-states-followups` (#524) and `ui-011-ordering-feedback-states-followups-followups` (#526) | `CartPage.tsx:37`, `OrderStatusPage.tsx:80` use `ErrorState` with Retry and a way back; `OrderStepTracker.tsx:66` sr-only `aria-live` region; `OrderStatusPage.tsx` no longer shows the raw `errorReason`; completed orders clear the cart id and `CartBadge` follows via `useCartId` (`OrderStatusPage.cartBadge.test.tsx`, and end to end with the real `useSagaStatus` in `OrderStatusPage.sagaPolling.test.tsx`). `errorMessage` (`components/state/variants.ts`) maps network, timeout, 401/403, 404 and 5xx to user-facing text without the Axios message; every list page passes `onRetry` (its `refetch`) to `DataTable` |

## Existing tasks the issues map to

`ui-component-app-shell-followups` (UI-002, UI-013 origin), `ui-component-confirm-dialog` (UI-021),
`ui-component-deletion-polling` (UI-022), `ui-component-detail-section` (UI-023), `ui-component-lazy-route` and
`ui-component-form-field` (UI-027), `gap-027-documentation-drift` (UI-024), `ci-quality-gates` (UI-025),
`coverage-100-demo-ui-followups` (UI-026), `gap-020-health-endpoints-probes` (UI-013 dependency),
`gap-010-jwt-roles-scopes-authorization` (UI-017 open question).
