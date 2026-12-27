import { defineConfig } from 'vitest/config';
import react from '@vitejs/plugin-react';


// More info at: https://storybook.js.org/docs/next/writing-tests/integrations/vitest-addon
export default defineConfig({
  plugins: [react()],
  test: {
    environment: 'jsdom',
    globals: true,
    clearMocks: true,
    // The 5 s default timed out spuriously (layout.test.tsx and others) when many agents
    // shared the machine; a generous limit keeps the 100% gate from flaking under load.
    // Coverage thresholds are unchanged.
    testTimeout: 30_000,
    hookTimeout: 30_000,
    setupFiles: './src/test/setup.ts',
    exclude: ['**/*.stories.tsx', '**/*.stories.ts', 'node_modules', 'dist'],
    coverage: {
      provider: 'v8',
      // Measure every source file, including ones no test imports yet, so an
      // untested file cannot hide from the gate.
      include: ['src/**/*.{ts,tsx}'],
      exclude: [
        'src/**/*.test.{ts,tsx}',
        'src/**/*.stories.{ts,tsx}',
        'src/test/**',
        'src/**/*.d.ts',
      ],
      // Enforced by `yarn vitest --run --coverage` itself (see scripts/coverage-gate.sh).
      thresholds: {
        statements: 100,
        branches: 100,
        functions: 100,
        lines: 100,
      },
    },
  }
});