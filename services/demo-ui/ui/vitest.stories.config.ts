import { existsSync, readdirSync } from 'node:fs';
import { homedir } from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { defineConfig } from 'vitest/config';
import { storybookTest } from '@storybook/addon-vitest/vitest-plugin';
import { playwright } from '@vitest/browser-playwright';

// Runs every story as a test in a real (headless) Chromium. Separate from vitest.config.ts so the
// jsdom unit project and its 100% coverage gate (scripts/coverage-gate.sh ui) are untouched.
// Run with `yarn test:stories`. The stories project has no coverage thresholds.
const dirname = path.dirname(fileURLToPath(import.meta.url));

// Same lookup as smoke/run.mjs: STORIES_CHROMIUM_PATH / SMOKE_CHROMIUM_PATH, else the newest
// chromium_headless_shell in the Playwright cache, else undefined (Playwright's own browser).
function findChromium(): string | undefined {
  const fromEnv = process.env.STORIES_CHROMIUM_PATH || process.env.SMOKE_CHROMIUM_PATH;
  if (fromEnv) return fromEnv;
  const cache = process.env.PLAYWRIGHT_BROWSERS_PATH && process.env.PLAYWRIGHT_BROWSERS_PATH !== '0'
    ? process.env.PLAYWRIGHT_BROWSERS_PATH
    : process.platform === 'darwin'
      ? path.join(homedir(), 'Library', 'Caches', 'ms-playwright')
      : process.platform === 'win32'
        ? path.join(process.env.LOCALAPPDATA || path.join(homedir(), 'AppData', 'Local'), 'ms-playwright')
        : path.join(homedir(), '.cache', 'ms-playwright');
  if (!existsSync(cache)) return undefined;
  const prefix = 'chromium_headless_shell-';
  const build = (d: string) => Number(d.slice(prefix.length));
  const dirs = readdirSync(cache)
    .filter((d) => d.startsWith(prefix) && Number.isFinite(build(d)))
    .sort((a, b) => build(b) - build(a));
  for (const d of dirs) {
    const sub = readdirSync(path.join(cache, d)).find((e) => e.startsWith('chrome-headless-shell-'));
    if (!sub) continue;
    const exe = path.join(cache, d, sub, process.platform === 'win32' ? 'chrome-headless-shell.exe' : 'chrome-headless-shell');
    if (existsSync(exe)) return exe;
  }
  return undefined;
}

const executablePath = findChromium();

export default defineConfig({
  plugins: [storybookTest({ configDir: path.join(dirname, '.storybook') })],
  test: {
    name: 'storybook',
    browser: {
      enabled: true,
      headless: true,
      provider: playwright({ launchOptions: executablePath ? { executablePath } : {} }),
      instances: [{ browser: 'chromium' }],
    },
  },
});
