# self-service UX analysis (real browser walkthrough)

Date: 2026-12-21. Scope: `services/self-service/ui` served by `docker compose` (self-service nginx + BFF + services),
driven with headless Chromium (Playwright), desktop viewport 1280x800 and mobile viewport 390x844 (touch).
Accessibility tooling: axe-core (automated) plus a manual Tab pass. Screenshots are under
[`ux-screenshots/`](ux-screenshots/); only the ones cited below are committed.

## 1. Method and verification limits (read first)

| Area | How it was exercised | Status |
|---|---|---|
| Anonymous Check Availability (`/order/qualify`) | Real stack, real BFF/qualification service, no mocks | Verified end-to-end (but see L5: the seeded catalog returned no offers) |
| Offer list, add-to-cart redirect | `POST /api/qualification/check` mocked in the browser to return 2 offers | Mocked data, UI only |
| Everything behind login (parties, customers, catalog, cart, checkout, order status, confirmation, debug, profile completion) | Auth0 SPA localStorage cache seeded (no Auth0 tenant or credentials exist in this environment); every `/api/**` call stubbed with fixture JSON in the browser | **Not verified end-to-end.** UI rendering, layout, copy, keyboard and axe results are real; data, errors and latencies are fixtures. |
| Real Auth0 login (redirect, universal login page, MFA, return) | Not reachable: the stub tenant domain does not resolve (`ux-screenshots/anon-protected-parties-desktop.png`) | Not verified |
| Real customer provisioning, cart pricing, checkout saga, order confirmation | Not reachable without a token the BFF accepts | Not verified; fixtures only |
| Screen reader behaviour, `Escape`/focus trap in the mobile menu, browser zoom/200% text, real touch devices | Not tested | Not verified |

Implications: errors observed on authenticated pages were injected (HTTP 500 fixtures) to see the UI's
error handling; they are not defects in the services. Two environment details are not UX findings: the
default compose file bakes `VITE_API_URL=http://localhost:8080`, so it was pointed at the nginx proxy for
this run, and the stack was reached through a `localhost` host mapping because Auth0 requires a secure origin.

Flows walked (desktop and mobile each): landing redirect, Check Availability (empty, valid, results),
anonymous add-to-cart/protected-route behaviour, Complete profile (provisioning), Parties (list, detail,
create), Customers (list, onboard, detail, edit, empty, error), Catalogs, Categories, Specifications,
Offerings (list, detail, new, empty), Cart (filled, empty), Checkout, Order status (in progress, failed),
Order confirmation, Debug console, unknown route, sidebar/mobile menu.

## 2. Findings ranked by user impact

Impact scale: **High** blocks or misleads a core task, **Medium** causes friction or exclusion,
**Low** polish.

### High

**H1. Checkout reads a different cart than the Cart page (likely empty checkout).**
`CartPage` and `CartBadge` use the stored cart id (`features/ordering/storage.ts`, key `cartId`), but
`CheckoutPage` hard-codes `const cartId = 'default-cart'`
(`services/self-service/ui/src/features/ordering/CheckoutPage.tsx:11`) and submits the same id to checkout (`CheckoutPage.tsx:28`). Observed: Cart page requested `GET /api/cart/cart-1`, then Checkout requested
`GET /api/cart/default-cart` (both desktop and mobile run). The fixture returned the same body for both
so the page rendered ([checkout-mobile.png](ux-screenshots/checkout-mobile.png)); against a real BFF
the customer would see an empty summary with a disabled Place Order button (`CheckoutPage.tsx:94`) or order
the wrong cart. Verified from code: there is no `default-cart` alias. The BFF `GetCart` (`services/self-service/bff/internal/transport/http/order_handlers.go:248`) passes the id through unchanged, and no Go service handles `default-cart` specially.

**H2. Checkout gives no payment entry and uses native dialogs for errors.**
Only two radio buttons (Credit Card / PayPal) and a fixed token `tok_visa_demo`
(`CheckoutPage.tsx:32`); no card details, billing/installation address, order terms or review of the
qualified address. Failures use `alert()` (`CheckoutPage.tsx:23, 40`) with a raw `err.message`. For telecom
self-service the customer cannot see what address or service date they are ordering. Screenshot:
[checkout-mobile.png](ux-screenshots/checkout-mobile.png). (Demo scope may intentionally stub payment; flagged
as an expectation gap, not a bug.)

**H3. Mobile menu stays open after navigating, and cannot be closed by its own button.**
`Layout.tsx:41-45` passes no close callback to `Sidebar`, nav links have no `onClick` closing the drawer
(`Sidebar.tsx:17-32`, NavItem), and the toggle button is not rendered while the menu is open (`Layout.tsx:54-62`).
Observed on 390px: after tapping "Shopping Cart" the URL changed but the drawer still covered the page
([mobile-after-nav-mobile.png](ux-screenshots/mobile-after-nav-mobile.png)). Only a tap on the dimmed overlay
closes it. Every mobile navigation needs an extra, undiscoverable tap.

**H4. Anonymous visitors cannot learn why "Add to Cart" is disabled, and the whole logged-in funnel is a redirect.**
`OfferingCard.tsx:28` disables the button when `eligibility !== 'QUALIFIED'` with no reason text; the
`constraints` field of the type is never shown. Anonymous "Add to Cart" starts the Auth0 redirect
(`QualifyPage.tsx:71-78`) without saying so beforehand; the only hint is the small note
"Standard price - sign in for your pricing". ([anon-qualify-offers-mocked-mobile.png](ux-screenshots/anon-qualify-offers-mocked-mobile.png),
mocked offers.) A second offer in that screenshot is greyed out with no explanation.

### Medium

**M1. Raw technical error text and no recovery on list pages.** With a 500 fixture the customers list shows
"Failed to load customers: Request failed with status code 500" with no retry
([cust-error-desktop.png](ux-screenshots/cust-error-desktop.png); `CustomerListPage.tsx`). On the
Qualify page there is a Retry (`QualifyPage.tsx:127-134`), so error handling is inconsistent across pages.
Cart and order status show one-line alerts ("Failed to load cart.", "Error fetching status.",
`CartPage.tsx:32`, `OrderStatusPage.tsx:26`) without a next step or a link back.

**M2. Unknown URLs show the React Router developer error page.** `/nonexistent` renders "Unexpected
Application Error! 404 Not Found ... Hey developer" outside the app shell
([not-found-desktop.png](ux-screenshots/not-found-desktop.png)); `router.tsx` defines no `errorElement`
or catch-all route. Dead end with no navigation.

**M3. Data tables overflow on mobile with no affordance.** The customers table is clipped at the viewport
edge ("ACCOUN..." cut off) and the page cannot show actions
([cust-list-mobile.png](ux-screenshots/cust-list-mobile.png); `components/list/DataTable.tsx`). Whether
horizontal scrolling works by touch was not tested.

**M4. Phone field is unstyled.** `index.css:350-355` lists text, email, number, search, password and url
inputs but not `type="tel"`; the "Phone" input on Complete your profile renders as a bare white box on the
dark theme ([prov-complete-profile-mobile.png](ux-screenshots/prov-complete-profile-mobile.png);
`CompleteProfilePage.tsx:94-99`). This is the first form a new customer sees after login.

**M5. Keyboard users must tab through the whole sidebar on every page; no skip link.** Desktop Tab order on
`/order/qualify` visited 11 sidebar controls (9 nav links, Log out, collapse toggle) before the first form
field; no skip-to-content link exists (no occurrence in `src`). On mobile the closed drawer is correctly
skipped (toggle first, then the form).

**M6. Input focus indication is low-contrast.** Buttons/links get a 2-3px outline (`index.css:127-134`),
but inputs set `outline: none` and rely on a border colour change plus a soft 3px glow
(`index.css:369-378`); see [focus-street-input-desktop.png](ux-screenshots/focus-street-input-desktop.png).
Visible but subtle; not measured against WCAG 2.4.11/1.4.11 ratios (unverified).

**M7. Colour contrast failures (axe, "serious") on almost every page.** Examples measured by axe:
muted labels `#64748b` on `#161f33` = 3.45:1 (customer/party/offering detail `dt` labels, 4.5:1 needed;
12 nodes on customer detail, 10 on party detail); white on primary `#6366f1` = 4.46:1 for 15px text on
`.btn-primary` (Check Availability, Save Changes, Proceed to Checkout, 1 node per page; just below 4.5:1).
The anonymous qualify page also flagged the primary submit button and the green "Add to Cart" label
(4 nodes in the mocked-offers state). Source of `#64748b` (traced afterwards): it is hard-coded, not a token. `--text-muted` is `#94a3b8` (`index.css:28`). The literal appears 38 times in 17 per-feature and component CSS files, e.g. `features/parties/PartyDetailPage.css:94-95` (`.detail-item dt`); see [UI_ISSUES.md](UI_ISSUES.md) UI-006.

**M8. Status page lacks live-region semantics and a clear end state.** "Processing Order" has no
`aria-live` region (heading at `OrderStatusPage.tsx:31`), axe reports `page-has-heading-one` on this page
and the Debug page, and a failed saga shows only the backend `errorReason` text with a "Modify Cart" link ([status-progress-desktop.png](ux-screenshots/status-progress-desktop.png)
shows the in-progress state with an unlabeled spinner dot). Failure copy was rendered with a fixture reason.

### Low

**L1. The "API online" indicator is static.** `Sidebar.tsx:174-180` always renders a green dot and
"API online" regardless of health, including in the anonymous screenshot
([anon-qualify-result-desktop.png](ux-screenshots/anon-qualify-result-desktop.png)); it can mislead during
outages. Debug page separately showed "Reconnecting... (2)" with the stack unreachable (fixture env).

**L2. Destructive actions use native `confirm()`** across 8 pages (e.g. `CustomerDetailPage.tsx:47`,
`PartyListPage.tsx:96,116`, catalog list pages) with inconsistent punctuation
(`"customer "name" ? "`), no undo, no toast after deletion (not verified in a live run).

**L3. Accessibility details.** axe: `button-name` critical on the customer edit form's icon-only remove-account
button (`CustomerEditForm.tsx:293`, no accessible name); `empty-table-header` on tables with an action column
(`DataTable.tsx:36`); `heading-order` on detail/form pages (h1 then h3 sections); `landmark-one-main` /
`region` on the 404 page. Checkout radios are not grouped in a `fieldset`/`legend` (`CheckoutPage.tsx:56-75`).

**L4. Copy and consistency.** (Header and price formatting resolved by UI-017: the header now reads just
"TMF Demo" with the "Managed via Golang BFF & RabbitMQ" subtitle removed, and prices go through
`formatMoney` in `src/lib/format.ts`; the text below is the original finding.) Header always reads
"TMF Demo Dashboard / Managed via Golang BFF & RabbitMQ" (`Layout.tsx:51-52`), implementation detail that means nothing to customers and does not change per page;
prices are shown as `29.9 EUR` (no currency formatting, `CartPage.tsx:64`, `OfferingCard.tsx:15-18`);
the confirmation page links to "Return to Dashboard" which for customers is the parties admin list; staff
admin pages (parties, customers, catalog, debug) are mixed into the same navigation as customer ordering
(`Sidebar.tsx`). The mix of customer self-service and back-office on one shell is the largest structural
UX question for a telecom self-service expectation; whether roles will later hide admin routes is unknown.

**L5. Data-dependent empty result on the happy path.** With the freshly started stack, a plausible address
returned "Available Offerings / No offerings available for this address."
([anon-qualify-result-desktop.png](ux-screenshots/anon-qualify-result-desktop.png)). It is a correct empty
state, but the copy gives no next step (try another address, contact us). Whether this reflects missing seed
data or genuine non-coverage was not investigated.

### What works well (observed)

- Anonymous Check Availability on the real stack works with labels, `required` fields, a pending label
  ("Checking...") and a result region; the page is single-column and usable at 390px.
- Empty states for cart and lists exist with an action button (cart: "Browse Services").
- Provisioning gate routes a user without a customer to "Complete your profile" and resumes afterwards
  (fixture run).
- Visible 2-3px outlines on links/buttons; the sidebar collapse mode keeps tooltips via `title`.

## 3. Suggested order of work

1. H1 (cart id) and H3 (mobile drawer close): small, high impact.
2. M2 (404/error route), M1 (consistent error + retry), M4 (tel input style).
3. M7/M6 contrast and focus tokens; M5 skip link; L3 accessible names.
4. H2/H4 product decisions (payment, availability reasons) once the intended demo scope is confirmed.

## 4. Evidence index

Screenshots (all under `docs/analysis/ux-screenshots/`): `anon-qualify-result-desktop.png`,
`anon-qualify-result-mobile.png`, `anon-qualify-offers-mocked-mobile.png`, `anon-protected-parties-desktop.png`,
`prov-complete-profile-mobile.png`, `cust-error-desktop.png`, `cust-list-mobile.png`,
`mobile-after-nav-mobile.png`, `focus-street-input-desktop.png`, `status-progress-desktop.png`,
`checkout-mobile.png`, `not-found-desktop.png`. Other axe/Tab observations were captured as console output
during the run and are cited with the code location they point at; no raw logs are committed.
