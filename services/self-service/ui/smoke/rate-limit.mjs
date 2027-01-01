// Browser check of the 429 handling in src/api/client.ts, WITHOUT Auth0 credentials or a backend:
//
//   node smoke/rate-limit.mjs        starts `vite` on a free port, runs both scenarios, stops it
//   SMOKE_BASE_URL=... SMOKE_CHROMIUM_PATH=... node smoke/rate-limit.mjs
//
// It is a separate script from smoke/run.mjs (which owns the general page walk) and uses the same
// stubbing approach: /config.js, the Auth0 SDK cache and the /api/** routes are stubbed, so every
// answer is deterministic. The only wait is the one under test: the 1 s Retry-After the client honours.
//   1. GET /api/customers answers 429 + Retry-After: 1 + {code: RATE_LIMITED} once, then 200:
//      the client waits (>= 1 s between the two attempts) and the list shows on the second attempt.
//   2. Every attempt answers 429: the client retries once and the page shows its error state
//      (friendly text, no raw Axios message, a Retry button); a 429 is never shown as data.
// Screenshots go to smoke/screenshots/rate-limit-*.png (git-ignored). Exit code is non-zero on a failure.
import { spawn } from 'node:child_process';
import { mkdirSync } from 'node:fs';
import { createServer } from 'node:net';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright';
import { findChromium } from './chromium.mjs';

const uiDir = join(dirname(fileURLToPath(import.meta.url)), '..');
const outDir = join(uiDir, 'smoke', 'screenshots');
const CLIENT_ID = 'smoke-client';
const AUDIENCE = 'https://smoke.example/api';
const DOMAIN = 'smoke.example.auth0.com';
const SCOPE = 'openid profile email offline_access';
const RETRY_AFTER_SECONDS = 1;
const RATE_LIMITED = { code: 'RATE_LIMITED', error: 'rate limit exceeded' };
const customers = [
    { id: 'c-1', name: 'Zed Communications', status: 'Active', partyId: 'p-1', partyName: 'Ada Lovelace', accounts: [] },
];

const b64 = (o) => Buffer.from(JSON.stringify(o)).toString('base64url');
const fakeJwt = (claims) => `${b64({ alg: 'none', typ: 'JWT' })}.${b64(claims)}.sig`;

function authSeed() {
    const now = Math.floor(Date.now() / 1000);
    const user = { sub: 'auth0|smoke', name: 'Smoke Tester', email: 'smoke@example.com', email_verified: true };
    const claims = { ...user, iss: `https://${DOMAIN}/`, aud: CLIENT_ID, iat: now, exp: now + 86400 };
    const decodedToken = { claims, user, encoded: { header: b64({ alg: 'none' }), payload: b64(claims), signature: 'sig' }, header: { alg: 'none' } };
    const tokenEntry = {
        body: {
            client_id: CLIENT_ID, audience: AUDIENCE, scope: SCOPE, oauthTokenScope: SCOPE,
            access_token: fakeJwt({ sub: user.sub, aud: AUDIENCE, scope: SCOPE, exp: now + 86400 }),
            id_token: fakeJwt(claims), token_type: 'Bearer', expires_in: 86400, decodedToken,
        },
        expiresAt: now + 86400,
    };
    return {
        [`@@auth0spajs@@::${CLIENT_ID}::${AUDIENCE}::${SCOPE}`]: tokenEntry,
        [`@@auth0spajs@@::${CLIENT_ID}::@@user@@`]: { id_token: fakeJwt(claims), decodedToken },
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
    viteChild = spawn(process.execPath, [vite, '--host', '127.0.0.1', '--port', String(port), '--strictPort'], { cwd: uiDir, stdio: ['ignore', 'pipe', 'pipe'] });
    let log = '';
    viteChild.stdout.on('data', (d) => { log += d; });
    viteChild.stderr.on('data', (d) => { log += d; });
    const url = `http://127.0.0.1:${port}`;
    for (let i = 0; i < 100; i++) {
        if (viteChild.exitCode !== null) throw new Error(`vite exited early:\n${log}`);
        try { if ((await fetch(url)).ok) return url; } catch { /* not up yet */ }
        await new Promise((r) => setTimeout(r, 200));
    }
    stopVite();
    throw new Error(`vite did not start:\n${log}`);
}

// `answer(attempt)` returns the route fulfil options for the n-th GET /api/customers (1-based).
async function openContext(browser, baseURL, answer, attempts) {
    const context = await browser.newContext({ baseURL, viewport: { width: 1280, height: 800 } });
    await context.addCookies([{ name: `auth0.${CLIENT_ID}.is.authenticated`, value: 'true', domain: new URL(baseURL).hostname, path: '/' }]);
    await context.addInitScript((entries) => {
        for (const [k, v] of Object.entries(entries)) localStorage.setItem(k, JSON.stringify(v));
    }, authSeed());
    await context.route('**/config.js', (route) => route.fulfill({
        contentType: 'application/javascript',
        body: `window.__APP_CONFIG__ = ${JSON.stringify({ AUTH0_DOMAIN: DOMAIN, AUTH0_CLIENT_ID: CLIENT_ID, AUTH0_AUDIENCE: AUDIENCE, API_URL: '' })};`,
    }));
    await context.route((url) => url.pathname.startsWith('/api/'), (route) => {
        const { pathname } = new URL(route.request().url());
        if (pathname === '/api/customers' && route.request().method() === 'GET') {
            attempts.push(Date.now());
            return route.fulfill(answer(attempts.length));
        }
        if (pathname === '/api/me/products') return route.fulfill({ json: [] });
        if (pathname === '/api/me/customer') return route.fulfill({ json: { status: 'ready', partyId: 'p-1', customer: { id: 'cust-1' } } });
        return route.fulfill({ status: 501, json: { error: `not mocked: ${pathname}` } });
    });
    await context.route((url) => url.hostname === DOMAIN, (route) => route.abort());
    await context.route((url) => url.pathname === '/readyz', (route) => route.fulfill({ contentType: 'text/plain', body: 'ok' }));
    await context.routeWebSocket(/\/ws\//, () => { /* open, silent */ });
    return context;
}

const limited = () => ({ status: 429, headers: { 'Retry-After': String(RETRY_AFTER_SECONDS) }, json: RATE_LIMITED });

const scenarios = [
    {
        name: 'rate-limit-retry-succeeds',
        answer: (n) => (n === 1 ? limited() : { json: customers }),
        async check(page, problems, attempts) {
            await page.getByText('Zed Communications').first().waitFor({ timeout: 15_000 });
            if (attempts.length !== 2) problems.push(`expected exactly 2 GET /api/customers attempts, saw ${attempts.length}`);
            else {
                const waited = attempts[1] - attempts[0];
                // Timers and the route round trip jitter by a few ms; the wait must not be shorter than Retry-After.
                if (waited < RETRY_AFTER_SECONDS * 1000 - 50) problems.push(`retried after ${waited} ms, before the ${RETRY_AFTER_SECONDS} s Retry-After`);
            }
            if (await page.getByRole('alert').count()) problems.push('an error alert is shown although the second attempt succeeded');
        },
    },
    {
        name: 'rate-limit-second-429',
        answer: () => limited(),
        async check(page, problems, attempts) {
            const alert = page.getByRole('alert');
            await alert.waitFor({ timeout: 30_000 });
            const text = (await alert.textContent()) ?? '';
            if (!/Could not load customers/.test(text)) problems.push(`unexpected error text: ${text}`);
            if (/status code|Request failed|AxiosError|429/.test(text)) problems.push(`error leaks the technical message: ${text}`);
            if (!(await page.getByRole('button', { name: 'Retry' }).isVisible())) problems.push('Retry button missing on the error');
            if (await page.getByText('Zed Communications').count()) problems.push('customer data shown although every answer was 429');
            // The client retried once after the first 429 (>= 1 s wait) and then gave up on that request.
            if (attempts.length < 2) problems.push(`expected a retry after the first 429, saw ${attempts.length} attempt(s)`);
            else if (attempts[1] - attempts[0] < RETRY_AFTER_SECONDS * 1000 - 50) problems.push(`retried after ${attempts[1] - attempts[0]} ms, before the Retry-After`);
        },
    },
];

let browser;
async function main() {
    mkdirSync(outDir, { recursive: true });
    const baseURL = process.env.SMOKE_BASE_URL || await startVite();
    const executablePath = findChromium(['SMOKE_CHROMIUM_PATH']);
    console.log(`rate-limit smoke: ${baseURL}, browser: ${executablePath ?? '(playwright default)'}`);
    const failures = [];
    try {
        browser = await chromium.launch({ executablePath });
        for (const s of scenarios) {
            const problems = [];
            const attempts = [];
            const context = await openContext(browser, baseURL, s.answer, attempts);
            const page = await context.newPage();
            page.on('pageerror', (e) => problems.push(`page error: ${e.message}`));
            page.on('console', (m) => { // the browser logs each 429 itself; nothing else may be an error
                if (m.type() === 'error' && !/status of 429/.test(m.text())) problems.push(`console error: ${m.text()}`);
            });
            try {
                await page.goto('/customers');
                await s.check(page, problems, attempts);
            } catch (e) {
                problems.push(`${s.name} did not reach its expected state (at ${page.url()}): ${e.message.split('\n')[0]}`);
            }
            await page.screenshot({ path: join(outDir, `${s.name}.png`), fullPage: true });
            await context.close();
            console.log(`${problems.length ? 'FAIL' : 'ok  '} ${s.name} (${attempts.length} attempt(s))`);
            problems.forEach((p) => console.log(`       ${p}`));
            failures.push(...problems.map((p) => `${s.name}: ${p}`));
        }
    } finally {
        await browser?.close();
        stopVite();
    }
    if (failures.length) { console.error(`rate-limit smoke failed (${failures.length} problem(s))`); process.exit(1); }
    console.log('rate-limit smoke passed');
}

main().catch((e) => { stopVite(); console.error(e); process.exit(1); });
