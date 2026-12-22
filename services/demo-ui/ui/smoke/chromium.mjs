// Shared by smoke/run.mjs and vitest.stories.config.ts: where to find a Chromium for Playwright.
import { existsSync, readdirSync } from 'node:fs';
import { homedir } from 'node:os';
import { join } from 'node:path';
import { chromium } from 'playwright';

// Playwright's browser cache: PLAYWRIGHT_BROWSERS_PATH, else the platform default.
function playwrightCacheDir() {
    if (process.env.PLAYWRIGHT_BROWSERS_PATH && process.env.PLAYWRIGHT_BROWSERS_PATH !== '0') return process.env.PLAYWRIGHT_BROWSERS_PATH;
    if (process.platform === 'win32') return join(process.env.LOCALAPPDATA || join(homedir(), 'AppData', 'Local'), 'ms-playwright');
    if (process.platform === 'darwin') return join(homedir(), 'Library', 'Caches', 'ms-playwright');
    return join(homedir(), '.cache', 'ms-playwright');
}

/**
 * Chromium executable to launch, or undefined to let Playwright resolve its own.
 * Order: the first set variable in `envVars`, then the newest chromium_headless_shell in the
 * Playwright cache, then Playwright's own executablePath() if it exists on disk.
 * @param {string[]} envVars override variable names, highest priority first
 */
export function findChromium(envVars = []) {
    for (const name of envVars) if (process.env[name]) return process.env[name];
    // The Playwright build the installed package expects may not be the one on disk (the
    // devcontainer has chromium_headless_shell-1260): prefer the newest headless shell present.
    const root = playwrightCacheDir();
    if (existsSync(root)) {
        const build = (d) => Number(d.slice('chromium_headless_shell-'.length));
        const dirs = readdirSync(root)
            .filter((d) => d.startsWith('chromium_headless_shell-') && Number.isFinite(build(d)))
            .sort((x, y) => build(y) - build(x));
        for (const d of dirs) {
            const sub = readdirSync(join(root, d)).find((e) => e.startsWith('chrome-headless-shell-'));
            if (!sub) continue;
            const p = join(root, d, sub, process.platform === 'win32' ? 'chrome-headless-shell.exe' : 'chrome-headless-shell');
            if (existsSync(p)) return p;
        }
    }
    const own = chromium.executablePath();
    return existsSync(own) ? own : undefined;
}
