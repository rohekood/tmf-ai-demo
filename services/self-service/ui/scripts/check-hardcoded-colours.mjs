#!/usr/bin/env node
/**
 * Guard against hard-coded colour literals outside src/index.css (UI-019).
 *
 * Every colour lives in index.css as a design token (`--text-muted`, `--surface-2`, ...); a stylesheet or component
 * references it with `var(--token)`. In any other non-test .css/.ts/.tsx file these are colours the theme cannot change
 * and the contrast test (src/index.contrast.test.ts) cannot vouch for, so they fail the guard:
 *   - a hex literal `#rgb` / `#rrggbb` / `#rrggbbaa`;
 *   - an `rgb()` / `rgba()` / `hsl()` / `hsla()` / `hwb()` / `lab()` / `lch()` / `oklab()` / `oklch()` / `color()` call, on
 *     one line or several (alpha tints included: name them `--<base>-a<NN>`, see the README);
 *   - a named colour (`white`, `red`, ...) in a colour-bearing declaration (`color`, `background`, `border*`, `outline*`,
 *     `fill`, `stroke`, `box-shadow`, `text-shadow`, `caret-color`, ...) or in a custom-property value (`--x: red`) of a
 *     .css file. .ts/.tsx are not checked for
 *     names: there is no declaration to anchor on, and ordinary words would be false positives.
 * `transparent`, `currentColor`, `inherit`, `initial`, `unset` and `none` are keywords, not colours, and pass.
 * Add a token to index.css (named by role) instead.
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

// A colour function call: rgb( rgba( hsl( hsla( and the modern spaces hwb( lab( lch( oklab( oklch( color( (not part of a
// longer name, so color-mix( and var(--lab) pass), up to its closing paren. `[^)]` also matches newlines, so a call
// split over several lines is reported in full.
const FUNC = /(?<![\w-])(?:rgba?|hsla?|hwb|lab|lch|oklab|oklch|color)\([^)]*\)?/gi;

// CSS named colours. transparent, currentColor and the CSS-wide keywords (inherit, initial, unset, revert) are not colours
// the theme could change, so they are not listed.
const NAMED = (
    'aliceblue antiquewhite aqua aquamarine azure beige bisque black blanchedalmond blue blueviolet brown burlywood cadetblue ' +
    'chartreuse chocolate coral cornflowerblue cornsilk crimson cyan darkblue darkcyan darkgoldenrod darkgray darkgreen darkgrey ' +
    'darkkhaki darkmagenta darkolivegreen darkorange darkorchid darkred darksalmon darkseagreen darkslateblue darkslategray ' +
    'darkslategrey darkturquoise darkviolet deeppink deepskyblue dimgray dimgrey dodgerblue firebrick floralwhite forestgreen ' +
    'fuchsia gainsboro ghostwhite gold goldenrod gray green greenyellow grey honeydew hotpink indianred indigo ivory khaki lavender ' +
    'lavenderblush lawngreen lemonchiffon lightblue lightcoral lightcyan lightgoldenrodyellow lightgray lightgreen lightgrey ' +
    'lightpink lightsalmon lightseagreen lightskyblue lightslategray lightslategrey lightsteelblue lightyellow lime limegreen ' +
    'linen magenta maroon mediumaquamarine mediumblue mediumorchid mediumpurple mediumseagreen mediumslateblue mediumspringgreen ' +
    'mediumturquoise mediumvioletred midnightblue mintcream mistyrose moccasin navajowhite navy oldlace olive olivedrab orange ' +
    'orangered orchid palegoldenrod palegreen paleturquoise palevioletred papayawhip peachpuff peru pink plum powderblue purple ' +
    'rebeccapurple red rosybrown royalblue saddlebrown salmon sandybrown seagreen seashell sienna silver skyblue slateblue ' +
    'slategray slategrey snow springgreen steelblue tan teal thistle tomato turquoise violet wheat white whitesmoke yellow yellowgreen'
).split(' ');
const NAMED_WORD = new RegExp(`(?<![\\w#.$@-])(?:${NAMED.join('|')})(?![\\w(-])`, 'gi');

// A declaration whose property can carry a colour. Named colours are only looked for in these values, so a word such as
// `white` in `white-space: nowrap`, a selector or a font name is never a hit.
const COLOUR_DECL = /(?<![\w-])((?:--[\w-]+|color|background(?:-color|-image)?|border(?:-(?:top|right|bottom|left|block|inline)(?:-(?:start|end))?)?(?:-color)?|outline(?:-color)?|fill|stroke|box-shadow|text-shadow|caret-color|accent-color|column-rule(?:-color)?|text-decoration(?:-color)?|text-emphasis(?:-color)?|scrollbar-color|stop-color|flood-color|lighting-color)\s*:)([^;{}]*)/gi;

/** Offset-to-line lookup for `text`: the 1-based line holding offset `i`. */
function lineAt(text, i) {
    let line = 1;
    for (let k = 0; k < i; k++) if (text.charCodeAt(k) === 10) line++;
    return line;
}

/**
 * Colour literals in `text` as `{ line, colour }`, ignoring block comments: hex, rgb/hsl and the modern colour function
 * calls (whole text, so a multi-line call is one literal reported on its first line) and, when `named` is true (css
 * files), named colours inside colour-bearing declarations.
 */
export function findColours(text, { named = false } = {}) {
    const blanked = text.replace(/\/\*[\s\S]*?\*\//g, (c) => c.replace(/[^\n]/g, ' '));
    const hits = [];
    for (const m of blanked.matchAll(HEX)) hits.push({ at: m.index, colour: m[0] });
    for (const m of blanked.matchAll(FUNC)) hits.push({ at: m.index, colour: m[0] });
    if (named) {
        for (const d of blanked.matchAll(COLOUR_DECL)) {
            const base = d.index + d[1].length;
            // Blank url(...) and quoted strings (same length, so offsets hold) before looking for names.
            const value = d[2].replace(/url\([^)]*\)|"[^"]*"|'[^']*'/gi, (c) => c.replace(/[^\n]/g, ' '));
            for (const m of value.matchAll(NAMED_WORD)) hits.push({ at: base + m.index, colour: m[0] });
        }
    }
    return hits.sort((x, y) => x.at - y.at).map(({ at, colour }) => ({ line: lineAt(blanked, at), colour }));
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
        for (const { line, colour } of findColours(readFileSync(file, 'utf8'), { named: rel.endsWith('.css') })) violations.push(`src/${rel}:${line}  hard-coded colour ${colour}`);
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
