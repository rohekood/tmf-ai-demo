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
