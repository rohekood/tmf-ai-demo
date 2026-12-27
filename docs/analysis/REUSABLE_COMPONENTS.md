# Reusable UI components: candidates and extraction plan

Task: `task/analysis-reusable-components.json`. Started from `main` at 9e20aba; the analysis commit (9d0dba4, #212) is the baseline for every count below. Builds on
`docs/analysis/UI_ANALYSIS.md` (section 6 candidates, findings F2, F3, F4, F7). Read-only
review of `services/self-service/ui/src`; no code was changed. Paths starting with `src/` mean
`services/self-service/ui/src/`. Counts come from `grep` over non-test, non-story files in
`src/` run from `services/self-service/ui` for this report (`NT="--exclude=*.test.* --exclude=*.stories.*"`;
lines: `grep -rn $NT -e <pattern> src [--include=*.tsx]`; files: the same with `grep -rln`); "files" means
distinct files. Each count says whether it covers all file types (`.tsx` plus `.css`) or `.tsx` only;
where the two differ both are given. Everything under "Recommendation" is a recommendation of this
analysis, not stated project intent.
**All counts and grep commands below, in D1 to D11, reproduce only at the analysis commit 9d0dba4**; later merged
ui-component tasks extracted several of the duplicated patterns, so the same greps return different
(often 0) results on current `main` (see the **Status** lines under D1 to D4). Drift on `main` also reaches D7 (`className="btn` is 109 lines / 47 files rather than 111 / 47, and 79 / 43 rather than 80 / 42) and D8 (`title-with-badge` is 0); the remaining D5 to D11 counts spot-checked on `main` still match. Anything not checked is marked **Unverified**.

## 0. Prerequisites and constraints

- **Storybook is currently broken on main** (UI_ANALYSIS F2: Dependabot PR #114 moved `storybook`
  to 11.0.7 while `@storybook/react-vite`, `addon-a11y`, `addon-docs` stayed on 10.x;
  `yarn build-storybook` fails with a `babelParser` error). Every task below that asks for a story
  therefore depends on Storybook being repaired first. No board task for that existed when this
  report was written (grep of `task/` for "storybook" found only the analysis tasks), so one is
  proposed as the first task of the chain (`ui-component-storybook-repair`). It touches
  `services/self-service/ui/package.json`, a sharedArea. If `analysis-ui-issues` creates an equivalent
  task, keep one and close the other as a duplicate.
- **`services/self-service/ui/src/components/` is a sharedArea** (`.claude/harness.json`
  `sharedAreas`). Tasks that create or change files there must not run in parallel, so all the
  proposed tasks are chained with `depends_on` in the order of section 4 (each depends on the
  previous one). `package.json` is also a sharedArea (Storybook repair).
- **Coverage gate:** `vitest.config.ts:26-31` enforces 100% statements/branches/functions/lines.
  Every extraction must keep it, so a migration PR must also migrate (not orphan) the old markup's
  tests and give the new component its own tests. Dead code is still counted (F3).
- Existing tasks to reference rather than duplicate: `task/analysis-ui-followups.json` (vitest
  timeout, doc corrections; no component work), `task/coverage-100-demo-ui-followups.json`
  (exact payload assertions, non-null assertions, Playwright smoke; no component work),
  `task/analysis-ui-issues.json` (UI-NNN issue tasks; states that reusable components are owned
  by this analysis, so overlap such as F7 `confirm()` is handled here), `task/analysis-ux.json`.

## 1. Inventory of what already exists

Shared, used (from UI_ANALYSIS F3, re-checked by listing): `src/design-system/components/common/`
has `IconButton`, `IconButtonArea`, `DateInput`, `EmptyState`, `PageLoader`, `Toast`/`ToastItem`/
`ToastProvider`; stories exist for `ButtonArea`, `DateInput`, `IconButton`, `IconButtonArea`,
`PageLoader`, `ToastItem` and `features/catalog/components/CategoryPicker.stories.tsx`;
**`EmptyState` has no story** (no `EmptyState.stories.tsx` in the directory listing).
Shared helpers: `src/hooks/useReactTable.ts`, `src/lib/format.ts` (`formatDate`, `formatDateTime`, `formatMoney`).

Shell: `src/components/layout/{Layout,Sidebar}.tsx` and `src/components/auth/*` (the only files in
`src/components/`), plus the unused design-system `layout/{Sidebar,TopBar,Footer}.tsx` (F3).
Everything else is feature-local (`src/features/*/components/`).

## 2. Findings: duplicated patterns

### D1. Duplicated app shell and unused design-system pieces (F3)
- **Status: extracted** by #244 (consolidated app shell); counts and paths below are as of 9d0dba4.
- `src/design-system/components/layout/{Sidebar,TopBar,Footer}.tsx` are imported only by their
  stories and `layout.test.tsx`; the app uses `src/components/layout/Sidebar.tsx`, which imports the
  design-system `Sidebar.css` (`src/components/layout/Sidebar.tsx:7`, per F3). `ButtonArea` has no
  user outside the design system (F3 grep, repeated: `ButtonArea.tsx`, its stories and tests only).
- Hard-coded "API online" indicator in `src/components/layout/Sidebar.tsx:171-180` (F8) is part of
  the same file.

### D2. Status / type badges re-implemented per feature
- **Status: extracted** by #246 (shared `StatusBadge`, `src/components/StatusBadge/`); counts below are as of 9d0dba4, and the `status-badge` grep now returns 0.
- `status-badge` appears in 14 lines / 13 files of `.tsx` (`grep -rn --include=*.tsx $NT -e status-badge src`)
  and, counting its 16 CSS lines in 5 `.css` files as well, in 30 lines / 18 files
  (same command without `--include`), e.g. `CustomerListPage.tsx:59`,
  `SpecificationListPage.tsx:64`, `PartyListPage.tsx:166`, `PartyDetailPage.tsx:124`,
  `CatalogDetailPage.tsx:78`, `OfferingDetailPage.tsx:104`, `CategoryDetailPage.tsx:84`,
  `CustomerDetailPage.tsx:112,163`, `PaymentMethodsList.tsx:23`. Case handling differs per call
  site: `.toLowerCase()` in catalog/customer list pages, raw value in `PartyListPage.tsx:166` and
  `CustomerDetailPage.tsx:112`.
- The class has **three independent CSS definitions with different colours**:
  `src/features/catalog/SpecificationListPage.css:31-44` (`draft`/`active`/`retired`, e.g. `active`
  = `#22c55e`), `src/features/parties/PartyDetailPage.css:96-130` (`initialized`/`validated`/
  `active`/`inactive`, `active` = `#6ee7b7`) and `src/features/catalog/components/CategoryPicker.css:207`.
  Which one wins depends on cascade order of loaded CSS (**Unverified** which wins at runtime).
- Related chips: `party-type-badge` (`PartyListPage.tsx:148`, `PartyDetailPage.tsx:121`, CSS in
  both `PartyListPage.css:117` and `PartyDetailPage.css:72`), `type-badge`
  (`debug/components/MessageDetail.tsx:28`), `bundle-badge` (`SpecificationListPage.tsx:51`,
  `SpecificationDetailPage.tsx:59`, `OfferingDetailPage.tsx:77`, `CategoryDetailPage.tsx:61`),
  `count-badge` (9 lines in 6 files incl. `.css`; 8 / 5 in `.tsx`: e.g. `CustomerDetailPage.tsx:153,179`, `TaxExemptionsSection.tsx:15`) and
  generic `.badge` variants (`index.css:432-448`, used e.g. `OfferingDetailPage.tsx:78,130`;
  `badge-secondary` and `badge-info-outline` are defined in the page-level
  `src/features/catalog/CatalogDetail.css:230,236`, not in `index.css`).

### D3. List-page scaffold repeated in six pages
- **Status: extracted** by #250 (`PageHeader`) and #252 (`SearchBar` and `DataTable`); counts, line numbers and `loading-card`/`error-card` references below are as of 9d0dba4.
`CatalogListPage`, `OfferingListPage`, `SpecificationListPage`, `CustomerListPage`, `PartyListPage`
(same structure, line numbers in brackets for the first four) share: a `useState` search term with
a case-insensitive filter (`CatalogListPage.tsx:23,36-42`, `OfferingListPage.tsx:22,35-41`,
`SpecificationListPage.tsx:22,35-41`), `page-header` with `h1.page-title` (`CatalogListPage.tsx:105-107`),
a `div.search-bar.card` with a `Search` icon and `input.search-input` (`:116-122`), then
`error ? <div class="card error-card" role="alert"> : isLoading ? <div class="card loading-card"
role="status"> : empty ? <EmptyState> : <div class="card table-card"><table class="data-table">`
(`:127-150`; same shape at `OfferingListPage.tsx:134-157`, `SpecificationListPage.tsx:141-164`,
`CustomerListPage.tsx:149-171`, `PartyListPage.tsx:282-304`), with a `useReactTable` call in each
(`CatalogListPage.tsx:94`, `OfferingListPage.tsx:101`, `SpecificationListPage.tsx:108`,
`CustomerListPage.tsx:113`, `PartyListPage.tsx:235`). `CustomerListPage` and `PartyListPage` search
through the `q` URL param (`CustomerListPage.tsx:23-38`, `PartyListPage.tsx:25-48`) rather than
client-side filtering. `CategoryListPage.tsx` deviates (tree view, no search, error is
`div.alert.alert-danger` at `:107`), so it is only partly in scope. The scaffold's CSS lives in a
page file, `src/features/parties/PartyListPage.css` (`.search-bar:26`, `.table-card:62`,
`.data-table:67`, `.loading-card:235`, `.error-card:237`), while `.page-header`/`.page-title` are
in `src/index.css:173,181`.

### D4. Loading / error blocks repeated
- **Status: extracted** by #248 (`LoadingState` / `ErrorState`, `src/components/state/`). The counts below (11 / 10 and 13 / 11) and their grep command reproduce only at baseline commit 9d0dba4; on current `main` the `loading-state` / `error-state` greps return 0.
- List pages: `loading-card` / `error-card` as in D3.
- Detail and edit pages: `loading-state` / `error-state` in 11 / 10 `.tsx` files (11 / 10 lines; 13 / 11 files when `.css` is counted; `grep -rln --include=*.tsx $NT -e loading-state src`), e.g.
  `CatalogDetailPage.tsx:20-36` (`Loader2`/`AlertCircle` icon plus text),
  `OfferingDetailPage.tsx:28-44`, `CustomerDetailPage.tsx:22-37`, `PartyDetailPage.tsx` (loading
  block around `:94`). Error wording varies (`Error: ${error.message}` vs `Failed to load customer:`).
  CSS for `.loading-state` is defined in both `PartyDetailPage.css:344` and `PartyFormPage.css:202`.
  `Loader2` appears in 51 lines of non-test code (24 of them `import` lines; `grep -rn $NT -e Loader2 src`), while `PageLoader`
  (`design-system/components/common/PageLoader.tsx`) is a separate spinner used for route fallback.

### D5. Native dialogs and an ad hoc modal (F7, F9)
- `confirm(` in 9 places: `CategoryListPage.tsx:44`, `CatalogListPage.tsx:30`,
  `PartyListPage.tsx:104,124`, `CustomerListPage.tsx:45`, `CustomerDetailPage.tsx:47`,
  `SpecificationListPage.tsx:29`, `OfferingListPage.tsx:29`, `PartyDetailPage.tsx:72`.
  `alert(` in 3: `CheckoutPage.tsx:22,39`, `CustomerOnboardPage.tsx:42`. A toast system exists
  (`useNotification().showToast(message, 'success'|'error'|'info')`,
  `design-system/components/common/Toast.tsx:3-20`, `NotificationProvider` imported at `main.tsx:7`) and is used
  by four pages (`PartyListPage`, `PartyDetailPage`, `QualifyPage`, `CompleteProfilePage`).
- The only modal is `features/customers/components/LogInteractionModal.tsx:39-41`
  (`div.modal-overlay` / `div.modal-content card`); `.modal-overlay` is styled only in
  `LogInteractionModal.css:1`. UI_ANALYSIS F9 reports it has no `role="dialog"` or focus handling;
  `@radix-ui/react-dialog` is a dependency that no file imports.

### D6. Hand-rolled deletion polling (F4)
`PartyListPage.tsx:57-100` and `PartyDetailPage.tsx:25-72` implement the same recursive
`setTimeout` poll (up to 10 attempts, 1 s apart; branches on `Deleted`, `Active`, `DeletionPending`,
404) with the same toast texts, each through `await import('../../api/client')`. Differences:
list invalidates the `parties` query and clears `deletingId`; detail calls `navigate('/parties')`
and has an initial 500 ms delay (`PartyDetailPage.tsx:30-33`). No `setTimeout` polling exists in the customers or catalog pages (grep), whose deletes do not poll.

Resolved by `ui-component-deletion-polling`: both pages now use `useDeletionPolling` (`src/features/parties/useDeletionPolling.ts`). It is a plain imperative poll loop (`await` + `setTimeout`) that lives outside React, not a TanStack Query `refetchInterval`, and it is de-duplicated per party (a module-level set of party ids; a second start for a party already being polled is ignored, and `isPolling(id)` lets a page, also one mounted later, show the delete as busy). The toast texts are unchanged and each page passes its own `maxAttempts` (list 11, detail 16 checks) and the detail its 500 ms initial delay. The post-actions differ by design: the list passes `onOutcome`, which always runs once the toast is shown, even after the user left the page (it invalidates `parties`); the detail passes `onSettled`, which runs only while the page is still mounted (it navigates to `/parties`, so a user who left is not pulled back). The task's suggested `refetchInterval` / `useSagaStatus` model was not used because a query poll is tied to the component that observes it: it stops on unmount, so leaving the page mid-delete would lose the outcome toast and the list invalidation, which the old recursive `setTimeout` still delivered.

### D7. Forms: label+input groups and buttons
- `form-group` appears in 110 lines / 15 files (101 / 14 in `.tsx`), `form-field` in 14 lines / 3 files (12 / 2 in `.tsx`), `.css` included: two names for
  the same idea (`.form-group` defined in `PartyFormPage.css:95`, `.form-field` in `index.css:340`).
  `PartyFormPage.tsx` alone has 22 raw `<input|select|textarea>`; others e.g.
  `CustomerOnboardPage.tsx` 9, `CustomerEditForm.tsx` 9, `CompleteProfilePage.tsx` 8,
  `OfferingEditForm.tsx` 6. Each repeats `<label htmlFor>` + control (`LogInteractionModal.tsx:51-60`)
  with no shared error/hint slot (**Unverified** whether any page shows per-field errors).
- Buttons: `className="btn` (prefix, `grep -rn $NT -e 'className="btn' src`) in 111 lines / 47 files (80 / 42 when a space must follow `btn`), built on the global `.btn*` classes
  (`index.css:237-328`); the design-system `ButtonArea` is unused (D1) and `.btn-icon` is defined in
  `PartyDetailPage.css:403`, not in `index.css`.

### D8. Detail-page sections and empty text
`empty-text` appears in 33 lines / 22 files, `.css` included (31 / 20 in `.tsx`; defined twice: `CatalogDetail.css:224`,
`PartyDetailPage.css:335`); `count-badge` heading pairs (D2) and `title-with-badge` blocks
(5 lines in 5 files incl. one `.css`; 4 in `.tsx`: `CatalogDetailPage.tsx:54`, `SpecificationDetailPage.tsx:57`, `OfferingDetailPage.tsx:75`,
`CategoryDetailPage.tsx:59`). The list+form pairs under `features/customers/components/`
(`MarketSegments*`, `PaymentMethods*`, `RelatedParties*`) and `features/parties/components/*Section.tsx`
follow the same "empty text or list" shape (e.g. `MarketSegmentsList.tsx:8-10`,
`RelatedPartiesList.tsx:8-10`), but the forms differ and were not compared field by field
(**Unverified** that a generic editor would fit).
On current `main` the `title-with-badge` grep returns 0 (it was absorbed by the shared `PageHeader`, #250, which replaced those four heading blocks), while `empty-text` is unchanged (33 / 22 files, 31 / 20 in `.tsx`).

**Status (ui-component-detail-section):** done. `src/components/DetailSection/` renders the card, an h2 title, a count badge (`StatusBadge`, announced as "N items" or "N <countLabel>"), optional actions and an empty text; the detail pages of parties, customers and the four catalog entities use it, and `.empty-text` is defined once, in `index.css`. The list+form pairs were investigated and not generalised (see the task's decisions).

### D9. Route wrapper
`src/router.tsx` contains 31 `<Suspense fallback={<PageLoader />}>` wrappers (`src/router.tsx:61-172`;
`grep -c '<Suspense fallback={<PageLoader />}>' src/router.tsx`) around 26 `lazy()` page imports
(`src/router.tsx:9-42`; `grep -c '= lazy(' src/router.tsx` = 26). Pure boilerplate; it is not under
`src/components/`.

### Checked, not recommended for extraction now
- Pickers: `PartyPicker.tsx` (122 lines) and `CategoryPicker.tsx` are used by 4 and 2 files
  respectively (grep of imports) but have different data sources and `CategoryPicker` is a tree
  (`CategoryPicker.css` has 20 hard-coded hex colours, UI_ANALYSIS section E). A shared combobox would need a
  deeper look; not planned.
- Dates and money: `src/lib/format.ts` already centralises formatting (`formatDate`, `formatDateTime`,
  `formatMoney`; `OfferingDetailPage` prices go through it too); the remaining ad hoc `new Date(...)`
  uses (`MessageFeed.tsx:140`, `PartyFormPage.tsx:557-563`) are single-site and left to the UX/issue analyses.
- Orphan `features/auth/LoginPage` (F13) is dead code, not a reuse candidate (removed in ui-015).

## 3. Proposed components (API, stories, tests)

All new components live in `src/components/` unless noted (sharedArea, serialized). Existing
design-system primitives are reused, not rewritten. "Stories" assume Storybook is repaired.

| # | Component | Proposed API (recommendation) | Stories | Tests |
|---|---|---|---|---|
| C1 | App shell consolidation (D1) | One `Sidebar`; decide design-system vs `components/layout`; drop or wire `TopBar`, `Footer`, `ButtonArea`; optional `useApiHealth` for the status dot | Remaining shell pieces | Merge `layout.test.tsx` and `Sidebar*.test.tsx`; keep 100% |
| C2 | `StatusBadge` (D2) | `<StatusBadge status={string} tone?="neutral\|success\|warning\|danger\|info" />`; a central status->tone map per domain; replaces `status-badge`, `party-type-badge`, `type-badge`, `bundle-badge`, `count-badge` | Every tone, unknown status | Mapping, case-insensitivity, a11y text |
| C3 | `LoadingState` / `ErrorState` (D4) | `<LoadingState label? variant="card\|page" />`, `<ErrorState title? message error? />` with `role="status"`/`role="alert"`; may wrap `PageLoader` | Variants | Roles, message fallback |
| C4 | `PageHeader` (D3) | `<PageHeader title subtitle? actions? backTo? badges? />` | With/without actions | Renders heading level 1, actions |
| C5 | List scaffold: `SearchBar` + `DataTable` (D3) | `<SearchBar value onChange onSubmit? placeholder />`; `<DataTable table={Table<T>} isLoading error emptyState />` that renders the card/table/loading/error/empty ladder around `useReactTable`; keep search-term logic in a `useListSearch` hook | Loaded, loading, error, empty, searched-empty | Per-state, sort headers, URL-param variant |
| C6 | `Modal` + `ConfirmDialog` + toast for `alert` (D5) | `<Modal open onClose title>` (Radix Dialog or equivalent; focus trap, Esc); `<ConfirmDialog open title message confirmLabel tone onConfirm onCancel />` plus `useConfirm()` returning a promise; replace the 3 `alert(` with `showToast` | Default, destructive, busy | Open/close, focus, Esc, confirm/cancel in every migrated page |
| C7 | `useDeletionPolling` hook (D6) | `useDeletionPolling({ fetchStatus, isDone, maxAttempts, intervalMs })` on TanStack Query `refetchInterval`, modelled on `useSagaStatus` (`src/features/ordering/api.ts:94-`); lives in `src/features/parties/` or `src/hooks/` | n/a | Deleted / Active / pending / 404 / timeout with fake timers |
| C8 | `FormField` (D7) | `<FormField label htmlFor? hint? error? required?>{control}</FormField>`, optional thin `TextInput`/`Select`/`Textarea` | Default, error, required | Label association, error `aria-describedby` |
| C9 | `Button` (D7) | `<Button variant size loading? icon? />` over existing `.btn*`; `ButtonArea` fate resolved: deleted by `ui-component-app-shell` | Variants, loading, disabled | Variant classes, disabled/loading |
| C10 | `DetailSection` (D8) | `<DetailSection title count? actions? emptyText?>children</DetailSection>` | With list, empty | Count badge, empty text |
| C11 | `LazyRoute` (D9) | `<LazyRoute><Page/></LazyRoute>` or a helper wrapping `Suspense` + `PageLoader` | n/a | Router test continues to pass |

## 4. Migration order (serialized because of the sharedArea)

1. `ui-component-storybook-repair` (prerequisite, `package.json` sharedArea).
2. `ui-component-app-shell` (C1): removes the biggest duplication first so later work targets one shell.
3. `ui-component-status-badge` (C2): fixes the triple CSS definition; touches many pages, small diffs.
4. `ui-component-state-cards` (C3).
5. `ui-component-page-header` (C4).
6. `ui-component-list-scaffold` (C5): builds on C2-C4.
7. `ui-component-confirm-dialog` (C6): migrates the 9 `confirm()` and 3 `alert()` sites, many in the list pages touched by C5.
8. `ui-component-deletion-polling` (C7): after C6 so the Party pages are touched once for dialogs, once for polling.
9. `ui-component-form-field` (C8).
10. `ui-component-button` (C9).
11. `ui-component-detail-section` (C10).
12. `ui-component-lazy-route` (C11): lowest value, last.

Each task depends on the one before it and on `analysis-reusable-components`; the chain keeps
`src/components/` single-writer. Every checklist includes: new component with stories (after
Storybook repair), unit tests, old markup/tests removed or migrated, `yarn lint`, `yarn build`
and the 100/100/100/100 coverage gate green, and (user-visible) a smoke run.

## 5. Not verified

- No browser run; visual equivalence of the three `status-badge` definitions was not compared.
- Which `status-badge` CSS wins at runtime.
- Whether a generic section editor can replace the customer/party list+form pairs (D8).
- Storybook behaviour after repair (cannot build today).
