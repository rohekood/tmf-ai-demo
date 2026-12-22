import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { defineConfig } from 'vitest/config';
import { storybookTest } from '@storybook/addon-vitest/vitest-plugin';
import { playwright } from '@vitest/browser-playwright';
import { findChromium } from './smoke/chromium.mjs';

// Runs every story as a test in a real (headless) Chromium. Separate from vitest.config.ts so the
// jsdom unit project and its 100% coverage gate (scripts/coverage-gate.sh ui) are untouched.
// Run with `yarn test:stories`. The stories project has no coverage thresholds.
const dirname = path.dirname(fileURLToPath(import.meta.url));

// STORIES_CHROMIUM_PATH / SMOKE_CHROMIUM_PATH, else the Playwright cache (see smoke/chromium.mjs).
const executablePath = findChromium(['STORIES_CHROMIUM_PATH', 'SMOKE_CHROMIUM_PATH']);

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
