#!/usr/bin/env node
/**
 * Guard against hard-coded colour literals outside src/index.css (UI-019).
 *
 * Every colour lives in index.css as a design token (`--text-muted`, `--surface-2`, ...); a stylesheet or component
 * references it with `var(--token)`. A literal `#rgb` / `#rrggbb` / `#rrggbbaa`, or an
 * `rgb()` / `rgba()` / `hsl()` / `hsla()` call (alpha tints included: name them `--<base>-a<NN>`, see the README), in any other non-test .css/.ts/.tsx file
 * is a colour the theme cannot change and the contrast test (src/index.contrast.test.ts) cannot vouch for: add a
 * token to index.css (and name it by role) instead.
 *
 * Tests and Storybook demos are skipped (they assert on colours or never ship in the bundle). index.css is the one
 * place colour literals belong. ALLOWLIST holds files not yet converted: it is empty now and must only ever shrink.
 *
 * Fails (exit 1) on any hit. Run via `yarn lint:classes`.
 */
import { readdirSync, readFileSync, statSync } from 'node:fs';
import { join, relative, sep } from 'node:path';
import { fileURLToPath } from 'node:url';

const SRC = join(fileURLToPath(new URL('.', import.meta.url)), '..', 'src');

// Files (relative to src/, posix separators) allowed to keep hex colours until converted. Do not add to it.
export const ALLOWLIST = [];

// A hex colour: # then 3, 4, 6 or 8 hex digits that end the token (so #main, #1-col and #abcde are not colours).
const HEX = /#(?:[0-9a-fA-F]{8}|[0-9a-fA-F]{6}|[0-9a-fA-F]{3,4})(?![\w-])/g;

// A colour function call: rgb( rgba( hsl( hsla( (not part of a longer name), up to its closing paren.
const FUNC = /(?<![\w-])(?:rgba?|hsla?)\([^)]*\)?/gi;

/** Colour literals (hex and rgb/hsl calls) in `text` as `{ line, colour }`, ignoring block comments. */
export function findColours(text) {
    const blanked = text.replace(/\/\*[\s\S]*?\*\//g, (c) => c.replace(/[^\n]/g, ' '));
    const hits = [];
    blanked.split('\n').forEach((line, i) => {
        for (const m of line.matchAll(HEX)) hits.push({ line: i + 1, colour: m[0] });
        for (const m of line.matchAll(FUNC)) hits.push({ line: i + 1, colour: m[0] });
    });
    return hits;
}

function* walk(dir) {
    for (const entry of readdirSync(dir)) {
        const full = join(dir, entry);
        if (statSync(full).isDirectory()) yield* walk(full);
        else yield full;
    }
}

export function scanTree(root, allowlist = ALLOWLIST) {
    const violations = [];
    for (const file of walk(root)) {
        const rel = relative(root, file).split(sep).join('/');
        if (!/\.(css|tsx?)$/.test(rel) || rel === 'index.css') continue;
        if (/\.(test|stories)\.tsx?$/.test(rel) || allowlist.includes(rel)) continue;
        for (const { line, colour } of findColours(readFileSync(file, 'utf8'))) violations.push(`src/${rel}:${line}  hard-coded colour ${colour}`);
    }
    return violations;
}

/** Scans `root` (default: the real src/; the tests pass a tmp tree) and exits 1 on any hit. */
export function main(root = SRC) {
    const violations = scanTree(root);
    if (violations.length > 0) {
        console.error('✖ Hard-coded colour literals outside src/index.css:\n');
        console.error(violations.join('\n'));
        console.error(`\n${violations.length} violation(s). Use a design token from src/index.css (add one there if none fits).`);
        process.exit(1);
    }
    console.log('✓ No hard-coded colour literals outside index.css.');
}

// Run only when executed directly (not when imported by the unit test).
if (process.argv[1] && fileURLToPath(import.meta.url) === process.argv[1]) main(process.argv[2] ?? SRC);
