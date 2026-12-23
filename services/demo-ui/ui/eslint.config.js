// For more info, see https://github.com/storybookjs/eslint-plugin-storybook#configuration-flat-config-format
import storybook from "eslint-plugin-storybook";

import js from '@eslint/js'
import globals from 'globals'
import reactHooks from 'eslint-plugin-react-hooks'
import reactRefresh from 'eslint-plugin-react-refresh'
import jsxA11y from 'eslint-plugin-jsx-a11y'
import tseslint from 'typescript-eslint'
import { defineConfig, globalIgnores } from 'eslint/config'

export default defineConfig([
  globalIgnores(['dist', '.yarn', 'coverage']),
  {
    files: ['**/*.{ts,tsx}'],
    extends: [
      js.configs.recommended,
      tseslint.configs.recommended,
      reactHooks.configs.flat.recommended,
      reactRefresh.configs.vite,
    ],
    languageOptions: {
      ecmaVersion: 2020,
      globals: globals.browser,
    },
    // Targeted accessible-name guard (not the full jsx-a11y recommended set).
    // IconButton renders its `icon` prop, never children, so it must carry an
    // aria-label; an unnamed icon-only button fails lint.
    plugins: { 'jsx-a11y': jsxA11y },
    settings: {
      'jsx-a11y': {
        components: { IconButton: 'button' },
      },
    },
    rules: {
      'jsx-a11y/control-has-associated-label': [
        'error',
        {
          controlComponents: ['IconButton'],
          depth: 3,
          // Form fields are labelled via <label>/htmlFor and covered by axe in
          // the smoke run; this rule only guards name-less buttons/links.
          ignoreElements: ['input', 'select', 'textarea', 'audio', 'canvas', 'embed', 'video', 'td', 'th', 'tr', 'li', 'option', 'summary'],
          ignoreRoles: ['grid', 'listbox', 'menu', 'menubar', 'radiogroup', 'row', 'tablist', 'toolbar', 'tree', 'treegrid', 'option', 'cell', 'gridcell', 'columnheader', 'rowheader', 'tab', 'menuitem', 'textbox', 'checkbox', 'switch', 'combobox', 'searchbox', 'spinbutton', 'slider', 'separator', 'scrollbar', 'progressbar', 'treeitem', 'radio'],
        },
      ],
      'jsx-a11y/anchor-has-content': 'error',
    },
  },
  // Layering: the design system must not import app code. See README "Source
  // layout and import direction". no-restricted-imports matches the import
  // string, not the resolved path, so a relative import is anchored by file
  // depth: a file D folders below src/design-system reaches src/ with exactly
  // D + 1 leading "../". One block per depth keeps a design-system-local
  // folder named hooks/ or config/ (reached with fewer "../") from being flagged.
  // Files nested more than 4 folders deep are not covered (none exist); raise
  // the length below if one is added.
  ...Array.from({ length: 5 }, (_, depth) => ({
    files: [`src/design-system/${'*/'.repeat(depth)}*.{ts,tsx}`],
    rules: {
      'no-restricted-imports': [
        'error',
        {
          patterns: [
            {
              regex: `^(\\.\\./){${depth + 1}}(api|auth|features|hooks|config|router|components/auth)(/|\\.|$)`,
              message:
                'design-system must not import app code (api/, auth/, features/, hooks/, config/, router, components/auth); pass data in as props (see README "Source layout and import direction").',
            },
          ],
        },
      ],
    },
  })),
  {
    files: ['**/*.mjs'],
    extends: [js.configs.recommended],
    languageOptions: {
      ecmaVersion: 2022,
      sourceType: 'module',
      globals: globals.node,
    },
  },
])
