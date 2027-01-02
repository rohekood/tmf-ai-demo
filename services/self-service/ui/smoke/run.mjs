// Browser smoke for self-service WITHOUT Auth0 credentials or a backend.
//
//   yarn smoke                 starts `vite` on a free port, runs the scenarios, stops it
//   SMOKE_BASE_URL=http://localhost:5173 yarn smoke     use an already running server
//   SMOKE_CHROMIUM_PATH=/path/to/headless_shell yarn smoke
//   SMOKE_ONLY='category-picker|drawer' yarn smoke     run only the scenarios whose name matches (a quick loop)
//
// How it works (UI-only; it does NOT produce a token the real BFF accepts):
//   - /config.js is answered with a stub runtime config, so Auth0 counts as configured;
//   - the Auth0 SDK cache (localStorage, cacheLocation=localstorage) and the
//     `auth0.<clientId>.is.authenticated` cookie are seeded before the app loads, so the
//     route guard sees a logged-in user and getAccessTokenSilently() is a cache hit;
//   - every /api/** request and the /ws/debug and /ws/events sockets are mocked here;
//   - unmocked /api/** requests fail the run (a missing mock must not pass silently).
// Screenshots go to smoke/screenshots/ (git-ignored). Exit code is non-zero on any failure,
// console error, or unmocked request.
import { spawn } from 'node:child_process';
import { mkdirSync, readFileSync, rmSync } from 'node:fs';
import { createServer } from 'node:net';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright';
import { findChromium } from './chromium.mjs';

const uiDir = join(dirname(fileURLToPath(import.meta.url)), '..');
const outDir = join(uiDir, 'smoke', 'screenshots');

// Node cannot import the TypeScript api module, so read the saga poll interval from its source.
// Throws if the constant is renamed or reshaped, so the no-poll check cannot silently weaken.
const pollMatch = /export const SAGA_POLL_INTERVAL_MS\s*=\s*(\d+)\s*;/.exec(
    readFileSync(join(uiDir, 'src', 'features', 'ordering', 'api.ts'), 'utf8'),
);
if (!pollMatch) throw new Error('SAGA_POLL_INTERVAL_MS not found in src/features/ordering/api.ts');
const SAGA_POLL_INTERVAL_MS = Number(pollMatch[1]);
// Same for the party deletion poll (useDeletionPolling.ts).
const delMatch = /export const DELETION_POLL_INTERVAL_MS\s*=\s*(\d+)\s*;/.exec(
    readFileSync(join(uiDir, 'src', 'features', 'parties', 'useDeletionPolling.ts'), 'utf8'),
);
if (!delMatch) throw new Error('DELETION_POLL_INTERVAL_MS not found in src/features/parties/useDeletionPolling.ts');
const DELETION_POLL_INTERVAL_MS = Number(delMatch[1]);

const CLIENT_ID = 'smoke-client';
const AUDIENCE = 'https://smoke.example/api';
const DOMAIN = 'smoke.example.auth0.com';
const SCOPE = 'openid profile email offline_access';

// ---- Fixtures --------------------------------------------------------------
const party = {
    id: 'p-1', '@type': 'Individual', status: 'Active',
    givenName: 'Ada', familyName: 'Lovelace', birthDate: '1815-12-10',
    contactMediums: [{ id: 'cm-1', mediumType: 'email', preferred: true, value: 'ada@example.com' }],
    identifications: [{ id: 'i-1', identificationType: 'Passport', identificationId: 'P123456' }],
};
const org = {
    id: 'p-2', '@type': 'Organization', status: 'Active',
    tradingName: 'Analytical Engines Ltd', isLegalEntity: true, organizationType: 'LLC',
};
const partyWithAttachment = {
    ...party, id: 'p-3',
    attachments: [{ id: 'at-1', ownerId: 'p-3', name: 'Passport scan', mimeType: 'application/pdf', attachmentType: 'Document', refType: 'S3', refId: 'https://example.com/stored.pdf' }],
};
const catalogs = [
    { id: 'cat-1', name: 'Broadband Catalog', description: 'Fixed broadband offerings', lifecycleStatus: 'Active', lastUpdate: '2026-01-15T10:00:00Z', validFor: { startDateTime: '2026-01-01T00:00:00Z' } },
    { id: 'cat-2', name: 'Mobile Catalog', description: 'Mobile plans', lifecycleStatus: 'In design', lastUpdate: '2026-02-01T10:00:00Z', validFor: { startDateTime: '2026-02-01T00:00:00Z' } },
];
const customers = [
    { id: 'c-1', name: 'Zed Communications', status: 'Active', partyId: 'p-1', partyName: 'Ada Lovelace', accounts: [{ id: 'a-1' }] },
    { id: 'c-2', name: 'Acme Broadband', status: 'Active', partyId: 'p-2', partyName: 'Analytical Engines Ltd', accounts: [] },
];
const categoryTree = [
    { id: 'cg-1', name: 'Broadband', description: 'Fixed access', lifecycleStatus: 'Active', isRoot: true },
    { id: 'cg-2', name: 'Fibre', description: 'FTTH plans', lifecycleStatus: 'Active', parentId: 'cg-1' },
    { id: 'cg-3', name: 'Mobile', lifecycleStatus: 'Active', isRoot: true },
];
// One category name that cannot wrap at a space: at 390px the picker list is about 240px wide, so a row has to
// shrink it (ellipsis) instead of pushing past the card.
const LONG_CATEGORY = 'EnterpriseGradeMetropolitanEthernetConnectivityServicesUnbrokenLabel';
const pickerCategories = [...categoryTree, { id: 'cg-4', name: LONG_CATEGORY, lifecycleStatus: 'Active', isRoot: true }];
const saga = { id: 'saga-1', cartId: 'cart-1', status: 'PROCESSING', currentStep: 'PAYMENT' };

// path (no query) -> JSON body
const cartItems = (unit1, unit2) => [
    { id: 'ci-1', offeringId: 'off-1', name: 'Fibre 500', quantity: 1, price: { amount: unit1, currency: 'EUR' }, itemPrice: [{ priceType: 'recurring', taxRate: 0.2 }] },
    { id: 'ci-2', offeringId: 'off-2', name: 'Static IP', quantity: 1, price: { amount: unit2, currency: 'EUR' }, itemPrice: [{ priceType: 'recurring', taxRate: 0.09 }] },
];
const cartReply = (id, status, totals) => ({
    id, status, totalPriceCurrency: 'EUR', ...totals,
    items: status === 'Pricing' ? cartItems(0, 0) : cartItems(49.95, 29.95),
});
const pricingTotals = { totalPriceAmount: 0, totalNetAmount: 0, totalTaxAmount: 0, taxRate: 0 };
const pricedTotals = { totalPriceAmount: 95.88, totalNetAmount: 79.9, totalTaxAmount: 15.98, taxRate: 0.2 };
// Inline pricing (the live default): no tax, net equals the total.
const noTaxTotals = { totalPriceAmount: 79.9, totalNetAmount: 79.9, totalTaxAmount: 0, taxRate: 0 };
// A cart with an install fee, as the cart service replies (cart.go MarshalJSON): cartTotalPrice lists the
// recurring total first, then the oneTime one; only the item with a fee carries itemPrice.
const feeCartReply = (id) => ({
    id, status: 'Active', totalPriceCurrency: 'EUR', ...pricedTotals,
    cartTotalPrice: [
        { priceType: 'recurring', amount: 95.88, netAmount: 79.9, taxAmount: 15.98, taxRate: 0.2, currency: 'EUR' },
        { priceType: 'oneTime', amount: 60, netAmount: 50, taxAmount: 10, taxRate: 0.2, currency: 'EUR' },
    ],
    items: [
        {
            id: 'ci-1', offeringId: 'off-1', name: 'Fiber Internet 500 Installed', quantity: 1, price: { amount: 49.95, currency: 'EUR' },
            itemPrice: [
                { priceType: 'recurring', unitPrice: 49.95, currency: 'EUR' },
                { priceType: 'oneTime', unitPrice: 50, currency: 'EUR', taxRate: 0.2, netAmount: 50, taxAmount: 10 },
            ],
        },
        { id: 'ci-2', offeringId: 'off-2', name: 'Static IP', quantity: 1, price: { amount: 29.95, currency: 'EUR' } },
    ],
});
// The TMF622 productOrder the confirmation reads (GET /api/me/orders/{id}, owner-checked by the BFF): the cart's
// items as productOrderItem and its price list as orderTotalPrice (recurring first, a oneTime entry only with a fee).
// The cart behind it is not read at all, so it may be Active, expired or gone.
const orderReply = (id, cart) => ({
    id, state: 'completed', '@type': 'ProductOrder', relatedParty: [{ id: 'cust-1', role: 'customer' }],
    productOrderItem: cart.items,
    orderTotalPrice: cart.cartTotalPrice ?? [
        { priceType: 'recurring', amount: cart.totalPriceAmount, netAmount: cart.totalNetAmount, taxAmount: cart.totalTaxAmount, taxRate: cart.taxRate, currency: cart.totalPriceCurrency },
    ],
});
// Free installation slots as the BFF offers them (UTC, grouped by day on screen).
const installSlots = [
    { startDateTime: '2026-12-28T08:00:00Z', endDateTime: '2026-12-28T10:00:00Z' },
    { startDateTime: '2026-12-28T10:00:00Z', endDateTime: '2026-12-28T12:00:00Z' },
    { startDateTime: '2026-12-29T08:00:00Z', endDateTime: '2026-12-29T10:00:00Z' },
];
const apiRoutes = {
    '/api/me/orders/ORD-1001': orderReply('ORD-1001', cartReply('cart-1', 'Active', pricedTotals)),
    '/api/me/customer': { status: 'ready', partyId: 'p-1', customer: { id: 'cust-1' } },
    '/api/me/products': [], // the sidebar's product count
    '/api/me/notifications': { notifications: [] }, // the sidebar's Notifications probe
    '/api/me/loyalty': { account: null },
    '/api/me/recommendations': { recommendations: [] }, // the cart's RecommendationsSection (advisory; none offered)
    '/api/parties': [party, org],
    '/api/parties/p-1': party,
    '/api/parties/p-2': org,
    '/api/parties/p-3': partyWithAttachment,
    '/api/categories': [],
    '/api/catalogs': catalogs,
    '/api/catalogs/cat-1': catalogs[0],
    '/api/customers': customers,
    '/api/customers/c-1': { ...customers[0], accounts: [{ id: 'a-1', name: 'Main account', accountStatus: 'active', accountType: 'Billing' }] },
    '/api/categories/cg-3': categoryTree[2],
    '/api/orders/saga/saga-1': saga,
    '/api/offerings/off-1': {
        id: 'off-1', name: 'Fibre 500', description: 'Fibre to the home', lifecycleStatus: 'Active', isBundle: false, isSellable: true,
        validFor: { startDateTime: '2026-01-01T00:00:00Z' }, lastUpdate: '2026-01-15T10:00:00Z',
        productOfferingPrice: [{ id: 'pr-1', priceType: 'recurring', price: { unit: 'EUR', value: 49.95 }, unitOfMeasure: 'month' }],
        categories: [],
    },
    // The cart service's reply shape: totalPriceAmount is the GROSS (net + tax) and what checkout pays.
    '/api/payment/config': { provider: 'mock', publishableKey: '', mock: true },
    '/api/cart/cart-1': cartReply('cart-1', 'Active', { totalPriceAmount: 95.88, totalNetAmount: 79.9, totalTaxAmount: 15.98, taxRate: 0.2 }),
    '/api/orders/saga/saga-timed-out': { id: 'saga-timed-out', cartId: 'cart-2', status: 'TIMED_OUT', currentStep: 'PAYMENT' },
};


// A saga held for credit review (docs/design/04_order_capture_saga.md s.7): HELD at ORDER_HOLD, the held order's id and
// the Credit Check referral reasons in the payload. `status` overrides it for the first poll of a sequence.
function heldSaga(id, orderId, reasons, status = 'HELD') {
    return { id, cartId: 'cart-1', status, currentStep: 'ORDER_HOLD', orderId, payload: { creditReferral: { reasons } } };
}

// The under-review notice: its title, the reason in plain words, the order id, a warning (not danger) badge, and no
// failure alert. Asserted by text, so a missing notice or a leaked code fails the run.
async function checkUnderReview(page, problems, shot, name) {
    const notice = page.getByRole('status').filter({ hasText: 'Your order is under review' });
    await notice.waitFor({ timeout: 10_000 });
    const text = (await notice.textContent()) ?? '';
    if (!/We could not reach the credit agency to complete the check/i.test(text)) problems.push(`held notice lacks the bureau reason: ${text}`);
    if (/BUREAU_UNAVAILABLE/.test(text)) problems.push(`held notice leaks the reason code: ${text}`);
    if (!/Nothing has been reserved or charged/.test(text)) problems.push(`held notice does not say nothing was charged: ${text}`);
    if (!text.includes('ord-held')) problems.push(`held notice lacks the order id: ${text}`);
    const badge = await page.getByText('HELD', { exact: true }).getAttribute('class');
    if (!badge?.includes('badge-warning')) problems.push(`HELD badge is not warning: ${badge}`);
    if (await page.getByRole('alert').count()) problems.push('a held order shows a failure alert');
    // A held order is not in progress (TMF622 state held): its own heading, no empty step circles.
    if (!(await page.getByRole('heading', { level: 1, name: 'Order Under Review' }).count())) problems.push('held page lacks the Order Under Review heading');
    if (await page.getByText('Processing Order').count()) problems.push('held page still says Processing Order');
    if (await page.locator('.step-tracker').count()) problems.push('held page still shows the step tracker');
    await expectContrast(notice, problems, 'under-review notice');
    await shot(name);
}

// DataTable on the customers list: sortable headers are buttons (keyboard-operable) with aria-sort,
// the action column has a hidden header name, and the table sits in a focusable scroll region.
async function checkCustomersTable(page, problems, { narrow }) {
    const region = page.getByRole('region', { name: 'customers table' });
    if (await region.getAttribute('tabindex') !== '0') problems.push('scroll region is not focusable');
    const dims = await region.evaluate((el) => ({ sw: el.scrollWidth, cw: el.clientWidth }));
    if (narrow && dims.sw <= dims.cw) problems.push(`narrow table does not overflow its region (${dims.sw} <= ${dims.cw})`);
    if (narrow) {
        // Behavioural guard: the region must really scroll (overflow-x: visible/hidden would not honour scrollLeft).
        const scroll = await region.evaluate((el) => { el.scrollLeft = 40; return { left: el.scrollLeft, ox: globalThis.getComputedStyle(el).overflowX }; });
        if (scroll.left <= 0) problems.push(`narrow table region does not scroll horizontally (scrollLeft ${scroll.left})`);
        if (scroll.ox !== 'auto') problems.push(`scroll region overflow-x is ${scroll.ox}, expected auto`);
    }
    if (!narrow && dims.sw > dims.cw) problems.push(`wide table scrolls unexpectedly (${dims.sw} > ${dims.cw})`);
    const th = page.getByRole('columnheader', { name: 'Name' });
    if (await th.getAttribute('aria-sort') !== 'none') problems.push('Name header should start aria-sort=none');
    await th.getByRole('button').focus();
    await page.keyboard.press('Enter');
    if (await th.getAttribute('aria-sort') !== 'ascending') problems.push('Enter did not sort ascending');
    const first = await page.locator('.data-table tbody tr').first().locator('td').first().textContent();
    if (first !== 'Acme Broadband') problems.push(`first row after sort: ${first}`);
    await page.keyboard.press('Space');
    if (await th.getAttribute('aria-sort') !== 'descending') problems.push('Space did not sort descending');
    if (!(await page.getByRole('columnheader', { name: 'Actions' }).count())) problems.push('action header has no accessible name');
}

// Every visible text control on a form page has an accessible name (an associated label, aria-label or
// aria-labelledby). A placeholder alone is not a name, nor is a blank aria-label or an aria-labelledby
// whose ids resolve to nothing with text.
async function checkFormFields(page, problems) {
    const unnamed = await page.evaluate(() => [...globalThis.document.querySelectorAll('main input:not([type=checkbox]):not([type=radio]), main select, main textarea')]
        .filter((el) => {
            if (el.offsetParent === null || el.labels?.length) return false;
            if (el.getAttribute('aria-label')?.trim()) return false;
            // aria-labelledby names the control only if some id resolves to an element with text.
            const ids = (el.getAttribute('aria-labelledby') ?? '').split(/\s+/).filter(Boolean);
            return !ids.some((id) => globalThis.document.getElementById(id)?.textContent?.trim());
        })
        .map((el) => el.outerHTML.slice(0, 80)));
    for (const u of unnamed) problems.push(`form control without a label: ${u}`);
}

// Keyboard focus is visible on every control of a form (UI-010, WCAG 2.4.7 / 1.4.11): Tab through the page and
// check each input / select / textarea in <main> shows a solid >= 2px outline in the focus-ring token colour, and
// that the ring is not clipped: no ancestor with overflow other than visible may cut the outline box (a fixed
// element is checked against the viewport instead). Prints the measurements so a before/after comparison against
// main is possible, then screenshots the first text-like control while it has focus.
// Options: `selector` (default: the form controls of <main>), `anyColour` (buttons and links keep their own ring
// colour; only its presence is asserted).
// Runtime: the walk stops as soon as Tab wraps back to the first element it visited (instead of a fixed 80
// presses; it is logged with its press count, and hitting the cap is a failure), and the 0.15s border-color / box-shadow transition is awaited as a condition (every running
// animation finished, in the same round trip as the measurement), not as a fixed 250 ms sleep.
const MAX_TABS = 80;
const FORM_CONTROLS = 'main input, main select, main textarea';

// Runs in the page: waits for running transitions, then measures `document.activeElement` if it matches `sel`.
// Returns null when it does not (or is disabled), `{ repeat: true }` when focus is back on the FIRST element of this
// walk (Tab wrapped round). Any other revisit is measured again: a widget may legitimately redirect focus to a control
// that already had it, and that must not end the walk early.
async function measureActiveInPage({ sel, track }) {
    const doc = globalThis.document;
    const el = doc.activeElement;
    if (track) {
        // A date input holds several Tab stops (month, day, year): the same element again right away is not a wrap.
        if (el && el !== doc.body && el !== globalThis.__smokeLast) {
            if (!globalThis.__smokeFirst) globalThis.__smokeFirst = el;
            else if (el === globalThis.__smokeFirst) return { repeat: true };
        }
        globalThis.__smokeLast = el;
    }
    if (!el || !el.matches(sel) || el.disabled) return null;
    // Infinite animations (spinners, pulsing status dots) never finish: only the finite ones are awaited.
    await Promise.all(doc.getAnimations().filter((a) => a.effect?.getComputedTiming().endTime !== Infinity).map((a) => a.finished.catch(() => {})));
    const cs = globalThis.getComputedStyle(el);
    const r = el.getBoundingClientRect();
    // The outline box: the border box grown by offset + width on every side.
    const grow = Number.parseFloat(cs.outlineOffset) + Number.parseFloat(cs.outlineWidth);
    const ring = { left: r.left - grow, top: r.top - grow, right: r.right + grow, bottom: r.bottom + grow };
    const clippedBy = [];
    const outside = (box, edges) => box.left < edges.left - 0.5 || box.top < edges.top - 0.5 || box.right > edges.right + 0.5 || box.bottom > edges.bottom + 0.5;
    // A fixed element escapes its ancestors' overflow but is cut by the viewport; everything else is clipped by its
    // ancestors (the page itself scrolls, so the viewport edge does not clip it).
    if (cs.position === 'fixed' && outside(ring, { left: 0, top: 0, right: globalThis.innerWidth, bottom: globalThis.innerHeight })) clippedBy.push('the viewport');
    for (let a = cs.position === 'fixed' ? null : el.parentElement; a && a !== doc.body && a !== doc.documentElement; a = a.parentElement) {
        const ac = globalThis.getComputedStyle(a);
        if (ac.overflowX === 'visible' && ac.overflowY === 'visible') continue;
        const ar = a.getBoundingClientRect();
        const inner = { left: ar.left + a.clientLeft, top: ar.top + a.clientTop };
        inner.right = inner.left + a.clientWidth;
        inner.bottom = inner.top + a.clientHeight;
        // The scrollable axis can be scrolled to; only a hidden / clip axis or a box edge cuts it for good.
        if (outside(ring, inner)) clippedBy.push(`${a.tagName.toLowerCase()}.${a.className}`.slice(0, 60));
    }
    return {
        key: el.id || el.name || el.getAttribute('aria-label') || el.textContent?.trim().slice(0, 30) || `${el.tagName}#${[...el.form?.elements ?? []].indexOf(el)}`,
        type: el.type ?? el.tagName.toLowerCase(), focusVisible: el.matches(':focus-visible'),
        outline: `${cs.outlineStyle} ${cs.outlineWidth} ${cs.outlineColor} +${cs.outlineOffset}`,
        outlineStyle: cs.outlineStyle, outlineWidth: Number.parseFloat(cs.outlineWidth), outlineColor: cs.outlineColor,
        border: `${cs.borderTopWidth} ${cs.borderTopStyle} ${cs.borderTopColor}`, shadow: cs.boxShadow,
        height: Math.round(r.height * 100) / 100, width: Math.round(r.width * 100) / 100, clippedBy,
    };
}

// The computed colour of the focus-ring token.
const ringColour = (page) => page.evaluate(() => {
    const probe = globalThis.document.createElement('i');
    probe.style.color = 'var(--primary-text)';
    globalThis.document.body.append(probe);
    const c = globalThis.getComputedStyle(probe).color;
    probe.remove();
    return c;
});

// Asserts one measurement: :focus-visible, a solid >= 2px ring in the token colour, not clipped.
function assertFocusRing(m, ring, anyColour, problems) {
    if (!m.focusVisible) problems.push(`${m.key} (${m.type}) is focused by keyboard but not :focus-visible`);
    if (m.outlineStyle !== 'solid' || m.outlineWidth < 2 || (!anyColour && m.outlineColor !== ring)) problems.push(`${m.key} (${m.type}) has no 2px ${anyColour ? '' : `${ring} `}focus ring: ${m.outline}`);
    if (m.clippedBy.length) problems.push(`${m.key} (${m.type}) focus ring is clipped by ${m.clippedBy.join(', ')}`);
}

async function checkInputFocus(page, problems, shot, name, { selector = FORM_CONTROLS, anyColour = false } = {}) {
    const ring = await ringColour(page);
    await page.evaluate(() => { globalThis.__smokeFirst = null; globalThis.__smokeLast = null; });
    const seen = new Map();
    let shotTaken = false;
    let presses = 0;
    let ended = `the ${MAX_TABS}-press cap`;
    for (let i = 0; i < MAX_TABS; i++) {
        await page.keyboard.press('Tab');
        presses++;
        const m = await page.evaluate(measureActiveInPage, { sel: selector, track: true });
        if (m?.repeat) { ended = 'wrap'; break; } // Tab is back on the first element of the walk: the whole tab order has been walked
        if (m && !seen.has(m.key)) {
            seen.set(m.key, m);
            if (!shotTaken && !['radio', 'checkbox'].includes(m.type)) { shotTaken = true; await shot(`${name}-focused`); }
        }
    }
    console.log(`       tab walk ${name}: ${presses} Tab presses, ended by ${ended}`);
    if (ended !== 'wrap') problems.push(`${name}: the Tab walk never wrapped back to its first element in ${MAX_TABS} presses`);
    if (!seen.size) problems.push('no form control received keyboard focus');
    for (const m of seen.values()) {
        console.log(`       focus ${name} ${m.type} ${m.key}: outline ${m.outline}; border ${m.border}; shadow ${m.shadow}; ${m.width}x${m.height}`);
        assertFocusRing(m, ring, anyColour, problems);
    }
    return seen;
}

async function checkCompleteProfile(page, problems, shot, name) {
    await checkFormFields(page, problems);
    const seen = await checkInputFocus(page, problems, shot, name);
    if (!seen.has('profile-phone')) problems.push('Phone (type=tel) did not receive keyboard focus');
    const same = await page.evaluate(() => {
        const get = (id) => { const cs = globalThis.getComputedStyle(globalThis.document.getElementById(id)); return [cs.backgroundColor, cs.borderTopWidth, cs.borderTopColor, cs.borderRadius, cs.paddingTop, cs.color].join('|'); };
        return [get('profile-phone'), get('profile-street')];
    });
    // The Street field is a type=text input: the phone field must be styled identically (no unstyled white box).
    // Focus leaves a ring on whichever was focused last, so compare the resting colours only.
    const [phone, street] = same.map((v) => v.split('|').slice(0, 6).join('|'));
    if (phone.split('|')[0] === 'rgb(255, 255, 255)') problems.push('Phone field has a white background');
    else if (phone.split('|').slice(1).join('|') !== street.split('|').slice(1).join('|')) problems.push(`Phone field is styled differently from Street: ${phone} vs ${street}`);
}

// Detail pages (DetailSection): the outline is the h1 followed by h2 section titles only, and the
// count badges say what they count ("1 items" for a screen reader), not just a bare number.
async function checkDetailOutline(page, problems, sections) {
    const levels = await page.evaluate(() => [...globalThis.document.querySelectorAll('main h1, main h2, main h3, main h4')]
        .map((h) => ({ level: Number(h.tagName[1]), text: h.textContent.trim() })));
    if (levels[0]?.level !== 1) problems.push(`first heading is not an h1: ${JSON.stringify(levels[0])}`);
    for (const h of levels.slice(1)) if (h.level !== 2) problems.push(`heading "${h.text}" is h${h.level}, expected h2`);
    const names = levels.filter((h) => h.level === 2).map((h) => h.text);
    for (const want of sections) if (!names.includes(want)) problems.push(`section "${want}" missing (have ${names.join(', ')})`);
    for (const badge of await page.locator('main .detail-section__header .badge').all()) {
        const text = (await badge.textContent())?.trim() ?? '';
        if (!/^\d+ \w+/.test(text)) problems.push(`count badge without a meaning: "${text}"`);
    }
}

// Runs in the page: the WCAG contrast ratio of an element's computed text colour on the colour it is really painted
// over (its own background, blended over each ancestor's until one is opaque; white if the chain never is). Waits
// for the element's running transitions first, so a :hover state is measured after the colour has settled. Used where
// a screenshot cannot show a state (hover) or where the exact colour pair is the point. Returns the pair as well, so
// a failure names the colours. Also returns the alpha of the element's own background: an ancestor can make a missing
// fill look fine (white on the page is 18.83:1), so callers whose element must paint its own fill assert it is opaque.
async function measureContrastInPage(el) {
    await Promise.all(el.getAnimations().map((a) => a.finished.catch(() => {})));
    const parse = (c) => {
        if (!/^rgba?\(/.test(c)) throw new Error(`unexpected computed colour ${c}`);
        const [r, g, b, a = 1] = c.match(/[\d.]+/g).map(Number);
        return { r, g, b, a };
    };
    const over = (top, under) => ({ r: top.r * top.a + under.r * (1 - top.a), g: top.g * top.a + under.g * (1 - top.a), b: top.b * top.a + under.b * (1 - top.a), a: 1 });
    const layers = [];
    for (let a = el; a; a = a.parentElement) {
        const c = parse(globalThis.getComputedStyle(a).backgroundColor);
        layers.push(c);
        if (c.a === 1) break;
    }
    const ownAlpha = layers[0].a;
    let bg = layers[layers.length - 1].a === 1 ? layers.pop() : { r: 255, g: 255, b: 255, a: 1 };
    while (layers.length) bg = over(layers.pop(), bg);
    const fg = over(parse(globalThis.getComputedStyle(el).color), bg);
    const lum = ({ r, g, b }) => [r, g, b].map((v) => v / 255).map((c) => (c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4)).reduce((acc, c, i) => acc + c * [0.2126, 0.7152, 0.0722][i], 0);
    const [hi, lo] = [lum(fg), lum(bg)].sort((x, y) => y - x);
    const hex = (c) => `#${[c.r, c.g, c.b].map((v) => Math.round(v).toString(16).padStart(2, '0')).join('')}`;
    return { ratio: (hi + 0.05) / (lo + 0.05), text: hex(fg), background: hex(bg), ownAlpha };
}

// Asserts `locator` reaches `min`:1 (4.5 for text, 3 for an icon) and logs the measured pair, so the run output is evidence.
// `ownFill: true` also requires the element's own background to be opaque (a pill, chip or button that must paint its
// own colour), so deleting that fill fails here by itself instead of passing on the ancestor's background. Only the
// background colour counts: a gradient or background-image fill reports alpha 0, so it is out of scope for ownFill.
async function expectContrast(locator, problems, label, min = 4.5, { ownFill = false } = {}) {
    const m = await locator.evaluate(measureContrastInPage);
    console.log(`       contrast ${label}: ${m.text} on ${m.background} = ${m.ratio.toFixed(2)}:1 (needs ${min}:1)`);
    if (m.ratio < min) problems.push(`${label}: ${m.text} on ${m.background} is ${m.ratio.toFixed(2)}:1, needs ${min}:1`);
    if (ownFill && m.ownAlpha !== 1) problems.push(`${label}: own background is not opaque (alpha ${m.ownAlpha}), contrast was measured on an ancestor`);
}

const qualifyRoutes = {
    'POST /api/qualification/check': {
        sessionId: 'qs-1', status: 'Qualified',
        qualifiedOffers: [
            { offeringId: 'off-1', offeringName: 'Fibre 500', price: { amount: 49.95, currency: 'EUR', taxIncluded: true }, priceType: 'generic', eligibility: 'QUALIFIED' },
            { offeringId: 'off-3', offeringName: 'Fibre 1000', price: { amount: 1234.5, currency: 'EUR', taxIncluded: false }, priceType: 'generic', eligibility: 'QUALIFIED' },
        ],
    },
};

// Intl puts no-break spaces between an amount and its currency sign; compare with plain spaces.
const plainSpaces = (text) => text.replace(/[\u00a0\u202f]/g, ' ');

// Cart page: line prices and the total are formatted money (`€49.95`), not `49.95 EUR`.
async function checkCart(page, problems, requests, shot) {
    const text = plainSpaces((await page.locator('main').textContent()) ?? '');
    for (const want of ['€49.95', '€29.95', '€79.90', '€15.98', '€95.88', 'Tax (20%)', 'incl. 20% VAT', 'incl. 9% VAT']) if (!text.includes(want)) problems.push(`cart lacks ${want}`);
    if (/\bEUR\b/.test(text)) problems.push('cart still shows a raw currency code');
    const vp = page.viewportSize();
    if (vp.width <= 640) {
        const btn = await page.getByRole('button', { name: 'Proceed to Checkout' }).boundingBox();
        const card = await page.locator('.card', { has: page.getByRole('button', { name: 'Proceed to Checkout' }) }).first().boundingBox();
        if (!btn || !card || btn.x < card.x || btn.x + btn.width > card.x + card.width) problems.push(`Proceed to Checkout (${JSON.stringify(btn)}) is not inside its card (${JSON.stringify(card)})`);
    }
    // The cart has no text inputs: its keyboard stops are buttons and links, which keep their own ring colour.
    await expectContrast(page.getByRole('button', { name: 'Remove' }).first(), problems, 'cart Remove link');
    const seen = await checkInputFocus(page, problems, shot, vp.width <= 640 ? 'cart-narrow' : 'cart', { selector: 'main button, main a', anyColour: true });
    if (!seen.has('Proceed to Checkout')) problems.push('Proceed to Checkout did not receive keyboard focus');
}

// Narrow layouts: nothing inside a card may stick out past the card's content box (a non-wrapping
// price/button row once clipped "Proceed to Checkout"). Elements inside a horizontally scrolling
// region (data tables) are exempt: they scroll on purpose.
// Every row of the open category picker list (the long name included) must sit inside the list and its card
// without being scrolled or clipped: a scrollbar or a cut-off row is an overflow too.
async function checkPickerRowsFit(page, problems) {
    const m = await page.evaluate((longName) => {
        const doc = globalThis.document;
        const items = [...doc.querySelectorAll('.picker-dropdown .picker-item')];
        const list = doc.querySelector('.picker-dropdown .picker-list');
        const card = list?.closest('.card');
        const lr = list?.getBoundingClientRect();
        const cr = card?.getBoundingClientRect();
        return {
            hasLong: items.some((i) => i.textContent.includes(longName)),
            listWidth: lr && Math.round(lr.width),
            bad: items.filter((i) => {
                const r = i.getBoundingClientRect();
                return i.scrollWidth > i.clientWidth + 0.5 || r.right > lr.right + 0.5 || r.left < lr.left - 0.5 || (cr && r.right > cr.right + 0.5);
            }).map((i) => `${i.textContent.slice(0, 20)}: ${i.scrollWidth} > ${i.clientWidth}, right ${Math.round(i.getBoundingClientRect().right)} vs list ${Math.round(lr.right)} / card ${cr && Math.round(cr.right)}`),
            listOverflow: list && list.scrollWidth > list.clientWidth + 0.5,
        };
    }, LONG_CATEGORY);
    if (!m.hasLong) problems.push('category picker does not list the long category name');
    for (const b of m.bad) problems.push(`category picker row overflows its list or card: ${b}`);
    if (m.listOverflow) problems.push('category picker list scrolls horizontally');
    console.log(`       category picker list ${m.listWidth}px wide, ${m.bad.length} overflowing row(s)`);
}

async function checkFitsCards(page, problems) {
    const bad = await page.evaluate(() => {
        const out = [];
        for (const card of globalThis.document.querySelectorAll('.card')) {
            const cs = globalThis.getComputedStyle(card);
            const limit = card.getBoundingClientRect().right - Number.parseFloat(cs.paddingRight) - Number.parseFloat(cs.borderRightWidth);
            for (const el of card.querySelectorAll('*')) {
                const r = el.getBoundingClientRect();
                if (r.width === 0 || r.right <= limit + 0.5) continue;
                let scrolls = false;
                for (let a = el; a && a !== card; a = a.parentElement) {
                    // Only auto/scroll regions let the user reach the overflow; `hidden` (and `clip`) CLIPS it, so a
                    // sticking-out element under one is still a defect.
                    if (/^(auto|scroll)$/.test(globalThis.getComputedStyle(a).overflowX)) scrolls = true;
                }
                if (!scrolls) out.push(`${el.tagName.toLowerCase()}${el.className ? '.' + String(el.className).split(' ')[0] : ''} "${(el.textContent ?? '').trim().slice(0, 30)}" right ${Math.round(r.right)} > card content ${Math.round(limit)}`);
            }
        }
        return out;
    });
    bad.slice(0, 5).forEach((b) => problems.push(`narrow: element sticks out of its card: ${b}`));
}

// Order confirmation: the way on goes to Check Availability, not the admin start page.
async function checkConfirmation(page, problems) {
    const link = page.getByRole('link', { name: 'Check availability for another address' });
    if (await link.getAttribute('href') !== '/order/qualify') problems.push('confirmation link does not go to /order/qualify');
}

// Qualify results: offer cards show formatted prices.
async function checkQualifyOffers(page, problems) {
    await page.getByLabel('Street').fill('Main St');
    await page.getByLabel('Number').fill('1');
    await page.getByLabel('City').fill('Tallinn');
    await page.getByLabel('ZIP').fill('10111');
    await page.getByRole('button', { name: /check/i }).first().click();
    await page.getByText('Fibre 500').first().waitFor({ timeout: 15_000 });
    const text = plainSpaces((await page.locator('main').textContent()) ?? '');
    for (const want of ['€49.95', '€1,234.50']) if (!text.includes(want)) problems.push(`offer cards lack ${want}`);
    if (/\bEUR\b/.test(text)) problems.push('offer cards still show a raw currency code');
    // Signed in (the smoke seeds an Auth0 session): every offer is the standard price, tier pricing comes in the cart.
    const notes = await page.locator('.offering-card__price-note').allTextContents();
    if (notes.length !== 2 || !notes.every((n) => n.includes('your tier pricing is applied in the cart'))) problems.push(`offer cards lack the signed-in note 'your tier pricing is applied in the cart': ${JSON.stringify(notes)}`);
}

// Checkout page: the mock hosted capture's test cards sit in one fieldset named by its legend, the test-mode notice is
// visible, Place Order waits for a captured method and the order summary shows each cart line and the total.
async function checkCheckout(page, problems, shot, name, kind = 'single') {
    const group = page.getByRole('group', { name: 'Test card' });
    // The cards render after the payment config loads (slowly on a loaded host): wait for the group and all three
    // radios before counting, and count by polling so a render in progress is not read as a wrong number.
    const radios = group.getByRole('radio');
    await group.waitFor({ timeout: 30_000 });
    await radios.nth(2).waitFor({ timeout: 30_000 });
    const settled = await page.waitForFunction(
        (el) => el.querySelectorAll('input[type="radio"]').length === 3,
        await group.elementHandle(),
        { timeout: 5_000 },
    ).then(() => true, () => false);
    if (!settled || await radios.count() !== 3) problems.push('test card group does not hold the three test cards');
    if (!(await page.getByRole('button', { name: 'Place Order' }).isDisabled())) problems.push('Place Order is enabled before a payment method was captured');
    const note = page.getByRole('note');
    if (!(await note.isVisible()) || !/nothing is charged/.test((await note.textContent()) ?? '')) problems.push('test-mode payment notice missing');
    const summary = (await page.locator('.checkout-summary').textContent()) ?? '';
    // Rows come from the cart lines: Fibre 500 (qualified) gets its address; the Static IP add-on has no
    // qualification data and is never labelled; a line qualified for another address gets its own block.
    // 'none' (no snapshot or a malformed one) hides the block entirely and the page still works; 'ambiguous'
    // hides the address of the offering added for two addresses and says so in a quiet hint.
    const blocks = await page.locator('.checkout-summary dl.summary-qualified').allTextContents();
    const wantBlocks = { single: 1, mixed: 2, none: 0, ambiguous: 0 }[kind];
    if (blocks.length !== wantBlocks) problems.push(`expected ${wantBlocks} qualified block(s), got ${blocks.length}`);
    const hint = await page.locator('.checkout-summary .summary-qualified-hint').allTextContents();
    if (hint.length !== (kind === 'ambiguous' ? 1 : 0)) problems.push(`expected ${kind === 'ambiguous' ? 1 : 0} ambiguity hint(s), got ${hint.length}`);
    if (kind === 'ambiguous' && !/more than one address: Fibre 500/.test(hint[0] ?? '')) problems.push('ambiguity hint does not name Fibre 500');
    if (kind === 'ambiguous') {
        // Accessibility tree of the Order Summary region: the hint is plain paragraph text read in order
        // after the section name, and the region carries no aria-describedby (decision: not wanted, the
        // hint is part of the content a screen reader walks through, not a description of the region).
        const tree = await page.getByRole('region', { name: 'Order Summary' }).ariaSnapshot();
        console.log(`[checkout-ambiguous a11y tree]\n${tree}`);
        if (!/- paragraph: .*more than one address: Fibre 500/.test(tree)) problems.push('a11y tree: the ambiguity hint is not a plain paragraph in the Order Summary region');
        if (await page.getByRole('region', { name: 'Order Summary' }).getAttribute('aria-describedby') !== null) problems.push('Order Summary region has an aria-describedby');
    }
    if (kind === 'single' || kind === 'mixed') {
        if (!plainSpaces(summary).includes('Main St 10, 10001 Tallinn')) problems.push('order summary lacks the qualified address');
        if (!plainSpaces(blocks[0] ?? '').includes('Qualified serviceFibre 500')) problems.push('first qualified block is not Fibre 500');
        if (kind === 'mixed' ? !plainSpaces(blocks[1] ?? '').includes('Side Rd 2, 50050 Tartu') : blocks.some((b) => b.includes('Static IP'))) problems.push(kind === 'mixed' ? 'mixed cart lacks the second address' : 'the add-on without qualification data is labelled');
    } else if (/Service address|Tallinn|Tartu/.test(summary)) problems.push('an address is shown although no usable qualification data exists');
    if (await group.getAttribute('aria-describedby') !== (await note.getAttribute('id'))) problems.push('payment group is not described by the test-mode notice');
    for (const want of ['Fibre 500', 'Static IP', '€49.95', '€29.95', '€79.90', '€15.98', '€95.88']) if (!plainSpaces(summary).includes(want)) problems.push(`order summary lacks ${want}`);
    await checkDetailOutline(page, problems, ['Payment', 'Order Summary']);
    const seen = await checkInputFocus(page, problems, shot, name);
    if (![...seen.values()].some((m) => m.type === 'radio')) problems.push('no payment radio received keyboard focus');
}

// The wait is defensive against focus-return timing under load, since the original flake was observed once.
// A dialog closes and Radix hands focus back to its trigger a frame or two AFTER the key press / click, so neither is
// read immediately (that raced, and failed once with "focus did not return to the Delete button after Escape"):
// wait, with a bounded timeout, until the dialog is gone and `trigger` is the active element, then report which
// half failed. `triggerName` null skips the focus half (a caller whose trigger is re-rendered by the action).
async function expectDialogClosedFocusOn(page, problems, dialog, trigger, how, what, triggerName = 'Delete button') {
    try { await dialog.waitFor({ state: 'detached', timeout: 5_000 }); } catch { problems.push(`${how} did not close the ${what}`); return; }
    if (triggerName === null) return;
    const handle = await trigger.elementHandle({ timeout: 5_000 });
    try {
        await page.waitForFunction((el) => el === globalThis.document.activeElement, handle, { timeout: 5_000 });
    } catch { problems.push(`focus did not return to the ${triggerName} after ${how}`); }
}

// A delete confirm on a list/detail page: opening it shows a modal dialog named `title` that mentions `mention`,
// Cancel closes it without a DELETE, and confirming sends exactly the DELETE to `deletePath`.
async function checkConfirmFlow(page, problems, requests, shot, { open, title, mention, deletePath, shotName }) {
    const dialog = page.getByRole('dialog', { name: title });
    await open().click();
    await dialog.waitFor({ timeout: 5_000 });
    if (mention && !(await dialog.textContent())?.includes(mention)) problems.push(`${title} dialog does not mention ${mention}`);
    if (await dialog.getAttribute('aria-modal') === 'false') problems.push(`${title} dialog is not modal`);
    await shot(shotName);
    await dialog.getByRole('button', { name: 'Cancel' }).click();
    await expectDialogClosedFocusOn(page, problems, dialog, open(), 'Cancel', `${title} dialog`, null);
    if (requests.some((r) => r.startsWith('DELETE '))) problems.push(`a cancelled ${title} still sent DELETE`);
    await open().click();
    await dialog.waitFor({ timeout: 5_000 });
    await dialog.getByRole('button', { name: 'Delete', exact: true }).click();
    await page.waitForFunction(() => !globalThis.document.querySelector('[role=dialog]'), null, { timeout: 5_000 });
    if (!requests.includes(`DELETE ${deletePath}`)) problems.push(`confirming ${title} did not send DELETE ${deletePath}`);
}

// Every row action (View/Edit/Delete) of the category tree must be reachable: its whole box lies inside the viewport
// AND inside every ancestor that clips (overflow other than visible). The card clips with overflow:hidden, so a row
// that overflows the card hides its buttons while the page itself stays within the viewport.
async function expectRowActionsUnclipped(page, problems, when) {
    const bad = await page.evaluate(() => {
        const out = [];
        const vw = globalThis.document.documentElement.clientWidth;
        const vh = globalThis.innerHeight;
        const els = [...globalThis.document.querySelectorAll('.category-item .category-actions > *')];
        if (els.length === 0) return ['no row action buttons found'];
        for (const el of els) {
            const r = el.getBoundingClientRect();
            const name = `${el.closest('.category-item').textContent.trim().split(/\s+/)[0]} ${el.getAttribute('title')}`;
            if (r.left < -0.5 || r.right > vw + 0.5 || r.top < -0.5 || r.bottom > vh + 0.5) out.push(`${name} outside the viewport ${vw}x${vh}: ${JSON.stringify(r)}`);
            for (let a = el.parentElement; a; a = a.parentElement) {
                const o = globalThis.getComputedStyle(a);
                if (o.overflowX === 'visible' && o.overflowY === 'visible') continue;
                const c = a.getBoundingClientRect();
                if (r.left < c.left - 0.5 || r.right > c.right + 0.5 || r.top < c.top - 0.5 || r.bottom > c.bottom + 0.5) out.push(`${name} clipped by .${a.className || a.tagName}: button ${JSON.stringify(r)} vs clip ${JSON.stringify(c)}`);
            }
        }
        return out;
    });
    for (const b of bad) problems.push(`${when}: ${b}`);
}

// WCAG contrast ratio of two opaque computed colours (`rgb(r, g, b)`).
function rgbRatio(a, b) {
    const lum = (c) => c.match(/[\d.]+/g).slice(0, 3).map(Number).map((v) => v / 255).map((v) => (v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4)).reduce((acc, v, i) => acc + v * [0.2126, 0.7152, 0.0722][i], 0);
    const [hi, lo] = [lum(a), lum(b)].sort((x, y) => y - x);
    return (hi + 0.05) / (lo + 0.05);
}

// Tabs (a real keyboard, so :focus-visible applies) onto the close button of `toast`, then asserts its ring: a solid
// >= 2px ring in the --primary-text token colour that is not clipped, and >= 3:1 against the toast's own fill
// (WCAG 1.4.11; the global --primary ring was 2.94:1 on the error toast).
async function checkToastCloseFocus(page, problems, toast, kind, shot) {
    const sel = `.toast--${kind} .toast-close`;
    await page.evaluate(() => { globalThis.document.activeElement?.blur(); });
    let m = null;
    for (let i = 0; i < MAX_TABS && !m; i++) {
        await page.keyboard.press('Tab');
        m = await page.evaluate(measureActiveInPage, { sel, track: false });
    }
    if (!m) { problems.push(`toast--${kind} close button never received keyboard focus in ${MAX_TABS} Tab presses`); return; }
    const fill = await toast.evaluate((el) => globalThis.getComputedStyle(el).backgroundColor);
    const ratio = rgbRatio(m.outlineColor, fill);
    console.log(`       focus toast--${kind} close: outline ${m.outline}; ring ${m.outlineColor} on ${fill} = ${ratio.toFixed(2)}:1 (needs 3:1)`);
    assertFocusRing(m, await ringColour(page), false, problems);
    if (ratio < 3) problems.push(`toast--${kind} close focus ring ${m.outlineColor} on ${fill} is ${ratio.toFixed(2)}:1, needs 3:1`);
    await shot(`toast-${kind}-close-focused`);
}

// Every .alert-danger user must be an alert for assistive technology and actually visible: exactly one matching
// `.alert-danger` element with role=alert that is visible with a non-empty box. Contrast is measured on the paint.
async function expectAlertDanger(alert, problems, label, shot, shotName) {
    try { await alert.waitFor({ state: 'visible', timeout: 15_000 }); } catch { problems.push(`${label} is not visible`); return; }
    if (await alert.getAttribute('role') !== 'alert') problems.push(`${label} has no role=alert`);
    if (!(await alert.getAttribute('class'))?.split(' ').includes('alert-danger')) problems.push(`${label} is not an .alert-danger`);
    const box = await alert.boundingBox();
    if (!box || box.width < 1 || box.height < 1) problems.push(`${label} has an empty box: ${JSON.stringify(box)}`);
    await expectContrast(alert, problems, `${label} text`);
    if (shotName) await alert.screenshot({ path: join(outDir, `${shotName}.png`) });
}

// A toast is an alert (role=alert does the announcing; its container is aria-live=off) and stays exposed to
// assistive technology: it is not inside an aria-hidden subtree.
async function expectToast(page, problems, text, kind) {
    const toast = page.getByRole('alert').filter({ hasText: text });
    await toast.waitFor({ timeout: 10_000 });
    if (!(await toast.getAttribute('class'))?.includes(`toast--${kind}`)) problems.push(`toast "${text}" is not a ${kind} toast`);
    if (await toast.evaluate((el) => !!el.closest('[aria-hidden=true]'))) problems.push(`toast "${text}" is inside an aria-hidden subtree`);
    return toast;
}

// ---- Scenarios -------------------------------------------------------------
// `expect` is text that must be visible (`alsoExpect`: a second one, waited for too); the shot is written to smoke/screenshots/<name>.png.
// Toasts slide in; wait until each box stops moving (and is inside the viewport) before a screenshot.
async function settleToasts(...toasts) {
    const vp = (toasts[0].page()).viewportSize();
    for (const t of toasts) {
        let prev = await t.boundingBox();
        for (let i = 0; i < 50; i++) {
            await t.page().waitForTimeout(100);
            const next = await t.boundingBox();
            const still = prev && next && ['x', 'y', 'width', 'height'].every((k) => Math.abs(prev[k] - next[k]) < 0.5);
            prev = next;
            if (still && next.x >= 0 && next.x + next.width <= vp.width) break;
        }
    }
}

const scenarios = [
    { name: 'home', path: '/', expectUrl: /\/parties$/, expect: 'Ada' },
    // The sidebar's API status follows the health probe (UI-013); offline needs two failed probes.
    { name: 'api-status-online', path: '/parties', expect: 'API online', alsoExpect: 'Ada' },
    { name: 'api-status-offline', path: '/parties', expect: 'API offline', alsoExpect: 'Ada', apiDown: true },
    { name: 'home-narrow', path: '/', expectUrl: /\/parties$/, expect: 'Ada', viewport: { width: 390, height: 800 } },
    // End product: the confirmation states the credit rule (pro-rata credit applied to the next bill made, any excess kept as account credit).
    { name: 'end-product-confirm', path: '/my-products', expect: 'Fibre 500',
        routes: {
            '/api/me/products': [{ id: 'prod-1', status: 'active', creationDate: '2026-12-01T09:00:00Z', productOffering: { id: 'off-1' } }],
            '/api/offerings': [apiRoutes['/api/offerings/off-1']],
        },
        async check(page, problems, requests, shot) {
            await page.getByRole('button', { name: 'End product Fibre 500' }).click();
            const dialog = page.getByRole('alertdialog').or(page.getByRole('dialog'));
            await dialog.first().waitFor({ timeout: 5_000 });
            const text = plainSpaces(await dialog.first().innerText());
            for (const part of ['credit for the unused days of the billing period already started', 'The credit is applied when your next bill is made', 'contact support', 'the rest stays on your account as credit and offsets your future bills']) {
                if (!text.includes(part)) problems.push(`end-product confirmation lacks "${part}"`);
            }
            await shot('end-product-confirm-open');
        } },
    // Notifications and points: newest first with the delivery state, and the points balance.
    { name: 'my-notifications', path: '/my-notifications', expect: 'Your order ORD-1001 is completed.', alsoExpect: '1,250 points',
        routes: {
            '/api/me/notifications': { notifications: [
                { id: 'm2', messageType: 'email', state: 'completed', subject: 'Order completed', content: 'Your order ORD-1001 is completed.', sendTime: '2027-01-02T10:00:00Z', createdDate: '2027-01-02T09:59:00Z' },
                { id: 'm1', messageType: 'email', state: 'failed', subject: 'Order received', content: 'We received your order ORD-1001.', createdDate: '2027-01-01T09:00:00Z' },
            ] },
            '/api/me/loyalty': { account: { id: 'a1', status: 'active', balance: { amount: 1250, unit: 'point' }, lastUpdate: '2027-01-02T10:00:00Z' } },
        },
        async check(page, problems) {
            const rows = await page.getByTestId('notification').allInnerTexts();
            if (rows.length !== 2 || !rows[0].includes('Order completed') || !rows[0].includes('Sent') || !rows[1].toLowerCase().includes('not delivered')) {
                problems.push(`notifications are not newest first with their state: ${JSON.stringify(rows)}`);
            }
        } },
    { name: 'my-notifications-empty', path: '/my-notifications', expect: 'You have no notifications yet.', alsoExpect: '0 points' },
    { name: 'my-notifications-narrow', path: '/my-notifications', expect: 'Your order ORD-1001 is completed.', viewport: { width: 390, height: 800 },
        routes: {
            '/api/me/notifications': { notifications: [
                { id: 'm2', messageType: 'email', state: 'completed', subject: 'Order completed', content: 'Your order ORD-1001 is completed.', createdDate: '2027-01-02T09:59:00Z' },
            ] },
        } },
    { name: 'catalog-list', path: '/catalog/catalogs', expect: 'Broadband Catalog',
        check: (page, problems, requests, shot) => checkInputFocus(page, problems, shot, 'catalog-list-search') },
    { name: 'party-detail', path: '/parties/p-1', expect: 'ada@example.com',
        check: (page, problems) => checkDetailOutline(page, problems, ['Basic Information', 'Contact Mediums', 'Identifications', 'Related Parties', 'External References', 'Tax Exemptions', 'Attachments']) },
    { name: 'party-detail-narrow', path: '/parties/p-1', expect: 'ada@example.com', viewport: { width: 390, height: 800 },
        check: (page, problems) => checkDetailOutline(page, problems, ['Contact Mediums']) },
    { name: 'customer-detail', path: '/customers/c-1', expect: 'Main account',
        check: (page, problems) => checkDetailOutline(page, problems, ['Basic Information', 'Credit Profile', 'Customer Accounts', 'Interactions']) },
    { name: 'customer-detail-narrow', path: '/customers/c-1', expect: 'Main account', viewport: { width: 390, height: 800 },
        check: (page, problems) => checkDetailOutline(page, problems, ['Customer Accounts']) },
    { name: 'catalog-detail', path: '/catalog/catalogs/cat-1', expect: 'Fixed broadband offerings',
        check: (page, problems) => checkDetailOutline(page, problems, ['Overview', 'Quick Stats']) },
    { name: 'catalog-detail-narrow', path: '/catalog/catalogs/cat-1', expect: 'Fixed broadband offerings', viewport: { width: 390, height: 800 },
        check: (page, problems) => checkDetailOutline(page, problems, ['Overview']) },
    { name: 'party-form-new', path: '/parties/new', expect: 'Personal Information',
        async check(page, problems, requests, shot) {
            await checkFormFields(page, problems);
            await checkInputFocus(page, problems, shot, 'party-form-new');
        } },
    { name: 'party-form-new-narrow', path: '/parties/new', expect: 'Personal Information', viewport: { width: 390, height: 800 },
        async check(page, problems, requests, shot) {
            await checkFormFields(page, problems);
            await checkInputFocus(page, problems, shot, 'party-form-new-narrow');
        } },
    {
        // Edit form with stored values: date, checkbox, select and text controls all show a keyboard focus ring.
        name: 'party-form-edit', path: '/parties/p-1/edit', expect: 'Save Changes',
        async check(page, problems, requests, shot) {
            const seen = await checkInputFocus(page, problems, shot, 'party-form-edit');
            const types = new Set([...seen.values()].map((m) => m.type));
            for (const t of ['text', 'date']) if (!types.has(t)) problems.push(`party edit form: no ${t} control reached by Tab`);
        },
    },
    {
        // First form a new customer sees. The Phone field (type=tel) is styled like the other fields and every
        // control shows the focus ring.
        name: 'complete-profile', path: '/complete-profile', expect: 'Complete your profile',
        async check(page, problems, requests, shot) { await checkCompleteProfile(page, problems, shot, 'complete-profile'); },
    },
    {
        name: 'complete-profile-narrow', path: '/complete-profile', expect: 'Complete your profile', viewport: { width: 390, height: 800 },
        async check(page, problems, requests, shot) { await checkCompleteProfile(page, problems, shot, 'complete-profile-narrow'); },
    },
    {
        // A stored attachment's url is read-only and its hint is linked to it; a new attachment without a
        // url shows an alert linked to the field.
        name: 'party-form-attachments-narrow', path: '/parties/p-3/edit', expect: 'Save Changes', viewport: { width: 390, height: 800 },
        async check(page, problems, requests, shot) {
            const url = page.getByLabel('URL', { exact: true });
            const hint = page.locator('.field-hint');
            if (await url.getAttribute('aria-describedby') !== await hint.getAttribute('id')) problems.push('stored url is not described by its hint');
            await page.getByRole('button', { name: /Add Attachment/i }).click();
            await page.getByRole('button', { name: 'Save Changes' }).click();
            const alert = page.getByRole('alert');
            await alert.waitFor({ timeout: 5_000 });
            const invalid = page.getByLabel('URL *');
            if (await invalid.getAttribute('aria-describedby') !== await alert.getAttribute('id')) problems.push('new url is not described by its error');
            if (await invalid.getAttribute('aria-invalid') !== 'true') problems.push('new url is not aria-invalid');
            await shot('party-form-attachments-error');
            await checkFormFields(page, problems);
        },
    },
    { name: 'customer-onboard', path: '/customers/new', expect: 'Customer Details',
        async check(page, problems, requests, shot) {
            // Add one row of each repeatable section so their inputs are checked too.
            for (const name of ['Add Consent', 'Add Account', 'Add Party']) await page.getByRole('button', { name }).click();
            await checkFormFields(page, problems);
            await checkInputFocus(page, problems, shot, 'customer-onboard');
        } },
    // Catalog edit forms (text, select, textarea, date controls): every control shows the ring, unclipped.
    { name: 'catalog-form-new', path: '/catalog/catalogs/new', expect: 'Lifecycle Status',
        async check(page, problems, requests, shot) {
            await checkFormFields(page, problems);
            // Direct visit: .back-link--spaced (PageHeader.css) must apply (1rem bottom margin, inline-flex).
            const back = await page.locator('a.back-link--spaced').evaluate((el) => {
                const cs = globalThis.getComputedStyle(el);
                return { margin: cs.marginBottom, display: cs.display, root: parseFloat(globalThis.getComputedStyle(globalThis.document.documentElement).fontSize) };
            });
            if (back.display !== 'inline-flex' || parseFloat(back.margin) !== back.root) {
                problems.push(`back-link--spaced not applied on direct visit: margin-bottom ${back.margin}, display ${back.display}`);
            }
            console.log(`  back-link--spaced computed: margin-bottom ${back.margin}, display ${back.display}`);
            await checkInputFocus(page, problems, shot, 'catalog-form-new');
        } },
    { name: 'catalog-form-new-narrow', path: '/catalog/catalogs/new', expect: 'Lifecycle Status', viewport: { width: 390, height: 800 },
        async check(page, problems, requests, shot) {
            await checkFormFields(page, problems);
            await checkInputFocus(page, problems, shot, 'catalog-form-new-narrow');
        } },
    { name: 'specification-form-new', path: '/catalog/specifications/new', expect: 'Lifecycle Status',
        check: (page, problems, requests, shot) => checkInputFocus(page, problems, shot, 'specification-form-new') },
    { name: 'offering-form-new', path: '/catalog/offerings/new', expect: 'Lifecycle Status', routes: { '/api/specifications': [] },
        check: (page, problems, requests, shot) => checkInputFocus(page, problems, shot, 'offering-form-new') },
    {
        // Category picker (CategoryPicker.css .form-control / .input-group input): open it, then Tab through it.
        name: 'category-picker', path: '/catalog/catalogs/cat-1/edit', expect: 'Lifecycle Status',
        routes: { '/api/categories': pickerCategories },
        async check(page, problems, requests, shot) {
            await page.getByRole('button', { name: /Link Category/ }).click();
            const search = page.getByPlaceholder('Search categories...');
            await search.waitFor();
            const vp = page.viewportSize();
            // The search box must fit the viewport (at 390px it once sat at x=83 and 464px wide, off the right edge).
            const box = await search.boundingBox();
            if (!box || box.x < 0 || box.x + box.width > vp.width + 0.5) problems.push(`category picker search (${JSON.stringify(box)}) does not fit the ${vp.width}px viewport`);
            await checkPickerRowsFit(page, problems);
            await page.locator('.picker-dropdown').scrollIntoViewIfNeeded();
            await page.locator('.picker-item', { hasText: LONG_CATEGORY }).scrollIntoViewIfNeeded();
            await page.locator('.picker-dropdown').evaluate((el) => el.scrollIntoView({ block: 'center' }));
            await shot(`${vp.width <= 640 ? 'category-picker-narrow' : 'category-picker'}-rows`);
            await page.keyboard.press('Shift+Tab'); // from the autofocused search box back to the start of the tab order
            const seen = await checkInputFocus(page, problems, shot, vp.width <= 640 ? 'category-picker-narrow' : 'category-picker');
            if (![...seen.values()].some((m) => m.key === 'Search categories...' || m.type === 'text')) problems.push('category picker search did not receive keyboard focus');
        },
    },
    { name: 'order-status', path: '/order/status/saga-1', expect: 'Saga ID: saga-1',
        // Progress is announced in a polite live region and each step carries text, not only colour.
        async check(page, problems) {
            const region = page.getByTestId('step-live-region');
            if (await region.getAttribute('aria-live') !== 'polite') problems.push('live region is not aria-live=polite');
            const text = await region.textContent();
            if (text !== 'Payment step in progress.') problems.push(`live region text: ${text}`);
            if (!(await page.getByText('Inventory: completed').count())) problems.push('step text missing');
        },
    },
    {
        name: 'order-status-timed-out', path: '/order/status/saga-timed-out', expect: 'Order timed out',
        // TIMED_OUT is terminal: danger badge, failed step, alert, a way back to the cart, no polling.
        async check(page, problems, requests, shot) {
            const badge = await page.getByText('TIMED_OUT', { exact: true }).getAttribute('class');
            if (!badge?.includes('badge-danger')) problems.push(`TIMED_OUT badge is not danger: ${badge}`);
            if (await page.getByTestId('step-payment').getAttribute('data-status') !== 'failed') problems.push('payment step is not failed');
            const alert = page.getByRole('alert');
            await expectAlertDanger(alert, problems, 'order status terminal alert', shot);
            const text = (await alert.textContent()) ?? '';
            if (!/could not confirm your order in time/i.test(text)) problems.push(`alert copy unexpected: ${text}`);
            if (/cancel/i.test(text)) problems.push(`alert must not say cancelled: ${text}`);
            if (await alert.getByRole('link', { name: 'Modify Cart' }).getAttribute('href') !== '/order/cart') problems.push('Modify Cart link missing');
            // pending sagas poll every SAGA_POLL_INTERVAL_MS (api.ts): wait past it and expect no further status request
            const polls = () => requests.filter((r) => r.endsWith('/saga-timed-out')).length;
            const before = polls();
            await page.waitForTimeout(SAGA_POLL_INTERVAL_MS + 500);
            if (polls() !== before) problems.push(`status polled again after TIMED_OUT (${polls() - before} request(s))`);
        },
    },
    {
        // A failing cart load: ErrorState (alert) with Retry and a way to Check Availability.
        name: 'cart-error', path: '/order/cart', expect: 'Could not load cart',
        storage: { cartId: 'cart-err' }, failing: ['/api/cart/cart-err'],
        async check(page, problems) {
            if (!(await page.getByRole('alert').textContent())?.includes('Could not load cart')) problems.push('cart error is not an alert');
            if (!(await page.getByRole('button', { name: 'Retry' }).isVisible())) problems.push('Retry button missing');
            if (await page.locator('.state-error').getByRole('link', { name: 'Check Availability' }).getAttribute('href') !== '/order/qualify') problems.push('Check Availability link missing');
        },
    },
    {
        // A failing saga-status load: ErrorState with Retry and a link back to the cart.
        name: 'order-status-error', path: '/order/status/saga-err', expect: 'Could not load order status',
        failing: ['/api/orders/saga/saga-err'],
        async check(page, problems) {
            if (!(await page.getByRole('button', { name: 'Retry' }).isVisible())) problems.push('Retry button missing');
            if (await page.locator('.state-error').getByRole('link', { name: 'Back to Cart' }).getAttribute('href') !== '/order/cart') problems.push('Back to Cart link missing');
        },
    },
    {
        // A list that is still loading: in a real browser the DataTable wrapper is a named, busy group.
        // The accessibility tree (Playwright ariaSnapshot) exposes `group "customers list"` containing the
        // "Loading customers..." status; aria-busy is checked on the element. No screen reader is run here.
        name: 'customers-list-loading-group', path: '/customers', expect: 'Loading customers...',
        stall: ['/api/customers'],
        async check(page, problems) {
            const group = page.getByRole('group', { name: 'customers list' });
            if ((await group.count()) !== 1) { problems.push('no role=group named "customers list" while loading'); return; }
            if (await group.getAttribute('aria-busy') !== 'true') problems.push('loading wrapper is not aria-busy=true');
            const tree = await group.ariaSnapshot();
            if (!/- group "customers list"/.test(tree) || !tree.includes('Loading customers...')) problems.push(`unexpected accessibility tree for the loading wrapper: ${tree}`);
            if (await page.getByRole('region', { name: 'customers table' }).count()) problems.push('table region shown while loading');
        },
    },
    {
        // A 401 on a detail page with auth enabled (stubbed Auth0): "Please sign in again" plus a Sign in button
        // that starts loginWithRedirect; the stubbed /authorize navigation proves returnTo is the current
        // path+search+hash (recorded from the SDK's login transaction, `a0.spajs.txs.<clientId>`, as it is written).
        // The API client's own 401 redirect is held off by a future-dated cooldown in sessionStorage.
        name: 'party-detail-unauthorized', path: '/parties/p-1?tab=x#top', expect: 'Please sign in again',
        unauthorized: ['/api/parties/p-1'],
        sessionStorage: { 'auth.401-login-redirect-at': String(Date.now() + 86_400_000) },
        async check(page, problems, requests, shot, login) {
            const alert = page.getByRole('alert');
            if (!/Please sign in again to view party\./.test((await alert.textContent()) ?? '')) problems.push('401 copy missing "Please sign in again to view party."');
            await shot('party-detail-unauthorized-state');
            await page.getByRole('button', { name: 'Sign in' }).click();
            try { await page.waitForURL(/\/authorize/, { timeout: 15_000 }); } catch { problems.push(`Sign in did not navigate to /authorize (at ${page.url()})`); return; }
            if (login.authorize.length !== 1) problems.push(`expected one /authorize navigation, saw ${login.authorize.length}`);
            const state = login.authorize[0]?.searchParams.get('state');
            if (!state) problems.push('/authorize has no state');
            const txn = login.transactions.at(-1);
            if (!txn) { problems.push('no stored login transaction'); return; }
            if (txn.state !== state) problems.push('stored transaction state does not match the /authorize state');
            const returnTo = txn.appState?.returnTo;
            if (returnTo !== '/parties/p-1?tab=x#top') problems.push(`returnTo is ${returnTo}, expected /parties/p-1?tab=x#top`);
            await page.screenshot({ path: join(outDir, 'party-detail-unauthorized-authorize.png') });
        },
    },
    {
        // A failing list load: friendly text (no raw Axios message), Retry, and Retry refetches the list.
        name: 'customers-list-error', path: '/customers', expect: 'Could not load customers',
        failing: ['/api/customers'],
        async check(page, problems) {
            const alert = page.getByRole('alert');
            const text = (await alert.textContent()) ?? '';
            if (/status code|Request failed|AxiosError/.test(text)) problems.push(`list error leaks the technical message: ${text}`);
            const retry = page.getByRole('button', { name: 'Retry' });
            if (!(await retry.isVisible())) { problems.push('Retry button missing on the list error'); return; }
            // The route handler fills `requests` asynchronously: wait for the refetch instead of counting right after the click.
            const refetched = page.waitForRequest((r) => new URL(r.url()).pathname === '/api/customers', { timeout: 15_000 });
            await retry.click();
            try { await refetched; } catch { problems.push('Retry did not refetch the list'); }
            // Keyboard focus must stay inside the list (the Retry button unmounts while it reloads).
            try { await page.waitForFunction(() => globalThis.document.activeElement?.closest('[data-list-anchor]') != null, null, { timeout: 5_000 }); } catch { problems.push('focus left the list after Retry'); }
            // The list reloads (and may retry) before it errors again: wait for the error with its Retry button
            // (however many attempts that takes) so the screenshot shows it, and fail if it never comes back.
            try {
                await page.getByRole('alert').waitFor({ timeout: 30_000 });
                await page.getByRole('button', { name: 'Retry' }).waitFor({ timeout: 30_000 });
            } catch { problems.push('list error did not come back after Retry'); return; }
            // ... and keyboard focus moves onto that new Retry button instead of resting on the wrapper.
            try { await page.waitForFunction(() => globalThis.document.activeElement?.textContent === 'Retry', null, { timeout: 5_000 }); } catch { problems.push('focus did not move to the new Retry button'); }
        },
    },
    { name: 'customers-list', path: '/customers', expect: 'Zed Communications',
        async check(page, problems, requests, shot) {
            await checkCustomersTable(page, problems, { narrow: false });
            await checkInputFocus(page, problems, shot, 'customers-list-search');
        } },
    {
        // Checkout: the test cards are one labelled group, the test-mode notice is visible, the
        // order summary lists the cart.
        name: 'checkout', path: '/order/checkout', expect: 'Order Summary', storage: { cartId: 'cart-1' },
        sessionStorage: { 'qualifiedService:cart-1': JSON.stringify({ lines: { 'off-1': { address: { street: 'Main St', number: '10', city: 'Tallinn', zip: '10001' }, service: 'Fibre 500' } } }) },
        check: (page, problems, requests, shot) => checkCheckout(page, problems, shot, 'checkout'),
    },
    {
        // Mixed cart: each line shows the address it was qualified for, never one address for both.
        name: 'checkout-mixed', path: '/order/checkout', expect: 'Order Summary', storage: { cartId: 'cart-1' },
        sessionStorage: { 'qualifiedService:cart-1': JSON.stringify({ lines: { 'off-1': { address: { street: 'Main St', number: '10', city: 'Tallinn', zip: '10001' }, service: 'Fibre 500' }, 'off-2': { address: { street: 'Side Rd', number: '2', city: 'Tartu', zip: '50050' }, service: 'Static IP' } } }) },
        check: (page, problems, requests, shot) => checkCheckout(page, problems, shot, 'checkout-mixed', 'mixed'),
    },
    {
        // Malformed snapshot (not JSON): the block is hidden and the rest of checkout is untouched.
        name: 'checkout-malformed', path: '/order/checkout', expect: 'Order Summary', storage: { cartId: 'cart-1' },
        sessionStorage: { 'qualifiedService:cart-1': '{oops' },
        check: (page, problems, requests, shot) => checkCheckout(page, problems, shot, 'checkout-malformed', 'none'),
    },
    {
        // No snapshot at all (e.g. a cart from another session): same layout, no block.
        name: 'checkout-no-snapshot', path: '/order/checkout', expect: 'Order Summary', storage: { cartId: 'cart-1' },
        check: (page, problems, requests, shot) => checkCheckout(page, problems, shot, 'checkout-no-snapshot', 'none'),
    },
    {
        // Fibre 500 added for two addresses: no address for it, a quiet hint says why.
        name: 'checkout-ambiguous', path: '/order/checkout', expect: 'Order Summary', storage: { cartId: 'cart-1' },
        sessionStorage: { 'qualifiedService:cart-1': JSON.stringify({ lines: { 'off-1': { address: { street: 'Main St', number: '10', city: 'Tallinn', zip: '10001' }, service: 'Fibre 500', ambiguous: true } } }) },
        check: (page, problems, requests, shot) => checkCheckout(page, problems, shot, 'checkout-ambiguous', 'ambiguous'),
    },
    {
        name: 'checkout-narrow', path: '/order/checkout', expect: 'Order Summary', storage: { cartId: 'cart-1' },
        sessionStorage: { 'qualifiedService:cart-1': JSON.stringify({ lines: { 'off-1': { address: { street: 'Main St', number: '10', city: 'Tallinn', zip: '10001' }, service: 'Fibre 500' } } }) },
        viewport: { width: 390, height: 800 },
        check: (page, problems, requests, shot) => checkCheckout(page, problems, shot, 'checkout-narrow'),
    },
    { name: 'offering-detail', path: '/catalog/offerings/off-1', expect: 'Fibre to the home',
        check: async (page, problems) => {
            if (!plainSpaces((await page.locator('main').textContent()) ?? '').includes('€49.95 / month')) problems.push('offering price is not formatted money');
        } },
    { name: 'offering-detail-narrow', path: '/catalog/offerings/off-1', expect: 'Fibre to the home', viewport: { width: 390, height: 800 } },
    {
        // Populated detail pages (DetailSection): every section holds data, so the count badges, the credit profile,
        // consents, segments and the interaction timeline are on screen, and Log Interaction opens its dialog.
        name: 'customer-detail-populated', path: '/customers/c-1', expect: 'Main account', alsoExpect: 'Customer called about billing',
        routes: {
            '/api/customers/c-1': {
                ...customers[0],
                accounts: [{ id: 'a-1', name: 'Main account', accountStatus: 'active', accountType: 'Billing' }],
                creditProfiles: [{ id: 'cr-1', creditScore: 742, creditRiskScore: 12 }],
                privacyConsents: [
                    { id: 'pc-1', consentType: 'Marketing emails', status: 'given' },
                    { id: 'pc-2', consentType: 'Profiling', status: 'revoked' },
                ],
                marketSegments: [{ id: 'ms-1', name: 'Enterprise', category: 'Business' }],
                customerInteractions: [
                    { id: 'in-1', customerId: 'c-1', interactionDate: '2026-02-03T09:30:00Z', channel: 'Phone', type: 'Inquiry', description: 'Customer called about billing', agentId: 'agent-7' },
                ],
            },
        },
        async check(page, problems, requests, shot) {
            await checkDetailOutline(page, problems, ['Basic Information', 'Credit Profile', 'Customer Accounts', 'Privacy Consents', 'Market Segments', 'Interactions']);
            const text = plainSpaces((await page.locator('main').textContent()) ?? '');
            for (const want of ['742', 'Marketing emails', 'Enterprise (Business)', 'by agent-7']) if (!text.includes(want)) problems.push(`populated customer page does not show "${want}"`);
            for (const empty of ['No credit profile', 'No privacy consents', 'No market segments', 'No interactions logged']) if (text.includes(empty)) problems.push(`populated customer page still shows "${empty}"`);
            await page.getByRole('button', { name: /Log Interaction/ }).click();
            await page.getByRole('dialog', { name: 'Log Interaction' }).waitFor({ timeout: 5_000 });
            await shot('customer-detail-populated-log-interaction');
            await page.keyboard.press('Escape');
        },
    },
    {
        name: 'category-detail', path: '/catalog/categories/cg-2', expect: 'FTTH plans', alsoExpect: 'Parent Category',
        routes: { '/api/categories': categoryTree, '/api/categories/cg-2': categoryTree[1] },
        check: (page, problems) => checkDetailOutline(page, problems, ['Overview', 'Quick Stats', 'Parent Category']),
    },
    {
        name: 'specification-detail', path: '/catalog/specifications/spec-1', expect: 'Fibre Access Spec', alsoExpect: 'Download speed',
        routes: {
            '/api/specifications/spec-1': {
                id: 'spec-1', name: 'Fibre Access Spec', description: 'FTTH access', productNumber: 'SPEC-1', lifecycleStatus: 'Active', isBundle: false,
                validFor: { startDateTime: '2026-01-01T00:00:00Z' }, lastUpdate: '2026-01-15T10:00:00Z',
                characteristics: { speed: { name: 'Download speed', description: 'Mbit/s', valueType: 'number', configurable: true, validValues: ['100', '500', '1000'] } },
            },
        },
        async check(page, problems) {
            await checkDetailOutline(page, problems, ['Overview', 'Characteristics']);
            const badge = plainSpaces((await page.locator('section', { has: page.getByRole('heading', { name: 'Characteristics' }) }).locator('.detail-section__header .badge').textContent()) ?? '');
            if (badge !== '1 items') problems.push(`characteristics count badge reads "${badge}"`);
        },
    },
    {
        // One category and one attachment: the count badges must not read "1 Items".
        name: 'offering-detail-populated', path: '/catalog/offerings/off-1', expect: 'Fibre to the home', alsoExpect: 'Attachments',
        routes: {
            '/api/offerings/off-1': {
                ...apiRoutes['/api/offerings/off-1'],
                categories: [{ id: 'cg-1', name: 'Broadband', lifecycleStatus: 'Active', isRoot: true, validFor: {}, lastUpdate: '' }],
                attachments: [{ id: 'att-1', name: 'Datasheet', url: 'https://example.com/sheet.pdf', type: 'Document' }],
            },
        },
        async check(page, problems) {
            await checkDetailOutline(page, problems, ['Overview', 'Pricing', 'Categories', 'Attachments']);
            const text = plainSpaces((await page.locator('main').textContent()) ?? '');
            if (/1 (Items|Prices)/.test(text)) problems.push('a count badge still reads "1 Items" or "1 Prices"');
        },
    },
    {
        // Inline pricing: tax 0, so no net or tax lines; the total is the plain sum.
        name: 'cart-no-tax', path: '/order/cart', expect: 'Fibre 500', storage: { cartId: 'cart-nt' },
        routes: { '/api/cart/cart-nt': cartReply('cart-nt', 'Active', noTaxTotals) },
        async check(page, problems, requests, shot) {
            const text = plainSpaces((await page.locator('main').textContent()) ?? '');
            if (!text.includes('€79.90')) problems.push('no-tax cart lacks the €79.90 total');
            if (/Tax|Net\b/.test(text)) problems.push('no-tax cart still shows a net or tax line');
            if (/one-time|install fee/i.test(text)) problems.push('a cart without a fee shows a fee line');
            if (!(await page.getByRole('button', { name: 'Proceed to Checkout' }).isEnabled())) problems.push('checkout is disabled for a priced cart');
            await shot('cart-no-tax-check');
        },
    },
    {
        // Install fee: its own block next to the monthly total (labelled per month), the item line carries its fee,
        // and nothing claims the fee was charged.
        name: 'cart-onetime-fee', path: '/order/cart', expect: 'Fiber Internet 500 Installed', storage: { cartId: 'cart-fee' },
        routes: { '/api/cart/cart-fee': feeCartReply('cart-fee') },
        async check(page, problems, requests, shot) {
            const text = plainSpaces((await page.locator('main').textContent()) ?? '');
            for (const want of ['Total per month', '€95.88', '€60.00', '€50.00', '€10.00', 'one-time install fee', 'charged with first bill']) if (!text.includes(want)) problems.push(`fee cart lacks ${want}`);
            if (!/one-time install fee, incl\. 20% VAT/.test(await page.getByTestId('item-onetime').textContent())) problems.push('the fee line lacks its own VAT rate');
            if (await page.getByTestId('item-onetime').count() !== 1) problems.push('only the item with a fee shows a fee line');
            await shot('cart-onetime-fee-check');
        },
    },
    {
        name: 'checkout-onetime-fee', path: '/order/checkout', expect: 'Order Summary', alsoExpect: 'Fiber Internet 500 Installed', storage: { cartId: 'cart-fee' },
        routes: { '/api/cart/cart-fee': feeCartReply('cart-fee') },
        async check(page, problems, requests, shot) {
            const text = plainSpaces((await page.locator('.checkout-summary').textContent()) ?? '');
            for (const want of ['Total per month', '€95.88', '€60.00', 'charged with first bill']) if (!text.includes(want)) problems.push(`fee checkout lacks ${want}`);
            await shot('checkout-onetime-fee-check');
        },
    },
    ...[
        // A declined payment asks for the payment details; an unusable cart total (no payment sent) must not.
        ['order-status-payment-failed', 'saga-pay-failed', 'PAYMENT_FAILED', 'Your payment could not be completed', /check your payment details/i, true],
        ['order-status-payment-not-attempted', 'saga-pay-none', 'PAYMENT_NOT_ATTEMPTED', 'We could not process your order', /payment details/i, false],
    ].map(([name, id, failureReason, title, pattern, wantMatch]) => ({
        name, path: `/order/status/${id}`, expect: title,
        routes: { [`/api/orders/saga/${id}`]: { id, cartId: 'cart-1', status: 'FAILED', currentStep: 'PAYMENT', failureReason } },
        async check(page, problems, requests, shot) {
            const alert = page.getByRole('alert');
            await expectAlertDanger(alert, problems, 'order status terminal alert', shot);
            const text = (await alert.textContent()) ?? '';
            if (pattern.test(text) !== wantMatch) problems.push(`payment text unexpected for ${failureReason}: ${text}`);
            if (!/nothing was charged/i.test(text)) problems.push(`alert must say nothing was charged: ${text}`);
        },
    })),
    {
        // A checkout whose credit check was referred: the BFF still answers 202 {sagaId, PENDING}, the page moves to
        // the order status, and the saga then reads HELD with the referral reasons. The customer sees that the order
        // is under review and why (BUREAU_UNAVAILABLE in plain words), not a failure and not the raw code.
        name: 'checkout-referred-under-review', path: '/order/checkout', expect: 'Order Summary', storage: { cartId: 'cart-1' },
        routes: { 'POST /api/orders/checkout': { sagaId: 'saga-held', status: 'PENDING', cartId: 'cart-1' } },
        statuses: { 'POST /api/orders/checkout': 202 },
        sequence: { '/api/orders/saga/saga-held': [heldSaga('saga-held', 'ord-held', ['BUREAU_UNAVAILABLE'], 'PENDING'), heldSaga('saga-held', 'ord-held', ['BUREAU_UNAVAILABLE'])] },
        async check(page, problems, requests, shot) {
            await page.getByRole('button', { name: 'Use this card' }).click();
            await page.getByRole('button', { name: 'Place Order' }).click();
            await page.waitForURL(/\/order\/status\/saga-held$/, { timeout: 5_000 });
            await checkUnderReview(page, problems, shot, 'checkout-referred-under-review');
        },
    },
    {
        // The held-for-credit-review screen itself (a customer who returns to the status link later): a warning
        // badge, role=status notice with the plain-words reason, the order id, and no failure alert.
        name: 'order-status-held-bureau-unavailable', path: '/order/status/saga-held', expect: 'Your order is under review',
        routes: { '/api/orders/saga/saga-held': heldSaga('saga-held', 'ord-held', ['BUREAU_UNAVAILABLE']) },
        async check(page, problems, requests, shot) {
            await checkUnderReview(page, problems, shot, 'order-status-held-bureau-unavailable');
        },
    },
    {
        // Reasons in favour of the customer (tenure) are not listed and a code this UI does not know is never shown raw.
        name: 'order-status-held-reasons', path: '/order/status/saga-held2', expect: 'Your order is under review',
        routes: { '/api/orders/saga/saga-held2': heldSaga('saga-held2', 'ord-held2', ['TENURE_12M', 'ARREARS', 'SOME_NEW_CODE']) },
        async check(page, problems, requests, shot) {
            const notice = page.getByRole('status').filter({ hasText: 'Your order is under review' });
            const text = (await notice.textContent()) ?? '';
            if (!/There is an outstanding balance on your account/.test(text)) problems.push(`ARREARS reason missing: ${text}`);
            if (!/A rule of our credit policy applies to this order/.test(text)) problems.push(`unknown code not generalised: ${text}`);
            if (/TENURE|SOME_NEW_CODE|ARREARS/.test(text)) problems.push(`notice leaks a raw reason code: ${text}`);
            await shot('order-status-held-reasons');
        },
    },
    ...[
        // A PAYMENT_FAILED saga also carries the provider's decline code (declineReason, the shape the BFF returns for a
        // real decline in compose): the page says why, in neutral words, never the code or anything internal.
        ['AmountAboveThreshold', 'Your payment could not be completed', /above what we can take as a single payment/],
        ['BillingAccountNotFound', 'We could not find a billing account', /Contact support to set up billing/],
        ['BillingAccountNotActive', 'Your billing account is not active', /not take payment from your billing account/],
        ['PaymentMethodDeclined', 'Your payment method was declined', /Try another payment method/],
        ['SagaVoided', 'Your order had already been cancelled', /cancelled before the payment was processed/],
    ].map(([declineReason, title, pattern]) => ({
        name: `order-status-declined-${declineReason}`, path: `/order/status/saga-${declineReason}`, expect: title,
        routes: { [`/api/orders/saga/saga-${declineReason}`]: { id: `saga-${declineReason}`, cartId: 'cart-1', status: 'FAILED', currentStep: 'PAYMENT', failureReason: 'PAYMENT_FAILED', declineReason } },
        async check(page, problems, requests, shot) {
            const alert = page.getByRole('alert');
            await expectAlertDanger(alert, problems, 'order status terminal alert', shot);
            const text = (await alert.textContent()) ?? '';
            if (!pattern.test(text)) problems.push(`decline text unexpected for ${declineReason}: ${text}`);
            if (!/nothing was charged/i.test(text)) problems.push(`alert must say nothing was charged: ${text}`);
            if (text.includes(declineReason) || /1000|threshold|PAYMENT_FAILED/i.test(text)) problems.push(`alert leaks internal detail for ${declineReason}: ${text}`);
        },
    })),
    {
        // The completed saga redirects to the confirmation, which shows what was ordered from the productOrder.
        name: 'order-onetime-fee', path: '/order/status/saga-fee', expect: 'Order Confirmed!', alsoExpect: 'Fiber Internet 500 Installed',
        routes: {
            '/api/orders/saga/saga-fee': { id: 'saga-fee', cartId: 'cart-fee', status: 'COMPLETED', currentStep: 'ORDER_CREATION', orderId: 'ord-fee' },
            // The confirmation reads the order, never the cart (which the real service leaves Active after the order,
            // and which expires after 24h): no /api/cart/cart-fee mock, so a cart read would fail the run as unmocked.
            '/api/me/orders/ord-fee': orderReply('ord-fee', feeCartReply('cart-fee')),
        },
        async check(page, problems, requests, shot) {
            const text = plainSpaces((await page.getByTestId('order-summary').textContent()) ?? '');
            for (const want of ['Total per month', '€95.88', '€60.00', 'charged with first bill']) if (!text.includes(want)) problems.push(`order summary lacks ${want}`);
            await shot('order-onetime-fee-check');
            // A reload (or a later visit) keeps the summary: it comes from the order, not from history state or the cart.
            await page.reload();
            await page.getByTestId('order-summary').waitFor({ timeout: 15_000 });
            const again = plainSpaces((await page.getByTestId('order-summary').textContent()) ?? '');
            if (!again.includes('€60.00')) problems.push('order summary lost the fee after a reload');
            await shot('order-onetime-fee-reloaded');
        },
    },
    {
        // The order read is held open (stall = a delay that never ends): the confirmation shows the order ID at once
        // and the role=status live region says the summary is loading; no summary, no unavailable note.
        name: 'order-confirmation-loading', path: '/order/confirmation/ord-slow', expect: 'Order Confirmed!',
        stall: ['/api/me/orders/ord-slow'],
        async check(page, problems, requests, shot) {
            // The page has other role=status regions (the sidebar's API status): pick this page's by test id and role.
            const status = page.getByTestId('order-summary-status');
            if (await status.getAttribute('role') !== 'status') { problems.push('the order summary note is not a role=status live region'); return; }
            await status.filter({ hasText: 'Loading your order summary…' }).waitFor({ timeout: 5_000 });
            if (!(await status.isVisible())) problems.push('the loading live region is not visible');
            if (await page.getByTestId('order-summary').count()) problems.push('a summary is shown while the order is loading');
            if (await page.getByText(/not available/i).count()) problems.push('the unavailable note is shown while loading');
            if (await status.getAttribute('aria-live') !== null) problems.push('the role=status paragraph repeats aria-live');
            await shot('order-confirmation-loading-check');
        },
    },
    {
        // The order read fails (500, after the query's retries): the same live region now says the summary is not
        // available, while the order ID stays on screen.
        name: 'order-confirmation-summary-unavailable', path: '/order/confirmation/ord-gone', expect: 'Order Confirmed!',
        alsoExpect: 'The order summary is not available right now.', failing: ['/api/me/orders/ord-gone'],
        async check(page, problems, requests, shot) {
            // The page has other role=status regions (the sidebar's API status): pick this page's by test id and role.
            const status = page.getByTestId('order-summary-status');
            if (await status.getAttribute('role') !== 'status') { problems.push('the order summary note is not a role=status live region'); return; }
            const text = plainSpaces((await status.textContent()) ?? '');
            if (text !== 'The order summary is not available right now. Your order is placed; keep the order ID above.') problems.push(`unexpected live region text: ${text}`);
            if (!(await status.isVisible())) problems.push('the unavailable live region is not visible');
            if (await page.getByTestId('order-summary').count()) problems.push('a summary is shown although the order read failed');
            if (!(await page.getByText('ord-gone').first().isVisible())) problems.push('the order ID is not shown');
            await expectContrast(status, problems, 'order-summary unavailable note');
            await shot('order-confirmation-summary-unavailable-check');
        },
    },
    {
        // No fee: the same confirmation with no fee line at all.
        name: 'order-no-fee', path: '/order/status/saga-nofee', expect: 'Order Confirmed!', alsoExpect: 'Fibre 500',
        routes: {
            '/api/orders/saga/saga-nofee': { id: 'saga-nofee', cartId: 'cart-1', status: 'COMPLETED', currentStep: 'ORDER_CREATION', orderId: 'ord-nofee' },
            '/api/me/orders/ord-nofee': orderReply('ord-nofee', cartReply('cart-1', 'Active', pricedTotals)),
        },
        async check(page, problems, requests, shot) {
            const text = plainSpaces((await page.getByTestId('order-summary').textContent()) ?? '');
            if (!text.includes('Total per month') || !text.includes('€95.88')) problems.push('order summary lacks the monthly total');
            if (/one-time|install fee/i.test(text)) problems.push('a fee line is shown for an order without a fee');
            await shot('order-no-fee-check');
        },
    },
    {
        // Pricing has not answered: a pricing notice replaces the amounts, checkout is disabled, and the poll
        // (evt.cart.session.priced does not reach the browser) clears it once the cart is priced.
        name: 'cart-pricing', path: '/order/cart', expect: 'Pricing your cart', storage: { cartId: 'cart-p' },
        sequence: { '/api/cart/cart-p': [cartReply('cart-p', 'Pricing', pricingTotals), cartReply('cart-p', 'Pricing', pricingTotals), cartReply('cart-p', 'Active', pricedTotals)] },
        async check(page, problems, requests, shot) {
            if (!(await page.getByRole('button', { name: 'Proceed to Checkout' }).isDisabled())) problems.push('checkout is enabled while the cart is Pricing');
            if ((await page.getByRole('button', { name: 'Proceed to Checkout' }).getAttribute('aria-describedby')) !== 'cart-pricing-notice') problems.push('Proceed to Checkout is not linked to the pricing notice');
            if (await page.getByText(/^Total/).count()) problems.push('a total is shown while the cart is Pricing');
            if ((await page.locator('main').textContent() ?? '').includes('€0.00')) problems.push('a zero amount is shown while the cart is Pricing');
            await shot('cart-pricing-wait');
            await page.getByText('€95.88').waitFor({ timeout: 15_000 });
            if (await page.getByText('Pricing your cart').count()) problems.push('the pricing notice did not clear once priced');
            if (!(await page.getByRole('button', { name: 'Proceed to Checkout' }).isEnabled())) problems.push('checkout stays disabled after pricing');
            const text = plainSpaces((await page.locator('main').textContent()) ?? '');
            for (const want of ['€79.90', '€15.98', 'Tax (20%)']) if (!text.includes(want)) problems.push(`priced cart lacks ${want}`);
            await shot('cart-priced-after-pricing');
        },
    },
    {
        // Pricing never answers: the poll gives up after CART_PRICING_TIMEOUT_MS (30s), the notice says it is
        // taking longer than expected and offers Retry, which polls again. Real time: the smoke waits it out.
        name: 'cart-pricing-timeout', path: '/order/cart', expect: 'Pricing your cart', storage: { cartId: 'cart-t' },
        routes: { '/api/cart/cart-t': cartReply('cart-t', 'Pricing', pricingTotals) },
        async check(page, problems, requests, shot) {
            await page.getByText('taking longer than expected').waitFor({ timeout: 45_000 });
            const retry = page.getByRole('button', { name: 'Retry' });
            if (!(await retry.isVisible())) problems.push('no Retry after the Pricing poll timed out');
            if (!(await page.getByRole('button', { name: 'Proceed to Checkout' }).isDisabled())) problems.push('checkout is enabled after the Pricing timeout');
            const before = requests.filter((r) => r.includes('/api/cart/cart-t')).length;
            await page.waitForTimeout(3 * 2000 + 500);
            if (requests.filter((r) => r.includes('/api/cart/cart-t')).length !== before) problems.push('the cart is still polled after the Pricing timeout');
            await shot('cart-pricing-timeout-state');
            await retry.click();
            await page.waitForTimeout(500);
            if (requests.filter((r) => r.includes('/api/cart/cart-t')).length <= before) problems.push('Retry did not refetch the cart');
        },
    },
    {
        name: 'checkout-pricing', path: '/order/checkout', expect: 'Pricing your cart', storage: { cartId: 'cart-p' },
        routes: { '/api/cart/cart-p': cartReply('cart-p', 'Pricing', pricingTotals) },
        async check(page, problems, requests, shot) {
            if (!(await page.getByRole('button', { name: 'Place Order' }).isDisabled())) problems.push('Place Order is enabled while the cart is Pricing');
            if ((await page.getByRole('button', { name: 'Place Order' }).getAttribute('aria-describedby')) !== 'cart-pricing-notice') problems.push('Place Order is not linked to the pricing notice');
            await shot('checkout-pricing-wait');
        },
    },
    { name: 'cart', path: '/order/cart', expect: 'Fibre 500', storage: { cartId: 'cart-1' }, check: checkCart },
    { name: 'cart-narrow', path: '/order/cart', expect: 'Fibre 500', storage: { cartId: 'cart-1' },
        viewport: { width: 390, height: 800 }, check: checkCart },
    {
        // The installation step of the confirmation: the free slots of the area, grouped by day (UTC), one is
        // chosen and booked, and the card turns into the booked appointment. The request carries the area and
        // the chosen slot, nothing else.
        name: 'installation-book', path: '/order/confirmation/ord-inst', expect: 'Order Confirmed!', alsoExpect: 'Schedule your installation',
        routes: {
            '/api/me/orders/ord-inst': orderReply('ord-inst', cartReply('cart-1', 'Active', pricedTotals)),
            'POST /api/me/orders/ord-inst/appointment/slots': { slots: installSlots },
            'POST /api/me/orders/ord-inst/appointment': { appointment: { id: 'ap-1', status: 'confirmed', ...installSlots[1] } },
        },
        async check(page, problems, requests, shot) {
            await page.getByLabel('City').fill('Tallinn');
            await page.getByLabel('Postcode').fill('10111');
            await page.getByRole('button', { name: 'Show free slots' }).click();
            await page.getByTestId('installation-slots').waitFor({ timeout: 5_000 });
            const days = await page.locator('.installation__day').evaluateAll((els) => els.map((e) => e.getAttribute('aria-label')));
            if (days.join('|') !== 'Monday 28 December|Tuesday 29 December') problems.push(`unexpected slot days: ${days}`);
            if (!(await page.getByRole('button', { name: 'Book selected slot' }).isDisabled())) problems.push('booking is enabled before a slot is chosen');
            await shot('installation-free-slots');
            await page.getByLabel('10:00-12:00 UTC').check();
            await shot('installation-slot-chosen');
            const booking = page.waitForRequest((r) => r.method() === 'POST' && r.url().endsWith('/ord-inst/appointment'));
            await page.getByRole('button', { name: 'Book selected slot' }).click();
            const body = JSON.parse((await booking).postData() ?? '{}');
            if (JSON.stringify(body) !== JSON.stringify({ ...installSlots[1], city: 'Tallinn', postcode: '10111' })) problems.push(`unexpected booking body: ${JSON.stringify(body)}`);
            await page.getByTestId('installation-booked').waitFor({ timeout: 5_000 });
            const text = plainSpaces((await page.getByTestId('installation-booked').textContent()) ?? '');
            if (!text.includes('Monday 28 December, 10:00-12:00 UTC')) problems.push(`the booked card lacks the slot: ${text}`);
            await expectContrast(page.getByTestId('installation-booked').locator('p').first(), problems, 'installation booked text');
            await shot('installation-booked-after-booking');
        },
    },
    {
        // A reload of the confirmation shows the appointment the order already has, not the form.
        name: 'installation-already-booked', path: '/order/confirmation/ord-inst', expect: 'Installation booked',
        routes: {
            '/api/me/orders/ord-inst': orderReply('ord-inst', cartReply('cart-1', 'Active', pricedTotals)),
            '/api/me/orders/ord-inst/appointment': { appointment: { id: 'ap-1', status: 'confirmed', ...installSlots[1] } },
        },
        async check(page, problems, requests, shot) {
            if (await page.getByRole('button', { name: 'Show free slots' }).count()) problems.push('the form is shown for an order that has an appointment');
            await shot('installation-already-booked-check');
        },
    },
    {
        // The customer moves a booked appointment: "Change time" opens the picker, a free slot is chosen and
        // sent to .../appointment/reschedule (the slot only), and the card shows the new time.
        name: 'installation-reschedule', path: '/order/confirmation/ord-inst', expect: 'Installation booked',
        routes: {
            '/api/me/orders/ord-inst': orderReply('ord-inst', cartReply('cart-1', 'Active', pricedTotals)),
            '/api/me/orders/ord-inst/appointment': { appointment: { id: 'ap-1', status: 'confirmed', ...installSlots[0] } },
            'POST /api/me/orders/ord-inst/appointment/slots': { slots: installSlots },
            'POST /api/me/orders/ord-inst/appointment/reschedule': { appointment: { id: 'ap-1', status: 'confirmed', ...installSlots[1] } },
        },
        async check(page, problems, requests, shot) {
            await page.getByRole('button', { name: 'Change time' }).click();
            await page.getByTestId('installation-reschedule').waitFor({ timeout: 5_000 });
            await page.getByRole('button', { name: 'Show free slots' }).click();
            await page.getByTestId('installation-slots').waitFor({ timeout: 5_000 });
            await page.getByLabel('10:00-12:00 UTC').check();
            await shot('installation-reschedule-chosen');
            const moving = page.waitForRequest((r) => r.method() === 'POST' && r.url().endsWith('/ord-inst/appointment/reschedule'));
            await page.getByRole('button', { name: 'Move to selected slot' }).click();
            const body = JSON.parse((await moving).postData() ?? '{}');
            if (JSON.stringify(body) !== JSON.stringify(installSlots[1])) problems.push(`unexpected reschedule body: ${JSON.stringify(body)}`);
            await page.getByTestId('installation-booked').waitFor({ timeout: 5_000 });
            const text = plainSpaces((await page.getByTestId('installation-booked').textContent()) ?? '');
            if (!text.includes('Monday 28 December, 10:00-12:00 UTC')) problems.push(`the card lacks the new slot: ${text}`);
            await shot('installation-rescheduled');
        },
    },
    {
        // The customer cancels a booked appointment after confirming: the booking form is offered again.
        name: 'installation-cancel', path: '/order/confirmation/ord-inst', expect: 'Installation booked',
        routes: {
            '/api/me/orders/ord-inst': orderReply('ord-inst', cartReply('cart-1', 'Active', pricedTotals)),
            '/api/me/orders/ord-inst/appointment': { appointment: { id: 'ap-1', status: 'confirmed', ...installSlots[0] } },
            'POST /api/me/orders/ord-inst/appointment/cancel': { appointment: { id: 'ap-1', status: 'cancelled', ...installSlots[0] } },
        },
        async check(page, problems, requests, shot) {
            await page.getByRole('button', { name: 'Cancel appointment' }).click();
            await shot('installation-cancel-confirm');
            const cancelling = page.waitForRequest((r) => r.method() === 'POST' && r.url().endsWith('/ord-inst/appointment/cancel'));
            await page.getByRole('button', { name: 'Yes, cancel the appointment' }).click();
            await cancelling;
            await page.getByTestId('installation-step').waitFor({ timeout: 5_000 });
            await shot('installation-cancelled');
        },
    },
    {
        // Another customer took the slot first: the BFF answers 409, the step says so, drops the choice and
        // shows what is free now.
        name: 'installation-slot-taken', path: '/order/confirmation/ord-inst', expect: 'Order Confirmed!', alsoExpect: 'Schedule your installation',
        routes: {
            '/api/me/orders/ord-inst': orderReply('ord-inst', cartReply('cart-1', 'Active', pricedTotals)),
            'POST /api/me/orders/ord-inst/appointment/slots': { slots: installSlots },
        },
        conflicts: { 'POST /api/me/orders/ord-inst/appointment': 'That time slot is no longer available. Choose another.' },
        async check(page, problems, requests, shot) {
            await page.getByRole('button', { name: 'Show free slots' }).click();
            await page.getByTestId('installation-slots').waitFor({ timeout: 5_000 });
            await page.getByLabel('08:00-10:00 UTC').first().check();
            await page.getByRole('button', { name: 'Book selected slot' }).click();
            const alert = page.getByRole('alert').filter({ hasText: 'no longer available' });
            await alert.waitFor({ timeout: 5_000 });
            await expectContrast(alert, problems, 'installation conflict alert');
            if (await page.getByRole('radio', { checked: true }).count()) problems.push('the taken slot is still chosen');
            await shot('installation-slot-taken-check');
        },
    },
    {
        // The appointment service is not reachable (the BFF answers 502): the confirmation stays usable and
        // says scheduling is not available.
        name: 'installation-unavailable', path: '/order/confirmation/ord-inst', expect: 'Order Confirmed!', alsoExpect: 'Installation scheduling is not available right now.',
        routes: { '/api/me/orders/ord-inst': orderReply('ord-inst', cartReply('cart-1', 'Active', pricedTotals)) },
        failing: ['/api/me/orders/ord-inst/appointment'],
        async check(page, problems, requests, shot) {
            if (await page.getByRole('button', { name: 'Show free slots' }).count()) problems.push('the form is shown although scheduling is unavailable');
            await shot('installation-unavailable-check');
        },
    },
    {
        // The cancel section of a placed order (real-bff-order-cancel-followups): the hint is apart from the
        // button (no error shown), the dialog says what cancelling does, "Keep order" sends nothing, and
        // confirming sends exactly one POST .../cancel.
        name: 'order-cancel', path: '/order/confirmation/ord-cancel', expect: 'Order Confirmed!', alsoExpect: 'Cancel this order',
        routes: {
            '/api/me/orders/ord-cancel': orderReply('ord-cancel', cartReply('cart-1', 'Active', pricedTotals)),
            'POST /api/me/orders/ord-cancel/cancel': { id: 'ord-cancel', state: 'cancelled' },
        },
        async check(page, problems, requests, shot) {
            const section = page.getByTestId('cancel-order');
            const gap = await section.evaluate((el) => {
                const hint = el.querySelector('.field-hint').getBoundingClientRect();
                const button = el.querySelector('button').getBoundingClientRect();
                return button.top - hint.bottom;
            });
            if (gap < 8) problems.push(`the cancel hint is ${gap}px above the button, expected at least 8px`);
            await section.scrollIntoViewIfNeeded();
            await shot('order-cancel-section');
            const open = page.getByRole('button', { name: 'Cancel order' });
            await open.click();
            const dialog = page.getByRole('dialog');
            await dialog.waitFor({ timeout: 5_000 });
            const text = plainSpaces((await dialog.textContent()) ?? '');
            if (!/The payment taken at checkout for this order is refunded in full to the payment method it was taken from/.test(text)) problems.push(`the dialog lacks the refund sentence: ${text}`);
            await shot('order-cancel-dialog');
            await dialog.getByRole('button', { name: 'Keep order' }).click();
            await dialog.waitFor({ state: 'detached', timeout: 5_000 });
            if (requests.some((r) => r.startsWith('POST ') && r.endsWith('/cancel'))) problems.push('Keep order still sent a cancel');
            await open.click();
            const cancelling = page.waitForRequest((r) => r.method() === 'POST' && r.url().endsWith('/ord-cancel/cancel'));
            await page.getByRole('dialog').getByRole('button', { name: 'Cancel order' }).click();
            await cancelling;
        },
    },
    {
        // A refusal (409) shows the server's reason above the button, with the hint and the button still apart.
        name: 'order-cancel-refused', path: '/order/confirmation/ord-cancel', expect: 'Order Confirmed!', alsoExpect: 'Cancel this order',
        routes: { '/api/me/orders/ord-cancel': orderReply('ord-cancel', cartReply('cart-1', 'Active', pricedTotals)) },
        conflicts: { 'POST /api/me/orders/ord-cancel/cancel': 'This order can no longer be cancelled.' },
        async check(page, problems, requests, shot) {
            await page.getByRole('button', { name: 'Cancel order' }).click();
            await page.getByRole('dialog').getByRole('button', { name: 'Cancel order' }).click();
            const alert = page.getByTestId('cancel-order-error');
            await alert.waitFor({ timeout: 5_000 });
            await alert.scrollIntoViewIfNeeded();
            await expectContrast(alert, problems, 'cancel refusal alert');
            await shot('order-cancel-refused');
        },
    },
    {
        // An order the customer could not cancel anyway (held for credit review) offers no cancel button.
        name: 'order-cancel-not-offered', path: '/order/confirmation/ord-held', expect: 'Order Confirmed!',
        routes: { '/api/me/orders/ord-held': { ...orderReply('ord-held', cartReply('cart-1', 'Active', pricedTotals)), state: 'held' } },
        async check(page, problems, requests, shot) {
            await page.getByTestId('order-summary').waitFor({ timeout: 5_000 });
            if (await page.getByTestId('cancel-order').count()) problems.push('a held order offers the cancel section');
            await shot('order-cancel-not-offered');
        },
    },
    { name: 'confirmation', path: '/order/confirmation/ORD-1001', expect: 'Order Confirmed!', check: checkConfirmation },
    { name: 'confirmation-narrow', path: '/order/confirmation/ORD-1001', expect: 'Order Confirmed!',
        viewport: { width: 390, height: 800 }, check: checkConfirmation },
    {
        name: 'qualify-offers', path: '/order/qualify', expect: 'Street', routes: qualifyRoutes, check: checkQualifyOffers,
    },
    {
        name: 'qualify-offers-narrow', path: '/order/qualify', expect: 'Street', routes: qualifyRoutes,
        viewport: { width: 390, height: 800 }, check: checkQualifyOffers,
    },
    { name: 'customers-list-narrow', path: '/customers', expect: 'Zed Communications', viewport: { width: 390, height: 800 },
        async check(page, problems, requests, shot) {
            await checkCustomersTable(page, problems, { narrow: true });
            await checkInputFocus(page, problems, shot, 'customers-list-search-narrow');
        } },
    {
        // ConfirmDialog (replaces window.confirm): a labelled modal dialog with focus inside, Escape and
        // Cancel close it without deleting, and focus returns to the row's Delete button.
        name: 'confirm-dialog', path: '/customers', expect: 'Zed Communications',
        async check(page, problems, requests, shot) {
            const del = page.getByTitle('Delete').first();
            await del.click();
            const dialog = page.getByRole('dialog', { name: 'Delete customer' });
            await dialog.waitFor({ timeout: 5_000 });
            if (!(await dialog.textContent())?.includes('Zed Communications')) problems.push('dialog does not name the customer');
            if (!(await dialog.evaluate((el) => el.contains(globalThis.document.activeElement)))) problems.push('focus did not move into the dialog');
            // Destructive confirmation: initial focus on the least destructive action (WAI-ARIA APG alertdialog).
            if (!(await dialog.getByRole('button', { name: 'Cancel' }).evaluate((el) => el === globalThis.document.activeElement))) problems.push('initial focus is not on Cancel');
            // Tab never leaves the dialog (focus trap).
            for (let i = 0; i < 5; i++) {
                await page.keyboard.press('Tab');
                if (!(await dialog.evaluate((el) => el.contains(globalThis.document.activeElement)))) { problems.push('Tab moved focus out of the dialog'); break; }
            }
            await shot('confirm-dialog-open');
            await page.keyboard.press('Escape');
            await expectDialogClosedFocusOn(page, problems, dialog, del, 'Escape', 'dialog');
            // Enter pressed immediately after opening a danger dialog (a stray key from the click that opened it)
            // must not delete: focus is on Cancel, so Enter cancels.
            await del.click();
            await dialog.waitFor({ timeout: 5_000 });
            if (!(await dialog.getByRole('button', { name: 'Cancel' }).evaluate((el) => el === globalThis.document.activeElement))) problems.push('focus is not on Cancel right after opening the danger dialog (before Enter)');
            await page.keyboard.press('Enter');
            await expectDialogClosedFocusOn(page, problems, dialog, del, 'Enter', 'danger dialog');
            if (requests.some((r) => r.startsWith('DELETE '))) problems.push('Enter right after opening a danger dialog sent DELETE');
            await del.click();
            await dialog.getByRole('button', { name: 'Cancel' }).click();
            await expectDialogClosedFocusOn(page, problems, dialog, del, 'Cancel', 'dialog');
            if (requests.some((r) => r.startsWith('DELETE '))) problems.push('a cancelled confirmation still sent DELETE');
        },
    },
    {
        // The other delete confirms share ConfirmDialog: catalog list (row icon button), category tree and customer detail.
        name: 'confirm-catalog-delete', path: '/catalog/catalogs', expect: 'Broadband Catalog',
        deletes: ['/api/catalogs/cat-1'],
        check: (page, problems, requests, shot) => checkConfirmFlow(page, problems, requests, shot, {
            open: () => page.getByRole('row', { name: /Broadband Catalog/ }).getByTitle('Delete'),
            title: 'Delete catalog', mention: 'Broadband Catalog', deletePath: '/api/catalogs/cat-1', shotName: 'confirm-catalog-delete-open',
        }),
    },
    {
        name: 'confirm-category-delete', path: '/catalog/categories', expect: 'Broadband',
        routes: { '/api/categories': categoryTree }, deletes: ['/api/categories/cg-3'],
        check: (page, problems, requests, shot) => checkConfirmFlow(page, problems, requests, shot, {
            open: () => page.locator('.category-item').filter({ hasText: 'Mobile' }).getByRole('button', { name: 'Delete category' }),
            title: 'Delete category', mention: 'delete this category', deletePath: '/api/categories/cg-3', shotName: 'confirm-category-delete-open',
        }),
    },
    {
        // Offering and specification lists: the same row Delete button; the dialog message names the item.
        name: 'confirm-offering-delete', path: '/catalog/offerings', expect: 'Fibre 500',
        routes: { '/api/offerings': [apiRoutes['/api/offerings/off-1']] }, deletes: ['/api/offerings/off-1'],
        check: (page, problems, requests, shot) => checkConfirmFlow(page, problems, requests, shot, {
            open: () => page.getByRole('row', { name: /Fibre 500/ }).getByTitle('Delete'),
            title: 'Delete offering', mention: 'delete offering "Fibre 500"', deletePath: '/api/offerings/off-1', shotName: 'confirm-offering-delete-open',
        }),
    },
    {
        name: 'confirm-specification-delete', path: '/catalog/specifications', expect: 'Fibre Access Spec',
        routes: { '/api/specifications': [{ id: 'spec-1', name: 'Fibre Access Spec', description: 'FTTH access', lifecycleStatus: 'Active', isBundle: false, lastUpdate: '2026-01-15T10:00:00Z', validFor: { startDateTime: '2026-01-01T00:00:00Z' } }] },
        deletes: ['/api/specifications/spec-1'],
        check: (page, problems, requests, shot) => checkConfirmFlow(page, problems, requests, shot, {
            open: () => page.getByRole('row', { name: /Fibre Access Spec/ }).getByTitle('Delete'),
            title: 'Delete specification', mention: 'delete specification "Fibre Access Spec"', deletePath: '/api/specifications/spec-1', shotName: 'confirm-specification-delete-open',
        }),
    },
    {
        name: 'confirm-customer-detail-delete', path: '/customers/c-1', expect: 'Main account',
        deletes: ['/api/customers/c-1'],
        check: (page, problems, requests, shot) => checkConfirmFlow(page, problems, requests, shot, {
            open: () => page.getByRole('button', { name: 'Delete', exact: true }),
            title: 'Delete customer', mention: 'Zed Communications', deletePath: '/api/customers/c-1', shotName: 'confirm-customer-detail-delete-open',
        }),
    },
    {
        // Checkout failure: the refused order shows an error toast (role=alert) and the page stays on checkout.
        name: 'checkout-error-toast', path: '/order/checkout', expect: 'Order Summary', storage: { cartId: 'cart-1' },
        failing: ['/api/orders/checkout'],
        async check(page, problems, requests, shot) {
            await page.getByRole('button', { name: 'Use this card' }).click();
            await page.getByRole('button', { name: 'Place Order' }).click();
            const toast = await expectToast(page, problems, /complete checkout|forced failure/i, 'error');
            await settleToasts(toast);
            if (!/\/order\/checkout$/.test(page.url())) problems.push(`left the checkout page: ${page.url()}`);
            await shot('checkout-error-toast');
        },
    },
    {
        // LogInteractionModal: a dialog whose save failure is shown inside it (role=alert), not only logged.
        name: 'log-interaction-error', path: '/customers/c-1', expect: 'Zed Communications',
        failing: ['/api/customers/c-1/interactions'],
        async check(page, problems, requests, shot) {
            const opener = page.getByRole('button', { name: /Log Interaction/ });
            await opener.click();
            const dialog = page.getByRole('dialog', { name: 'Log Interaction' });
            await dialog.waitFor({ timeout: 5_000 });
            await dialog.getByLabel('Description').fill('Customer called about billing');
            await dialog.getByRole('button', { name: 'Log Interaction' }).click();
            const alert = dialog.getByRole('alert');
            await alert.waitFor({ timeout: 5_000 });
            if (!(await alert.textContent())?.includes('smoke: forced failure')) problems.push(`error text: ${await alert.textContent()}`);
            if (!(await dialog.count())) problems.push('dialog closed after a failed save');
            await shot('log-interaction-error-open');
            await page.keyboard.press('Escape');
            await expectDialogClosedFocusOn(page, problems, dialog, opener, 'Escape', 'log-interaction dialog', 'Log Interaction button');
        },
    },
    {
        // Party delete from the list: confirm, then the status poll (DeletionPending x2, then Deleted)
        // clears the spinner, toasts, and refreshes the list. A second confirm dialog opened while the poll
        // runs must still show the incoming toast, and polling stops once the party is Deleted.
        name: 'party-delete-list', path: '/parties', expect: 'Ada',
        deletes: ['/api/parties/p-1'],
        afterDelete: {
            '/api/parties/p-1': [{ ...party, status: 'DeletionPending' }, { ...party, status: 'DeletionPending' }, { ...party, status: 'Deleted' }],
            // the delete mutation refreshes the list once (still listed, now pending), the finished poll again
            '/api/parties': [[{ ...party, status: 'DeletionPending' }, org], [org]],
        },
        async check(page, problems, requests, shot) {
            const row = page.getByRole('row', { name: /Ada/ });
            await row.getByTitle('Delete').click();
            const dialog = page.getByRole('dialog', { name: 'Delete party' });
            await dialog.waitFor({ timeout: 5_000 });
            await dialog.getByRole('button', { name: 'Delete', exact: true }).click();
            await page.getByText('Deletion initiated...').waitFor({ timeout: 5_000 });
            if (!(await row.getByTitle('Delete').isDisabled())) problems.push('row Delete is not disabled while the deletion is pending');
            await shot('party-delete-list-pending');
            // Open the next row's confirm dialog while the poll is still running.
            await page.getByRole('row', { name: /Analytical Engines/ }).getByTitle('Delete').click();
            const second = page.getByRole('dialog', { name: 'Delete party' });
            await second.waitFor({ timeout: 5_000 });
            const toast = page.getByText('Party deleted successfully');
            await toast.waitFor({ timeout: 10_000 });
            if (!(await toast.isVisible())) problems.push('success toast is not visible');
            if (!(await second.isVisible())) problems.push('the second confirm dialog was closed by the poll');
            // Radix makes the page inert while a dialog is open, so the toast cannot be clicked, but it must
            // stay readable: fully inside the viewport and not hidden behind the dialog.
            // The toast slides in, so wait until its box stops moving before measuring it.
            let tb = await toast.boundingBox();
            for (let i = 0; i < 40; i++) {
                await page.waitForTimeout(100);
                const next = await toast.boundingBox();
                const still = tb && next && ['x', 'y', 'width', 'height'].every((k) => Math.abs(tb[k] - next[k]) < 0.5);
                tb = next;
                if (still) break;
            }
            const db = await second.boundingBox();
            const vp = page.viewportSize();
            if (!tb || !db) problems.push('toast or dialog has no box');
            else {
                if (tb.x < 0 || tb.y < 0 || tb.x + tb.width > vp.width || tb.y + tb.height > vp.height) problems.push('the toast is outside the viewport');
                if (tb.x < db.x + db.width && db.x < tb.x + tb.width && tb.y < db.y + db.height && db.y < tb.y + tb.height) problems.push('the toast overlaps the confirm dialog');
            }
            await shot('party-delete-list-toast-over-dialog');
            await second.getByRole('button', { name: 'Cancel' }).click();
            if (await page.getByText('Ada').count()) problems.push('the deleted party is still listed');
            // requests also holds the DELETE itself under the same path, so count the GETs only
            const polls = () => requests.filter((r) => r === '/api/parties/p-1').length - requests.filter((r) => r === 'DELETE /api/parties/p-1').length;
            if (polls() !== 3) problems.push(`expected 3 status checks, saw ${polls()}`);
            await page.waitForTimeout(DELETION_POLL_INTERVAL_MS * 2 + 300);
            if (polls() !== 3) problems.push(`status polled again after Deleted (${polls() - 3} request(s))`);
            await shot('party-delete-list-done');
        },
    },
    {
        // Party delete from the detail page: the same poll, ending with navigation back to the list.
        name: 'party-delete-detail', path: '/parties/p-1', expect: 'ada@example.com',
        deletes: ['/api/parties/p-1'],
        afterDelete: {
            '/api/parties/p-1': [{ ...party, status: 'DeletionPending' }, { ...party, status: 'Deleted' }],
            '/api/parties': [[org]],
        },
        expectUrl: /\/parties$/,
        async check(page, problems, requests, shot) {
            const button = page.getByRole('button', { name: 'Delete', exact: true });
            await button.click();
            await page.getByRole('dialog', { name: 'Delete party' }).getByRole('button', { name: 'Delete', exact: true }).click();
            await page.getByText('Deletion initiated...').waitFor({ timeout: 5_000 });
            if (!(await button.isDisabled())) problems.push('Delete button is not disabled while the deletion is pending');
            await shot('party-delete-detail-pending');
            await page.getByText('Party deleted successfully').waitFor({ timeout: 10_000 });
            await page.getByText('Analytical Engines Ltd').first().waitFor({ timeout: 5_000 });
            await shot('party-delete-detail-done');
        },
    },
    {
        // The poll outlives the page: leave the detail page mid-poll, the outcome toast still arrives.
        name: 'party-delete-detail-leave', path: '/parties/p-1', expect: 'ada@example.com',
        deletes: ['/api/parties/p-1'],
        afterDelete: {
            '/api/parties/p-1': [{ ...party, status: 'DeletionPending' }, { ...party, status: 'DeletionPending' }, { ...party, status: 'Deleted' }],
            '/api/parties': [[org]],
        },
        async check(page, problems, requests, shot) {
            await page.getByRole('button', { name: 'Delete', exact: true }).click();
            await page.getByRole('dialog', { name: 'Delete party' }).getByRole('button', { name: 'Delete', exact: true }).click();
            await page.getByText('Deletion initiated...').waitFor({ timeout: 5_000 });
            await page.getByRole('link', { name: 'Parties' }).first().click();
            await page.getByText('Analytical Engines Ltd').first().waitFor({ timeout: 5_000 });
            const toast = page.getByText('Party deleted successfully');
            await toast.waitFor({ timeout: 10_000 });
            if (!(await toast.isVisible())) problems.push('success toast is not visible after leaving the page');
            await shot('party-delete-detail-leave-toast');
        },
    },
    {
        // Category tree (ButtonLink icon-outline View/Edit, icon-outline-danger Delete; a parent's Delete is
        // disabled): the outline icon buttons are the same 32px square, the disabled one is dimmed.
        name: 'category-list', path: '/catalog/categories', expect: 'Broadband',
        routes: { '/api/categories': categoryTree },
        async check(page, problems, requests, shot) {
            const row = page.locator('.category-item').filter({ hasText: 'Mobile' });
            const view = row.getByRole('link', { name: 'View' });
            const del = row.getByRole('button', { name: 'Delete category' });
            for (const [what, el] of [['View', view], ['Delete', del]]) {
                const box = await el.boundingBox();
                if (!box || Math.round(box.width) !== 32 || Math.round(box.height) !== 32) problems.push(`${what} outline icon button is not 32x32: ${JSON.stringify(box)}`);
            }
            const parent = page.locator('.category-item').filter({ hasText: 'Broadband' }).getByRole('button', { name: 'Remove sub-categories first' });
            if (!(await parent.isDisabled())) problems.push('Delete of a category with children is not disabled');
            // Every action of every row is fully visible, also for a nested (indented) row: 3 per row, 3 rows once expanded.
            await expectRowActionsUnclipped(page, problems, 'category-list');
            await page.getByRole('button', { name: 'Expand Broadband' }).click();
            await page.locator('.category-item').filter({ hasText: 'Fibre' }).waitFor({ timeout: 5_000 });
            if (await page.locator('.category-item .category-actions > *').count() !== 9) problems.push('expected 9 row actions with the tree expanded');
            await expectRowActionsUnclipped(page, problems, 'category-list expanded');
            await shot('category-list-tree');
        },
    },
    {
        // CategoryEditPage back control (Button variant=link) on a loaded category.
        name: 'category-edit', path: '/catalog/categories/cg-3/edit', expect: 'Mobile',
        routes: { '/api/categories': categoryTree },
        async check(page, problems) {
            const back = page.getByRole('button', { name: 'Back to Categories' });
            if (!(await back.getAttribute('class'))?.includes('btn-link')) problems.push('back control is not a link-variant button');
        },
    },
    {
        // Debug console message detail: selecting an event opens the details panel whose Copy and Close
        // are Button variant="icon" (36px squares); Close returns to the empty details state.
        name: 'debug-console-detail', path: '/debug', expect: 'tmf.party.smoke_debug_event',
        async check(page, problems, requests, shot) {
            await page.getByRole('option', { name: /smoke_debug_event/ }).click();
            const detail = page.getByRole('region', { name: 'Message details' });
            const copy = detail.getByRole('button', { name: 'Copy Payload' });
            const close = detail.getByRole('button', { name: 'Close' });
            await copy.waitFor({ timeout: 5_000 });
            for (const [what, el] of [['Copy', copy], ['Close', close]]) {
                const box = await el.boundingBox();
                if (!box || Math.round(box.width) !== 36 || Math.round(box.height) !== 36) problems.push(`${what} icon button is not 36x36: ${JSON.stringify(box)}`);
            }
            await shot('debug-console-detail-open');
            await close.click();
            if (await copy.isVisible()) problems.push('Close did not leave the message detail');
        },
    },
    {
        // CustomerEditForm: Revert (secondary, shown once the linked party was changed), the credit-profile
        // toggle (secondary "Add Profile" <-> danger "Remove Profile") and the icon-danger account remove.
        name: 'customer-edit', path: '/customers/c-1/edit', expect: 'Edit Customer',
        async check(page, problems, requests, shot) {
            const cls = async (loc) => (await loc.getAttribute('class')) ?? '';
            await page.getByRole('button', { name: 'Change Party' }).click();
            await page.getByRole('button', { name: /Analytical Engines/ }).first().click();
            const revert = page.getByRole('button', { name: 'Revert' });
            await revert.waitFor({ timeout: 5_000 });
            if (!(await cls(revert)).includes('btn-secondary')) problems.push(`Revert is not secondary: ${await cls(revert)}`);
            const toggle = page.getByRole('button', { name: 'Add Profile' });
            if (!(await cls(toggle)).includes('btn-secondary')) problems.push(`Add Profile is not secondary: ${await cls(toggle)}`);
            await toggle.click();
            const remove = page.getByRole('button', { name: 'Remove Profile' });
            if (!(await cls(remove)).includes('btn-danger')) problems.push(`Remove Profile is not danger: ${await cls(remove)}`);
            const account = page.getByRole('button', { name: 'Remove account 1' });
            const box = await account.boundingBox();
            if (!(await cls(account)).includes('btn-icon--danger')) problems.push(`account remove is not icon-danger: ${await cls(account)}`);
            if (!box || Math.round(box.width) !== 36) problems.push(`account remove is not 36px wide: ${JSON.stringify(box)}`);
            await shot('customer-edit-buttons');
            await revert.click();
            if (await revert.count()) problems.push('Revert did not restore the linked party');
            await remove.click();
            if (!(await page.getByRole('button', { name: 'Add Profile' }).count())) problems.push('Remove Profile did not toggle back');
        },
    },
    {
        // Debug drawer (DebugConsolePage.css, <= 1024px): opening a message with the keyboard moves focus into the
        // drawer, which draws its own :focus-visible ring inside its edge (an outer ring would be cut off at the
        // viewport). Asserted at 1000 and 390px, with a screenshot of each.
        name: 'debug-console-drawer-focus', path: '/debug', expect: 'tmf.party.smoke_debug_event', viewport: { width: 1000, height: 800 },
        async check(page, problems, requests, shot) {
            const width = page.viewportSize().width;
            await page.getByRole('option', { name: /smoke_debug_event/ }).focus();
            await page.keyboard.press('Enter');
            const drawer = page.getByRole('region', { name: 'Message details' });
            await drawer.getByRole('button', { name: 'Copy Payload' }).waitFor({ timeout: 5_000 });
            const m = await page.evaluate(measureActiveInPage, { sel: '.console-details', track: false });
            if (!m) { problems.push('focus did not move into the drawer when a message was opened with Enter'); return; }
            console.log(`       focus debug-drawer-${width} ${m.key}: outline ${m.outline}; ${m.width}x${m.height}`);
            assertFocusRing(m, await ringColour(page), false, problems);
            if (!m.outline.endsWith('+-2px')) problems.push(`drawer ring is not drawn inside its edge: ${m.outline}`);
            await shot(`debug-console-drawer-focused-${width}`);
            await page.keyboard.press('Escape');
            try { await drawer.getByRole('button', { name: 'Copy Payload' }).waitFor({ state: 'hidden', timeout: 5_000 }); } catch { problems.push('Escape did not close the drawer'); }
        },
    },
    {
        // Status colours (#fb7185 text on a red tint, #10b981 on a green one, ...) that screenshots alone cannot vouch
        // for: the three consent states are rendered and their computed colour pair is measured.
        name: 'consent-status', path: '/customers/c-1', expect: 'Privacy Consents',
        routes: {
            '/api/customers/c-1': {
                ...customers[0], accounts: [],
                privacyConsents: [
                    { id: 'pc-1', consentType: 'Marketing emails', status: 'given' },
                    { id: 'pc-2', consentType: 'Profiling', status: 'revoked' },
                    { id: 'pc-3', consentType: 'Third-party sharing', status: 'pending' },
                ],
            },
        },
        async check(page, problems, requests, shot) {
            for (const status of ['given', 'revoked', 'pending']) {
                const pill = page.locator(`.consent-status--${status}`);
                if (await pill.count() !== 1) { problems.push(`.consent-status--${status} is not rendered once`); continue; }
                await expectContrast(pill, problems, `consent-status--${status}`);
            }
            await page.locator('.consent-list').scrollIntoViewIfNeeded();
            await shot('consent-status');
        },
    },
    {
        // The Debug Console header pill while the event stream is not live (.connection-status.disconnected). The
        // socket is closed on connect, so the page never reaches `Live`.
        name: 'debug-console-disconnected', path: '/debug', expect: 'events captured', debugSocket: 'closed',
        async check(page, problems, requests, shot) {
            const pill = page.locator('.connection-status.disconnected');
            await pill.waitFor({ timeout: 10_000 });
            if (await page.locator('.connection-status.connected').count()) problems.push('the stream shows as connected');
            await expectContrast(pill.locator('span').first(), problems, 'connection-status.disconnected text');
            await expectContrast(pill, problems, 'connection-status.disconnected');
            await shot('debug-console-disconnected');
        },
    },
    {
        // The danger icon button of a party row on :hover (red tint, red glyph) and its resting state. Screenshots
        // cannot show hover on their own, so the hovered colour is measured as well as captured.
        name: 'party-row-danger-hover', path: '/parties', expect: 'Ada',
        async check(page, problems) {
            const del = page.getByRole('row', { name: /Ada/ }).getByTitle('Delete');
            const resting = await del.evaluate((el) => globalThis.getComputedStyle(el).color);
            await del.hover();
            await expectContrast(del, problems, 'icon-btn--danger:hover glyph', 3);
            const hovered = await del.evaluate((el) => globalThis.getComputedStyle(el).color);
            if (hovered === resting) problems.push(`danger hover did not change the colour (${hovered})`);
            await page.getByRole('row', { name: /Ada/ }).screenshot({ path: join(outDir, 'party-row-danger-hover.png') });
        },
    },
    {
        // Toasts on the white card: error (delete refused) then info (delete accepted), each measured for message,
        // icon and the close button at rest and on :hover.
        name: 'toast-error-info', path: '/parties', expect: 'Ada',
        failing: ['/api/parties/p-1'],
        deletes: ['/api/parties/p-2'],
        afterDelete: { '/api/parties/p-2': [{ ...org, status: 'DeletionPending' }] },
        async check(page, problems, requests, shot) {
            const confirmDelete = async (name) => {
                await page.getByRole('row', { name }).getByTitle('Delete').click();
                const dialog = page.getByRole('dialog', { name: 'Delete party' });
                await dialog.waitFor({ timeout: 5_000 });
                await dialog.getByRole('button', { name: 'Delete', exact: true }).click();
            };
            const fills = {};
            const measureToast = async (kind, shotName) => {
                const toast = page.locator(`.toast--${kind}`);
                await toast.waitFor({ timeout: 10_000 });
                // The toast paints its own opaque theme fill (not white): the dark surface, a red tint for an error.
                await expectContrast(toast, problems, `toast--${kind} text on its fill`, 4.5, { ownFill: true });
                const fill = await toast.evaluate((el) => globalThis.getComputedStyle(el).backgroundColor);
                if (fill === 'rgb(255, 255, 255)') problems.push(`toast--${kind} is a white box on the dark theme`);
                fills[kind] = fill;
                await expectContrast(toast.locator('.toast-message'), problems, `toast--${kind} message`);
                await expectContrast(toast.locator('.toast-icon'), problems, `toast--${kind} icon`, 3);
                const close = toast.locator('.toast-close');
                await expectContrast(close, problems, `toast--${kind} close`);
                const rest = await close.evaluate((el) => globalThis.getComputedStyle(el).color);
                await close.hover();
                await expectContrast(close, problems, `toast--${kind} close:hover`);
                const hover = await close.evaluate((el) => globalThis.getComputedStyle(el).color);
                if (hover === rest) problems.push(`toast--${kind} close hover did not change the colour (${hover})`);
                await shot(shotName);
                await page.mouse.move(0, 0);
                await checkToastCloseFocus(page, problems, toast, kind, shot);
            };
            await confirmDelete(/Ada/);
            await measureToast('error', 'toast-error-hover');
            await confirmDelete(/Analytical Engines/);
            await measureToast('info', 'toast-info-hover');
            if (fills.error === fills.info) problems.push(`the error toast has the same fill as the info toast (${fills.error}): no tint`);
        },
    },
    {
        // .alert-danger (the category list load failure): text measured on its own translucent tint over the card, shot for the eye.
        name: 'alert-danger-category-list', path: '/catalog/categories', expect: 'Error loading categories.',
        failing: ['/api/categories'],
        async check(page, problems, requests, shot) {
            const alert = page.locator('.alert-danger');
            await alert.waitFor({ timeout: 30_000 });
            await expectAlertDanger(alert, problems, 'category list alert-danger', shot, 'alert-danger-category-list');
        },
    },
    {
        // The other .alert-danger users, which share the rule with the list: a failed category save (CategoryEditPage's
        // form error, role=alert) and a failed sign-in start (ErrorState's "Could not start sign in", role=alert).
        name: 'alert-danger-category-edit-save', path: '/catalog/categories/cg-3/edit', expect: 'Mobile',
        routes: { '/api/categories': categoryTree },
        failingWrites: ['PUT /api/categories/cg-3'],
        async check(page, problems, requests, shot) {
            await page.getByRole('button', { name: 'Save Changes' }).click();
            const alert = page.locator('.alert-danger');
            await expectAlertDanger(alert, problems, 'category edit alert-danger', shot, 'alert-danger-category-edit');
            if (!(await alert.textContent())?.includes('smoke: forced failure')) problems.push(`category edit alert text: ${await alert.textContent()}`);
        },
    },
    {
        name: 'alert-danger-sign-in-failure', path: '/parties/p-1', expect: 'Please sign in again',
        unauthorized: ['/api/parties/p-1'], signInFails: true,
        sessionStorage: { 'auth.401-login-redirect-at': String(Date.now() + 86_400_000) },
        async check(page, problems, requests, shot, login) {
            // The digest override is installed after the session is established, so this exercises ErrorState only, not
            // useSessionCleanup's fail-closed path.
            // loginWithRedirect hashes its PKCE verifier with crypto.subtle: make that reject so starting the sign-in fails.
            await page.evaluate(() => { Object.defineProperty(globalThis.SubtleCrypto.prototype, 'digest', { value: () => Promise.reject(new Error('smoke: digest unavailable')), configurable: true }); });
            await page.getByRole('button', { name: 'Sign in' }).click();
            const alert = page.locator('.alert-danger');
            await expectAlertDanger(alert, problems, 'sign-in failure alert-danger', shot, 'alert-danger-sign-in-failure');
            if (!(await alert.textContent())?.includes('Could not start sign in')) problems.push(`sign-in failure alert text: ${await alert.textContent()}`);
            const describedBy = await page.getByRole('button', { name: 'Sign in' }).getAttribute('aria-describedby');
            if (!describedBy || (await alert.getAttribute('id')) !== describedBy) problems.push(`Sign in button is not aria-describedby the failure alert (aria-describedby=${describedBy})`);
            if (login.authorize.length) problems.push('a failed sign-in still navigated to /authorize');
        },
    },
    {
        // The Shopping Cart count badge on a nav item that is NOT the current page (the party list is): the badge
        // is its own filled pill, so it must read the same whether or not its item is active.
        name: 'sidebar-badge-inactive', path: '/parties', expect: 'Ada', storage: { cartId: 'cart-1' },
        async check(page, problems) {
            const item = page.locator('.sidebar-nav-item', { has: page.locator('.cart-badge') });
            await item.waitFor({ timeout: 10_000 });
            if ((await item.getAttribute('class'))?.includes('sidebar-nav-item--active')) problems.push('the Shopping Cart item is active on the party list');
            const badge = item.locator('.cart-badge');
            if ((await badge.textContent())?.trim() !== '2') problems.push(`cart badge shows "${await badge.textContent()}", expected 2`);
            await expectContrast(badge, problems, 'inactive-item cart badge');
            await page.locator('.sidebar').screenshot({ path: join(outDir, 'sidebar-badge-inactive-sidebar.png') });
        },
    },
    {
        // Removing a cart line that fails (the BFF answers 404 {error:"cart not found"} for an unknown cart, 504 when the
        // cart service does not reply) shows an error toast instead of failing silently. The 404 toast is the CartPage's
        // own text (the terse BFF body is not shown); the 504 toast shows the BFF's reason without its trailing "Reference: <id>".
        name: 'cart-remove-error', path: '/order/cart', expect: 'Fibre 500', storage: { cartId: 'cart-1' },
        deleteStatus: { '/api/cart/cart-1/items/ci-1': 404, '/api/cart/cart-1/items/ci-2': 504 },
        // The BFF's real error envelopes (writeRPCFailure): the shopping-cart NOT_FOUND reply and the RPC deadline.
        deleteBody: {
            '/api/cart/cart-1/items/ci-1': { error: 'cart not found', correlationId: '6f1c1d0e-0000-4000-8000-000000000001' },
            '/api/cart/cart-1/items/ci-2': { error: 'Failed to remove cart item: the service did not respond in time. Reference: 6f1c1d0e-0000-4000-8000-000000000002', correlationId: '6f1c1d0e-0000-4000-8000-000000000002' },
        },
        // After the 404 the cart is gone: GET of an unknown cart is null, so the refetch shows the empty state.
        afterDelete: { '/api/cart/cart-1': [null] },
        async check(page, problems, requests, shot) {
            // 504 first: the cart service did not reply, so the cart is still there and the lines stay.
            await page.getByRole('button', { name: 'Remove' }).nth(1).click();
            const gateway = page.getByRole('alert').filter({ hasText: 'Failed to remove cart item: the service did not respond in time.' });
            await gateway.waitFor({ timeout: 10_000 });
            if (await page.getByText(/Reference:|6f1c1d0e/).count()) problems.push('the 504 toast must not show the raw correlation id');
            await settleToasts(gateway);
            if (!(await page.getByText('Fibre 500').isVisible()) || !(await page.getByText('Static IP').isVisible())) problems.push('a failed (504) remove must leave the cart lines in place');
            await shot('cart-remove-error-504');
            // 404 next: the cart no longer exists, so the stale lines give way to the empty state.
            await page.getByRole('button', { name: 'Remove' }).first().click();
            const notFound = page.getByRole('alert').filter({ hasText: 'Could not remove the item: your cart no longer exists or has expired.' });
            await notFound.waitFor({ timeout: 10_000 });
            if (await page.getByText('cart not found', { exact: true }).count()) problems.push('the terse BFF body must not replace the cart-gone message');
            await page.getByRole('button', { name: 'Browse Services', exact: true }).waitFor({ timeout: 10_000 });
            await page.getByText('Your cart is empty.').waitFor({ timeout: 10_000 });
            if (await page.getByText('Fibre 500').count()) problems.push('the cart lines must be gone after the 404');
            await settleToasts(notFound, gateway);
            if (!requests.includes('DELETE /api/cart/cart-1/items/ci-1') || !requests.includes('DELETE /api/cart/cart-1/items/ci-2')) problems.push('both removes were not sent');
            await shot('cart-remove-error-404-empty');
        },
    },
    {
        // The red error line under the address form (.field-error, text on the card) and the cart's red "Remove" link:
        // both were var(--danger) (4.48:1 on the card); measured here as rendered.
        name: 'qualify-field-error', path: '/order/qualify', expect: 'Street', failing: ['/api/qualification/check'],
        async check(page, problems, requests, shot) {
            await page.getByLabel('Street').fill('Main St');
            await page.getByLabel('Number').fill('1');
            await page.getByLabel('City').fill('Tallinn');
            await page.getByLabel('ZIP').fill('10111');
            await page.getByRole('button', { name: /check/i }).first().click();
            const err = page.locator('.field-error', { hasText: 'Failed to check qualification' });
            await err.waitFor({ timeout: 15_000 });
            await expectContrast(err, problems, 'field-error');
            await shot('qualify-field-error');
        },
    },
    {
        // A selected filter chip (.chip.active, white on --primary-solid) and the focused skip link (same fill).
        name: 'debug-console-chip-active', path: '/debug', expect: 'tmf.party.smoke_debug_event',
        async check(page, problems) {
            const chip = page.locator('.filter-chips .chip', { hasText: 'party' }).first();
            await chip.click();
            await page.locator('.filter-chips .chip.active').first().waitFor({ timeout: 10_000 });
            await page.mouse.move(0, 0); // not hovered, so the resting active colour is measured
            await page.waitForTimeout(300); // .chip has a 0.15s transition
            await expectContrast(chip, problems, 'chip.active', 4.5, { ownFill: true });
            const bg = await chip.evaluate((el) => globalThis.getComputedStyle(el).backgroundColor);
            if (bg !== 'rgb(90, 93, 238)') problems.push(`chip.active background is ${bg}, expected --primary-solid rgb(90, 93, 238)`);
            await page.locator('.filter-chips').first().screenshot({ path: join(outDir, 'debug-console-chip-active.png') });
        },
    },
    {
        name: 'skip-link-contrast', path: '/parties', expect: 'Ada',
        async check(page, problems, requests, shot) {
            const skip = page.locator('.skip-link');
            await skip.focus();
            if (!(await skip.evaluate((el) => el === globalThis.document.activeElement))) problems.push('skip link did not take focus');
            await expectContrast(skip, problems, 'skip-link:focus', 4.5, { ownFill: true });
            const bg = await skip.evaluate((el) => globalThis.getComputedStyle(el).backgroundColor);
            if (bg !== 'rgb(90, 93, 238)') problems.push(`skip-link background is ${bg}, expected --primary-solid rgb(90, 93, 238)`);
            await shot('skip-link-focus');
        },
    },
    {
        // Debug console stacking at 390px: the filter panel, the feed and the (closed) message pane must not overlap
        // or clip one another, and nothing may be wider than the viewport. Boxes are compared programmatically.
        name: 'debug-console-layout', path: '/debug', expect: 'tmf.party.smoke_debug_event',
        async check(page, problems, requests, shot) {
            const vp = page.viewportSize();
            const m = await page.evaluate(() => {
                const rect = (sel) => { const el = globalThis.document.querySelector(sel); if (!el) return null; const r = el.getBoundingClientRect(); const cs = globalThis.getComputedStyle(el); return { left: r.left, top: r.top, right: r.right, bottom: r.bottom, visible: cs.visibility !== 'hidden' && cs.display !== 'none' }; };
                const wide = [];
                for (const el of globalThis.document.querySelectorAll('.debug-console *')) {
                    if (el.closest('.console-details') && !el.closest('.console-details.is-open')) continue;
                    if (el.scrollWidth > globalThis.innerWidth) wide.push(`${el.tagName}.${String(el.className).split(' ')[0]} ${el.scrollWidth}`);
                }
                return { header: rect('.console-header'), sidebar: rect('.console-sidebar'), feed: rect('.console-feed'), details: rect('.console-details'), wide };
            });
            console.log(`       layout ${vp.width}px ${JSON.stringify(m)}`);
            const { sidebar, feed, details } = m;
            const inside = (r) => r.left >= -0.5 && r.right <= vp.width + 0.5;
            for (const [what, r] of [['header', m.header], ['filter panel', sidebar], ['feed', feed]]) if (!inside(r)) problems.push(`${what} is clipped by the ${vp.width}px viewport: ${JSON.stringify(r)}`);
            if (details.visible && details.right > 0 && details.left < vp.width && details.right - details.left > 0) {
                if (vp.width <= 1024) problems.push(`closed message pane is on screen: ${JSON.stringify(details)}`);
            }
            const overlap = (a, b) => a.left < b.right - 0.5 && b.left < a.right - 0.5 && a.top < b.bottom - 0.5 && b.top < a.bottom - 0.5;
            if (overlap(sidebar, feed)) problems.push(`filter panel overlaps the feed: ${JSON.stringify([sidebar, feed])}`);
            if (vp.width <= 1024 && feed.top < sidebar.bottom - 0.5) problems.push('feed does not stack below the filter panel');
            m.wide.forEach((w) => problems.push(`element wider than the viewport: ${w}`));
            await shot(`debug-console-layout-${vp.width}`);
            if (vp.width > 1024) return;
            // The pane slides in and out over 0.3s. Assert only the settled states (never a sample taken mid-slide):
            // wait until the pane box has stopped moving, then check where it is and what it covers.
            const paneBox = () => page.evaluate(() => { const el = globalThis.document.querySelector('.console-details'); const r = el.getBoundingClientRect(); return { left: r.left, right: r.right, visibility: globalThis.getComputedStyle(el).visibility }; });
            // Settled = the transition has reached its end state: open means the box rests at the viewport edge, closed
            // means the delayed visibility flip (0s 0.3s, after the slide) has happened.
            const waitSettled = async (what, isSettled) => {
                const settled = await page.waitForFunction(isSettled, null, { timeout: 5_000 }).then(() => true, () => false);
                if (!settled) problems.push(`message pane did not settle after ${what}`);
                return settled;
            };
            // Elements that must stay uncovered once the pane is closed: the point at each one's centre is not inside the pane.
            const coveredByPane = () => page.evaluate(() => {
                const covered = [];
                for (const sel of ['.console-header', '.console-sidebar', '.console-feed']) {
                    const r = globalThis.document.querySelector(sel).getBoundingClientRect();
                    const top = globalThis.document.elementFromPoint(Math.min(r.left + r.width / 2, globalThis.innerWidth - 1), Math.min(r.top + r.height / 2, globalThis.innerHeight - 1));
                    if (top && top.closest('.console-details, .console-details-scrim')) covered.push(sel);
                }
                return covered;
            });
            await page.getByRole('option', { name: /smoke_debug_event/ }).click();
            // Opened = the slide has ended exactly at the viewport edge (left === 0, no sub-pixel tolerance).
            if (!(await waitSettled('opening', () => { const el = globalThis.document.querySelector('.console-details'); return el.getBoundingClientRect().left === 0 && globalThis.getComputedStyle(el).visibility === 'visible'; }))) return;
            const open = await paneBox();
            console.log(`       drawer opened ${JSON.stringify(open)}`);
            if (open.left < -0.5 || open.right > vp.width + 0.5 || open.visibility !== 'visible' || open.right - open.left <= 0) problems.push(`opened drawer is not fully on screen once settled: ${JSON.stringify(open)}`);
            await shot(`debug-console-layout-${vp.width}-drawer`);
            await page.getByRole('button', { name: 'Close' }).click();
            if (!(await waitSettled('closing', () => globalThis.getComputedStyle(globalThis.document.querySelector('.console-details')).visibility === 'hidden'))) return;
            const closed = await paneBox();
            console.log(`       drawer closed ${JSON.stringify(closed)}`);
            if (closed.visibility !== 'hidden' && closed.left < vp.width - 0.5) problems.push(`closed drawer is still on screen once settled: ${JSON.stringify(closed)}`);
            const covered = await coveredByPane();
            if (covered.length) problems.push(`closed drawer still covers: ${covered.join(', ')}`);
            await shot(`debug-console-layout-${vp.width}-closed`);
        },
    },
    { name: 'debug-console', path: '/debug', expect: 'tmf.party.smoke_debug_event',
        check: (page, problems, requests, shot) => checkInputFocus(page, problems, shot, 'debug-console-filters', { selector: 'input, select' }) },
];

// The button scenarios also run on a phone-width viewport.
for (const name of ['category-list', 'debug-console-detail', 'customer-edit', 'category-picker', 'debug-console-drawer-focus', 'debug-console-layout']) {
    const base = scenarios.find((s) => s.name === name);
    scenarios.push({ ...base, name: `${name}-narrow`, viewport: { width: 390, height: 800 } });
}

// ---- Helpers ---------------------------------------------------------------
const b64 = (o) => Buffer.from(JSON.stringify(o)).toString('base64url');
const fakeJwt = (claims) => `${b64({ alg: 'none', typ: 'JWT' })}.${b64(claims)}.sig`;

function authSeed() {
    const now = Math.floor(Date.now() / 1000);
    const user = { sub: 'auth0|smoke', name: 'Smoke Tester', email: 'smoke@example.com', email_verified: true };
    const claims = { ...user, iss: `https://${DOMAIN}/`, aud: CLIENT_ID, iat: now, exp: now + 86400 };
    const idToken = fakeJwt(claims);
    const decodedToken = { claims, user, encoded: { header: b64({ alg: 'none' }), payload: b64(claims), signature: 'sig' }, header: { alg: 'none' } };
    const tokenEntry = {
        body: {
            client_id: CLIENT_ID, audience: AUDIENCE, scope: SCOPE, oauthTokenScope: SCOPE,
            access_token: fakeJwt({ sub: user.sub, aud: AUDIENCE, scope: SCOPE, exp: now + 86400 }),
            id_token: idToken, token_type: 'Bearer', expires_in: 86400, decodedToken,
        },
        expiresAt: now + 86400,
    };
    const userEntry = { id_token: idToken, decodedToken };
    return {
        [`@@auth0spajs@@::${CLIENT_ID}::${AUDIENCE}::${SCOPE}`]: tokenEntry,
        [`@@auth0spajs@@::${CLIENT_ID}::@@user@@`]: userEntry,
    };
}

const freePort = () => new Promise((resolve, reject) => {
    const s = createServer();
    s.once('error', reject);
    s.listen(0, '127.0.0.1', () => { const { port } = s.address(); s.close(() => resolve(port)); });
});

let viteChild = null;
const stopVite = () => { if (viteChild && viteChild.exitCode === null) viteChild.kill('SIGTERM'); };

async function startVite() {
    const port = await freePort();
    const vite = join(uiDir, 'node_modules', 'vite', 'bin', 'vite.js');
    const child = spawn(process.execPath, [vite, '--host', '127.0.0.1', '--port', String(port), '--strictPort'], {
        cwd: uiDir, stdio: ['ignore', 'pipe', 'pipe'],
    });
    viteChild = child;
    let log = '';
    child.stdout.on('data', (d) => { log += d; });
    child.stderr.on('data', (d) => { log += d; });
    const url = `http://127.0.0.1:${port}`;
    for (let i = 0; i < 100; i++) {
        if (child.exitCode !== null) throw new Error(`vite exited early:\n${log}`);
        try { if ((await fetch(url)).ok) return { url }; } catch { /* not up yet */ }
        await new Promise((r) => setTimeout(r, 200));
    }
    stopVite();
    throw new Error(`vite did not start:\n${log}`);
}

async function newContext(browser, baseURL, problems, requests, scenario = {}, login = { authorize: [], transactions: [] }) {
    let deleted = false;
    const context = await browser.newContext({ baseURL, viewport: scenario.viewport ?? { width: 1280, height: 800 } });
    const host = new URL(baseURL).hostname;
    await context.addCookies([{ name: `auth0.${CLIENT_ID}.is.authenticated`, value: 'true', domain: host, path: '/' }]);
    await context.addInitScript((entries) => {
        for (const [k, v] of Object.entries(entries)) localStorage.setItem(k, JSON.stringify(v));
    }, authSeed());
    // The Auth0 SDK keeps the login transaction (state, appState.returnTo) in the app origin's sessionStorage,
    // which is unreachable once the page has navigated to the Auth0 origin: record writes as they happen.
    await context.exposeBinding('smokeLoginTransaction', (_source, value) => { login.transactions.push(JSON.parse(value)); });
    await context.addInitScript(() => {
        const set = Storage.prototype.setItem;
        Storage.prototype.setItem = function (key, value) {
            if (String(key).startsWith('a0.spajs.txs.')) globalThis.smokeLoginTransaction(String(value));
            return set.call(this, key, value);
        };
    });

    if (scenario.storage) {
        await context.addInitScript((entries) => {
            for (const [k, v] of Object.entries(entries)) localStorage.setItem(k, v);
        }, scenario.storage);
    }

    if (scenario.sessionStorage) {
        await context.addInitScript((entries) => {
            for (const [k, v] of Object.entries(entries)) sessionStorage.setItem(k, v);
        }, scenario.sessionStorage);
    }

    await context.route('**/config.js', (route) => route.fulfill({
        contentType: 'application/javascript',
        body: `window.__APP_CONFIG__ = ${JSON.stringify({ AUTH0_DOMAIN: DOMAIN, AUTH0_CLIENT_ID: CLIENT_ID, AUTH0_AUDIENCE: AUDIENCE, API_URL: '' })};`,
    }));
    // Predicate, not a glob: Vite serves source files under /src/api/ too.
    await context.route((url) => url.pathname.startsWith('/api/'), (route) => {
        const { pathname } = new URL(route.request().url());
        requests.push(pathname);
        if (route.request().method() === 'DELETE') requests.push(`DELETE ${pathname}`);
        // `deleteStatus`: DELETEs of these paths fail with the given HTTP status (the BFF's 404 / 504).
        if (route.request().method() === 'DELETE' && scenario.deleteStatus?.[pathname]) {
            if (scenario.deleteStatus[pathname] === 404) deleted = true; // the cart is gone: `afterDelete` GETs apply
            return route.fulfill({ status: scenario.deleteStatus[pathname], json: scenario.deleteBody?.[pathname] ?? {} });
        }
        if (route.request().method() === 'DELETE' && scenario.deletes?.includes(pathname)) {
            deleted = true;
            return route.fulfill({ status: 202, json: {} });
        }
        // After a mocked delete, GETs of these paths answer from a queue; the last entry repeats.
        const queue = deleted && route.request().method() === 'GET' ? scenario.afterDelete?.[pathname] : undefined;
        if (queue) return route.fulfill({ json: queue.length > 1 ? queue.shift() : queue[0] });
        // `stall`: the request is held open (never answered), so the page stays in its loading state.
        // `sequence`: GETs of a path answer from a queue (the last entry repeats): a cart that is Pricing, then priced.
        const seq = route.request().method() === 'GET' ? scenario.sequence?.[pathname] : undefined;
        if (seq) return route.fulfill({ json: seq.length > 1 ? seq.shift() : seq[0] });
        if (scenario.stall?.includes(pathname)) return new Promise(() => {});
        // `unauthorized`: the BFF rejects the token with a 401.
        if (scenario.unauthorized?.includes(pathname)) return route.fulfill({ status: 401, json: { error: 'smoke: unauthorized' } });
        // `failingWrites`: `METHOD /api/...` keys that fail with a 500 while the GETs of the same path still answer.
        if (scenario.failingWrites?.includes(`${route.request().method()} ${pathname}`)) return route.fulfill({ status: 500, json: { error: 'smoke: forced failure' } });
        if (scenario.failing?.includes(pathname)) return route.fulfill({ status: 500, json: { error: 'smoke: forced failure' } });
        // `conflicts`: `METHOD /api/...` keys that answer 409 with the BFF's error body (a slot taken meanwhile).
        const conflict = scenario.conflicts?.[`${route.request().method()} ${pathname}`];
        if (conflict) return route.fulfill({ status: 409, json: { error: conflict, correlationId: 'smoke' } });
        const routes = { ...apiRoutes, ...scenario.routes };
        if (route.request().method() === 'GET' && pathname in routes) return route.fulfill({ json: routes[pathname] });
        // The installation step of every confirmation reads the order's appointment: none unless a scenario says so.
        if (route.request().method() === 'GET' && /^\/api\/me\/orders\/[^/]+\/appointment$/.test(pathname)) return route.fulfill({ json: { appointment: null } });
        // Non-GET mocks are keyed `POST /api/...` in the scenario's routes.
        const methodKey = `${route.request().method()} ${pathname}`;
        // `statuses`: `METHOD /api/...` keys answered with this HTTP status instead of 200 (the checkout's 202).
        if (methodKey in routes) return route.fulfill({ status: scenario.statuses?.[methodKey] ?? 200, json: routes[methodKey] });
        problems.push(`unmocked API request: ${route.request().method()} ${pathname}`);
        return route.fulfill({ status: 501, json: { error: 'not mocked by smoke' } });
    });
    // The Auth0 tenant: token refreshes fail, and the /authorize navigation that loginWithRedirect starts
    // is recorded in `login.authorize` (and answered with a stub page) instead of leaving for the network.
    await context.route((url) => url.hostname === DOMAIN, (route) => {
        const url = new URL(route.request().url());
        if (url.pathname === '/authorize' && route.request().resourceType() === 'document') {
            login.authorize.push(url);
            return route.fulfill({ contentType: 'text/html', body: '<!doctype html><title>stub authorize</title><p>stub Auth0 /authorize</p>' });
        }
        return route.abort();
    });
    // The sidebar's API status probes the public readiness route (outside /api). `apiDown` makes it 503.
    await context.route((url) => url.pathname === '/readyz', (route) =>
        scenario.apiDown ? route.fulfill({ status: 503, contentType: 'text/plain', body: 'broker connection not ready' })
            : route.fulfill({ contentType: 'text/plain', body: 'ok' }));
    await context.routeWebSocket(/\/ws\/debug/, (ws) => {
        if (scenario.debugSocket === 'closed') return ws.close();
        ws.send(JSON.stringify({ id: 'm-1', timestamp: new Date().toISOString(), type: 'event', service: 'party', topic: 'tmf.party.smoke_debug_event', payload: { note: 'smoke' } }));
    });
    await context.routeWebSocket(/\/ws\/events/, () => { /* open, silent */ });
    return context;
}

// ---- Main ------------------------------------------------------------------
let browser;
let exitCode = null; // set by a signal handler; main()'s error path must not race its exit

async function main() {
    // Ctrl-C / CI cancel: the finally below does not run on a signal, so stop vite and the
    // browser here. Registered first so a signal during vite/browser startup is covered too.
    for (const [sig, code] of [['SIGINT', 130], ['SIGTERM', 143]]) {
        process.on(sig, () => {
            exitCode = code;
            stopVite();
            Promise.resolve(browser?.close()).catch(() => {}).finally(() => process.exit(code));
        });
    }

    rmSync(outDir, { recursive: true, force: true });
    mkdirSync(outDir, { recursive: true });

    const server = process.env.SMOKE_BASE_URL ? null : await startVite();
    const baseURL = process.env.SMOKE_BASE_URL || server.url;
    const executablePath = findChromium(['SMOKE_CHROMIUM_PATH']);
    console.log(`smoke: ${baseURL}, browser: ${executablePath ?? '(playwright default)'}`);

    const failures = [];
    try {
        browser = await chromium.launch({ executablePath });
        const only = process.env.SMOKE_ONLY ? new RegExp(process.env.SMOKE_ONLY) : null;
        for (const s of scenarios) {
            if (only && !only.test(s.name)) continue;
            const problems = [];
            const requests = []; // /api paths requested, in order
            const login = { authorize: [], transactions: [] }; // Auth0 /authorize navigations and stored login transactions
            const context = await newContext(browser, baseURL, problems, requests, s, login);
            const page = await context.newPage();
            page.on('pageerror', (e) => problems.push(`page error: ${e.message}`));
            page.on('console', (m) => { // the browser logs the forced 500 itself; only that is tolerated (as is the 503 of an `apiDown` scenario)
                if (m.type() === 'error' && !(s.failing && /status of 500/.test(m.text())) && !(s.failingWrites && /status of 500/.test(m.text()) && s.failingWrites.some((key) => m.location().url.endsWith(key.slice(key.indexOf(' ') + 1)))) && !(s.signInFails && /^Error starting sign in/.test(m.text())) && !(s.apiDown && /status of 503/.test(m.text())) && !(s.conflicts && /status of 409/.test(m.text())) && !(s.deleteStatus && /status of (404|504)/.test(m.text())) && !(s.unauthorized && ((/status of 401/.test(m.text()) && s.unauthorized.some((path) => m.location().url.includes(path))) || /Unauthorized after re-login/.test(m.text())))) problems.push(`console error: ${m.text()}`); });
            try {
                await page.goto(s.path);
                await page.getByText(s.expect).first().waitFor({ timeout: 15_000 });
                // Optional second text, so the screenshot shows the loaded page rather than its "Loading..." state.
                if (s.alsoExpect) await page.getByText(s.alsoExpect).first().waitFor({ timeout: 15_000 });
                if (s.viewport && s.viewport.width <= 640 && /^(cart|checkout|confirmation|qualify-offers|offering-detail|complete-profile|category-picker)-narrow$/.test(s.name)) await checkFitsCards(page, problems);
                if (s.check) await s.check(page, problems, requests, (name) => page.screenshot({ path: join(outDir, `${name}.png`) }), login);
                // No scenario may widen the page beyond its viewport (e.g. an escaped absolute element).
                const pageW = await page.evaluate(() => ({ sw: globalThis.document.documentElement.scrollWidth, iw: globalThis.innerWidth }));
                if (pageW.sw > pageW.iw) problems.push(`page is wider than the viewport (${pageW.sw} > ${pageW.iw})`);
                if (s.expectUrl && !s.expectUrl.test(new URL(page.url()).pathname)) problems.push(`unexpected URL ${page.url()}`);
            } catch (e) {
                problems.push(`expected text "${s.expect}" not shown (at ${page.url()}): ${e.message.split('\n')[0]}`);
            }
            await page.screenshot({ path: join(outDir, `${s.name}.png`), fullPage: true });
            await context.close();
            console.log(`${problems.length ? 'FAIL' : 'ok  '} ${s.name}`);
            problems.forEach((p) => console.log(`       ${p}`));
            failures.push(...problems.map((p) => `${s.name}: ${p}`));
        }
    } finally {
        await browser?.close();
        stopVite();
    }
    console.log(`screenshots: ${outDir}`);
    if (failures.length) { console.error(`smoke failed (${failures.length} problem(s))`); process.exit(1); }
    console.log('smoke passed');
}

main().catch((e) => { if (exitCode !== null) return; console.error(e); process.exit(1); });
