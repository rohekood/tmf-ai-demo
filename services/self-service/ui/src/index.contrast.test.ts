// WCAG AA regression guard for the design tokens (UI-006). jsdom does not compute colours, so
// this reads the real CSS: the token values come from `:root` in index.css, the button pairs from
// the `.btn-*` rules, and a scan over every stylesheet and .tsx inline style measures hard-coded text colours.
import { describe, expect, it } from 'vitest';
import { readdirSync, readFileSync } from 'node:fs';
import { join } from 'node:path';
// postcss is a declared devDependency (the same parser vite uses for these stylesheets).
import postcss, { CssSyntaxError, type ChildNode, type Container } from 'postcss';

// Read from disk: Vitest replaces imported CSS (including `?raw`) with an empty string.
const srcDir = __dirname;
const sheets: Record<string, string> = {};
for (const entry of readdirSync(srcDir, { recursive: true, encoding: 'utf8' })) {
    if (entry.endsWith('.css')) sheets[entry] = readFileSync(join(srcDir, entry), 'utf8');
}
const indexCss = sheets['index.css'];

// Every `--name: value;` of index.css, whatever the form of the value (hex, rgba(), var(), gradient, ...).
const tokens = new Map<string, string>();
for (const m of indexCss.matchAll(/^\s*(--[\w-]+):\s*([^;]+?)\s*;/gm)) tokens.set(m[1], m[2]);

export interface Rgba { r: number; g: number; b: number; a: number }

// Splits on a separator that is not inside parentheses: `a, rgba(1, 2, 3), var(--b, #fff)`.
function splitTop(s: string, sep = ','): string[] {
    const out: string[] = [];
    let depth = 0;
    let start = 0;
    for (let i = 0; i < s.length; i++) {
        if (s[i] === '(') depth++;
        else if (s[i] === ')') depth--;
        else if (s[i] === sep && depth === 0) { out.push(s.slice(start, i).trim()); start = i + 1; }
    }
    out.push(s.slice(start).trim());
    return out;
}

const KEYWORDS = new Set(['inherit', 'initial', 'unset', 'revert', 'revert-layer', 'currentcolor']);
const NAMED_COLOURS: Record<string, Rgba> = {
    white: { r: 255, g: 255, b: 255, a: 1 },
    black: { r: 0, g: 0, b: 0, a: 1 },
    transparent: { r: 0, g: 0, b: 0, a: 0 },
};

function channel(v: string, name: string): number {
    const n = v.endsWith('%') ? (Number(v.slice(0, -1)) * 255) / 100 : Number(v);
    if (!Number.isFinite(n)) throw new Error(`bad ${name} channel "${v}"`);
    return Math.min(255, Math.max(0, n));
}
function alphaOf(v: string | undefined): number {
    if (v === undefined) return 1;
    const n = v.endsWith('%') ? Number(v.slice(0, -1)) / 100 : Number(v);
    if (!Number.isFinite(n)) throw new Error(`bad alpha "${v}"`);
    return Math.min(1, Math.max(0, n));
}
function hslToRgba(h: number, s: number, l: number, a: number): Rgba {
    const k = (n: number) => (n + h / 30) % 12;
    const f = (n: number) => l - s * Math.min(l, 1 - l) * Math.max(-1, Math.min(k(n) - 3, 9 - k(n), 1));
    return { r: f(0) * 255, g: f(8) * 255, b: f(4) * 255, a };
}

// Parses every colour form a stylesheet can use as a plain colour: #rgb, #rgba, #rrggbb, #rrggbbaa, rgb()/rgba()
// (comma or space syntax, numbers or percentages), hsl()/hsla(), white/black/transparent, and var(--token[, fallback])
// of any of those, nested as deep as it goes. Returns null for the CSS-wide keywords and currentColor (no colour of
// their own). THROWS on anything else, so a colour form this guard cannot read fails the test instead of being
// skipped: that is the point.
export function parseColour(value: string, seen: string[] = []): Rgba | null {
    const v = value.trim().toLowerCase();
    if (KEYWORDS.has(v)) return null;
    if (NAMED_COLOURS[v]) return NAMED_COLOURS[v];
    const hex = /^#([0-9a-f]{3,4}|[0-9a-f]{6}|[0-9a-f]{8})$/.exec(v);
    if (hex) {
        const h = hex[1].length <= 4 ? [...hex[1]].map((c) => c + c).join('') : hex[1];
        const [r, g, b, a] = [0, 2, 4, 6].map((i) => (i < h.length ? parseInt(h.slice(i, i + 2), 16) : 255));
        return { r, g, b, a: a / 255 };
    }
    const fn = /^([a-z]+)\((.*)\)$/s.exec(v);
    if (fn) {
        const [, name, inner] = fn;
        if (name === 'var') {
            const [ref, ...fallback] = splitTop(inner);
            if (!/^--[\w-]+$/.test(ref)) throw new Error(`unreadable var() reference in "${value}"`);
            if (seen.includes(ref)) throw new Error(`circular var() ${[...seen, ref].join(' -> ')}`);
            // A defined token always wins; the fallback only renders for an undefined one.
            if (tokens.has(ref)) return parseColour(tokens.get(ref)!, [...seen, ref]);
            if (!fallback.length) throw new Error(`"${value}" references ${ref}, which is not a token of index.css, and has no fallback`);
            return parseColour(fallback.join(','), seen);
        }
        const parts = inner.split(/[\s,/]+/).filter(Boolean);
        if (name === 'rgb' || name === 'rgba') {
            if (parts.length !== 3 && parts.length !== 4) throw new Error(`unreadable colour "${value}"`);
            return { r: channel(parts[0], 'red'), g: channel(parts[1], 'green'), b: channel(parts[2], 'blue'), a: alphaOf(parts[3]) };
        }
        if (name === 'hsl' || name === 'hsla') {
            if (parts.length !== 3 && parts.length !== 4) throw new Error(`unreadable colour "${value}"`);
            const hue = Number(parts[0].replace(/deg$/, ''));
            const [s, l] = [parts[1], parts[2]].map((p) => Number(p.replace(/%$/, '')) / 100);
            if (![hue, s, l].every(Number.isFinite) || !/%$/.test(parts[1]) || !/%$/.test(parts[2])) throw new Error(`unreadable colour "${value}"`);
            return hslToRgba(((hue % 360) + 360) % 360, s, l, alphaOf(parts[3]));
        }
    }
    throw new Error(`cannot read the colour "${value}": use #hex, rgb(), hsl(), white, black or a var() of those`);
}

const toHex = ({ r, g, b }: Rgba): string => `#${[r, g, b].map((c) => Math.round(c).toString(16).padStart(2, '0')).join('')}`;

// `top` painted over the opaque `under`.
function blend(top: Rgba, under: Rgba): Rgba {
    const mix = (t: number, u: number) => t * top.a + u * (1 - top.a);
    return { r: mix(top.r, under.r), g: mix(top.g, under.g), b: mix(top.b, under.b), a: 1 };
}

function resolve(value: string): string {
    const c = parseColour(value);
    expect(c, `"${value}" is not a colour`).not.toBeNull();
    expect(c!.a, `"${value}" is translucent`).toBe(1);
    return toHex(c!);
}

function declaration(selector: string, property: string): string {
    const esc = selector.replace(/[.*+?^${}()|[\]\\-]/g, '\\$&');
    const rule = new RegExp(`(?:^|\\n)${esc}\\s*\\{([^}]*)\\}`).exec(indexCss);
    expect(rule, `rule ${selector} not found in index.css`).not.toBeNull();
    const decl = new RegExp(`(?:^|[;\\s])${property}:\\s*([^;]+);`).exec(rule![1]);
    expect(decl, `${selector} has no ${property}`).not.toBeNull();
    return decl![1];
}

function luminance(hex: string): number {
    const [r, g, b] = [1, 3, 5].map((i) => parseInt(hex.slice(i, i + 2), 16) / 255)
        .map((c) => (c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4));
    return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}

export function contrast(a: string, b: string): number {
    const [hi, lo] = [luminance(a), luminance(b)].sort((x, y) => y - x);
    return (hi + 0.05) / (lo + 0.05);
}

const SURFACES = ['--bg-app', '--bg-app-2', '--surface', '--surface-2', '--surface-3', '--surface-input'];

describe('contrast helper', () => {
    it('matches the WCAG reference values', () => {
        expect(contrast('#000000', '#ffffff')).toBeCloseTo(21, 5);
        expect(contrast('#777777', '#ffffff')).toBeCloseTo(4.48, 2);
        expect(resolve('#fff')).toBe('#ffffff');
    });
});

// --text-faint is deliberately weaker: only the page and input backgrounds (placeholders, hints).
// The surfaces each text token is guaranteed on. A `color: var(--token)` of one of these is covered by the token
// tests below; any OTHER token used as text (--danger, --success, --warning, --info, --primary, ...) is measured
// by the scan further down, because a brand colour that is fine as a fill is often below 4.5:1 as text.
const TEXT_TOKENS: Record<string, string[]> = {
    '--text': SURFACES,
    '--text-muted': SURFACES,
    '--primary-text': ['--bg-app', '--bg-app-2', '--surface', '--surface-input'],
    '--primary-text-hover': SURFACES,
    '--text-faint': ['--bg-app', '--bg-app-2', '--surface-input'],
    '--danger-text': SURFACES,
};

describe('text tokens reach WCAG AA (4.5:1) on the surfaces they sit on', () => {
    for (const [fg, surfaces] of Object.entries(TEXT_TOKENS)) {
        for (const bg of surfaces) {
            it(`${fg} on ${bg}`, () => {
                expect(contrast(resolve(`var(${fg})`), resolve(`var(${bg})`))).toBeGreaterThanOrEqual(4.5);
            });
        }
    }

    it('the accent tokens that are NOT text colours stay out of TEXT_TOKENS (they fail somewhere, so the scan must see them)', () => {
        // --danger is 4.48:1 on --surface and 3.98:1 on --surface-2: as text it is a defect, which the scan
        // below reports for any `color: var(--danger)`.
        expect(contrast(resolve('var(--danger)'), resolve('var(--surface)'))).toBeLessThan(4.5);
        expect(contrast(resolve('var(--danger)'), resolve('var(--surface-2)'))).toBeLessThan(4.5);
        expect(Object.keys(TEXT_TOKENS)).not.toContain('--danger');
    });
});

// Toasts follow the theme tokens (the app has one theme, the dark one: there is no light token set to follow). The error
// toast is tinted with --danger-surface, the opaque --danger-soft over --surface-2.
describe('toast colours', () => {
    const toastCss = sheets['design-system/components/common/Toast.css'];
    const ruleOf = (selector: string) => {
        const esc = selector.replace(/[.*+?^${}()|[\]\\:-]/g, '\\$&');
        const m = new RegExp(`(?:^|\\n)${esc}\\s*\\{([^}]*)\\}`).exec(toastCss);
        expect(m, `${selector} not found in Toast.css`).not.toBeNull();
        return m![1];
    };
    const decl = (selector: string, property: string) => {
        const m = new RegExp(`(?:^|[;\\s])${property}:\\s*([^;]+);`).exec(ruleOf(selector));
        expect(m, `${selector} has no ${property}`).not.toBeNull();
        return m![1].trim();
    };
    const hex = (v: string) => toHex(parseColour(v)!);

    it('--danger-surface is --danger-soft blended over --surface-2 (so the tint cannot drift from its tokens)', () => {
        const blended = blend(parseColour('var(--danger-soft)')!, parseColour('var(--surface-2)')!);
        const actual = parseColour('var(--danger-surface)')!;
        expect(actual.a).toBe(1);
        for (const k of ['r', 'g', 'b'] as const) expect(Math.abs(actual[k] - blended[k]), k).toBeLessThanOrEqual(1);
    });

    it('paints from tokens, with no hard-coded white or grey', () => {
        expect(decl('.toast', 'background')).toBe('var(--surface-2)');
        expect(decl('.toast--error', 'background')).toBe('var(--danger-surface)');
        expect(toastCss).not.toMatch(/#[0-9a-f]{3,8}\b|\bwhite\b/i);
    });

    // A kind may restyle a part (the error toast tints its message and close button); the part's own rule is read first.
    const partDecl = (kind: string, part: string, property: string, state = '') => {
        try { return decl(`.toast--${kind} ${part}${state}`, property); } catch { return decl(`${part}${state}`, property); }
    };
    const fills: Array<[string, string]> = [['success', '--surface-2'], ['info', '--surface-2'], ['error', '--danger-surface']];
    for (const [kind, fill] of fills) {
        it(`toast--${kind}: message, close button and icon reach WCAG AA on ${fill}`, () => {
            const bg = hex(`var(${fill})`);
            expect(contrast(hex(partDecl(kind, '.toast-message', 'color')), bg), 'message').toBeGreaterThanOrEqual(4.5);
            expect(contrast(hex(partDecl(kind, '.toast-close', 'color')), bg), 'close').toBeGreaterThanOrEqual(4.5);
            expect(contrast(hex(decl(`.toast--${kind} .toast-icon`, 'color')), bg), 'icon').toBeGreaterThanOrEqual(3);
            const hoverBg = hex(partDecl(kind, '.toast-close', 'background-color', ':hover'));
            expect(contrast(hex(partDecl(kind, '.toast-close', 'color', ':hover')), hoverBg), 'close:hover').toBeGreaterThanOrEqual(4.5);
            // The hovered close button is a button-sized fill on the toast: it must show against it, and (3:1 icon rule) so must its glyph.
            expect(hoverBg, 'close:hover fill differs from the toast fill').not.toBe(bg);
        });
    }

    // The focus ring is drawn on the toast fill (1.4.11 non-text, 3:1). The global --primary ring is 2.94:1 on --danger-surface.
    it('the toast close button focus ring is a token and reaches 3:1 on every toast fill', () => {
        const ring = decl('.toast-close:focus-visible', 'outline-color');
        expect(ring).toMatch(/^var\(--[a-z-]+\)$/);
        for (const [kind, fill] of fills) {
            expect(contrast(hex(ring), hex(`var(${fill})`)), `ring on toast--${kind}`).toBeGreaterThanOrEqual(3);
        }
        // The reason for the override: the global ring colour fails on the error fill.
        expect(contrast(hex('var(--primary)'), hex('var(--danger-surface)'))).toBeLessThan(3);
    });

    it('the error toast tints its close button: hover fill is --danger-surface-hover, not the slate --surface-3', () => {
        expect(decl('.toast--error .toast-close:hover', 'background-color')).toBe('var(--danger-surface-hover)');
        expect(decl('.toast-close:hover', 'background-color')).toBe('var(--surface-3)');
        const blended = blend(parseColour('var(--danger-soft)')!, parseColour('var(--danger-surface)')!);
        const actual = parseColour('var(--danger-surface-hover)')!;
        expect(actual.a).toBe(1);
        for (const k of ['r', 'g', 'b'] as const) expect(Math.abs(actual[k] - blended[k]), k).toBeLessThanOrEqual(1);
    });

    it('the error toast and .alert-danger share one text treatment: --danger-text-strong, from the token, not a hex', () => {
        expect(decl('.toast--error .toast-message', 'color')).toBe('var(--danger-text-strong)');
        const alertRule = /\.alert-danger\s*\{([^}]*)\}/.exec(indexCss)![1];
        expect(/(?:^|[;\s])color:\s*([^;]+?)\s*;/.exec(alertRule)![1]).toBe('var(--danger-text-strong)');
    });

    it('the error toast is told apart from the plain one: tinted fill, red edge and outline', () => {
        expect(hex(decl('.toast--error', 'background'))).not.toBe(hex(decl('.toast', 'background')));
        expect(decl('.toast--error', 'border-left-color')).toBe('var(--danger)');
        expect(decl('.toast--error', 'border-color')).toBe('var(--danger-border)');
        // The tint reads against the plain toast and the page it floats over (non-text, 1.4.11 does not need it, but it must show).
        expect(contrast(hex('var(--danger-surface)'), hex('var(--surface-2)'))).toBeGreaterThan(1.05);
    });
});

describe('.alert-danger and the error toast: --danger-text-strong on every tint it sits on', () => {
    const strong = resolve('var(--danger-text-strong)');
    it('.alert-danger: the translucent --danger-soft tint over each base surface and raised surface', () => {
        for (const surface of ['--bg-app', '--bg-app-2', '--surface', '--surface-2', '--surface-3', '--surface-input']) {
            const bg = toHex(blend(parseColour('var(--danger-soft)')!, parseColour(`var(${surface})`)!));
            expect(contrast(strong, bg), `on the tint over ${surface}`).toBeGreaterThanOrEqual(4.5);
        }
    });
    it('the error toast: on --danger-surface and on its hovered close button', () => {
        expect(contrast(strong, resolve('var(--danger-surface)'))).toBeGreaterThanOrEqual(4.5);
        expect(contrast(strong, resolve('var(--danger-surface-hover)'))).toBeGreaterThanOrEqual(4.5);
    });
});

describe('non-text tokens reach 3:1 against the card surface', () => {
    it('--text-faint (disabled-button outline, status dot)', () => {
        expect(contrast(resolve('var(--text-faint)'), resolve('var(--surface)'))).toBeGreaterThanOrEqual(3);
    });
});

describe('filled buttons reach 4.5:1 for their label', () => {
    const pairs: Array<[string, string, string]> = [
        ['.btn-primary', 'background', 'color'],
        ['.btn-primary:hover:not(:disabled)', 'background', 'color'],
        ['.btn-success', 'background', 'color'],
        ['.btn-success:hover:not(:disabled)', 'background', 'color'],
        ['.btn-danger', 'background', 'color'],
        ['.btn-danger:hover:not(:disabled)', 'background', 'color'],
    ];
    for (const [selector, bgProp, fgProp] of pairs) {
        it(selector, () => {
            const bg = resolve(declaration(selector, bgProp));
            // :hover rules that only change the background inherit the label colour of the base rule.
            const base = selector.replace(':hover:not(:disabled)', '');
            let fg: string;
            try { fg = resolve(declaration(selector, fgProp)); } catch { fg = resolve(declaration(base, fgProp)); }
            expect(contrast(fg, bg)).toBeGreaterThanOrEqual(4.5);
        });
    }
});

describe('no text colour that fails contrast', () => {
    // Every `color` declaration in a stylesheet or a .tsx inline style is measured against the background it sits
    // on, so a new low-contrast grey fails here whatever its form. Scope, on purpose:
    //  - only the `color` property: borders, outlines, fills, backgrounds and shadows are non-text colours with a
    //    3:1 rule of their own (see the token tests above) and would be false positives at 4.5:1;
    //  - `var(--token)` of a TEXT_TOKENS token is covered by the token tests above; every other token (--danger,
    //    --success, ...) and every literal is measured here;
    //  - every colour form is read (hex incl. 8 digits, rgb()/rgba(), hsl()/hsla(), white/black, var() with nested
    //    or function fallbacks, tokens that are rgba()); anything else THROWS, so an unreadable colour fails the run
    //    instead of passing silently;
    //  - a rule whose selector names an icon (every selector of the rule: `...-icon`, `.icon-btn...`) styles a glyph, a graphical object
    //    (WCAG 1.4.11), so it needs 3:1 instead of 4.5:1;
    //  - the background is the rule's own `background` (a translucent one, rgba or alpha hex, is blended over every
    //    surface the text can sit on), else a table entry for a background set by a parent rule (BACKGROUND_OF), else
    //    every base surface (page, card, input) at its worst, plus the raised surfaces the rule is listed for in
    //    RAISED_SURFACE_TEXT. A gradient or image background is not a flat colour and counts as "no own background".
    const BASE_SURFACES = ['--bg-app', '--bg-app-2', '--surface', '--surface-input'];
    // Text whose background comes from another rule or element: key `<file>|<selector or colour>` -> colour.
    const BACKGROUND_OF: Record<string, string> = {
        // The toast icons colour a glyph with a token that is not a text token, on the toast's own background:
        // --surface-2 (success, info) or --danger-surface (error).
        'design-system/components/common/Toast.css|.toast--success .toast-icon': 'var(--surface-2)',
        'design-system/components/common/Toast.css|.toast--info .toast-icon': 'var(--surface-2)',
        // The dev-login dialog card is white (--on-solid); the error line is a child.
        'auth/LocalAuthProvider.css|.dev-login__error': '#ffffff',
        'auth/LocalAuthProvider.css|.dev-login__title': '#ffffff',
    };
    // Rules without a background of their own whose text ALSO sits on --surface-2 / --surface-3 (a hovered or
    // selected row, a raised panel, a table header over a card), on top of the base surfaces. Listed one by one so
    // the raised surfaces are not a blanket exclusion: a text rule that sits there and is not listed is a gap in this
    // table, one that is listed is measured on the surfaces named.
    // Known limitation, not derived: which surface a text rule sits on depends on the DOM ancestry (a .tsx decides
    // which element is nested in which card), and a stylesheet scan only sees selectors. Deriving it from the CSS
    // alone would guess (a descendant selector is not the ancestry) and either flag false positives or silently
    // miss real ones. So a NEW text rule that sits on --surface-2/--surface-3 stays measured on the base surfaces only
    // until someone lists it here; the rendered pixels are covered per scenario by the smoke run's expectContrast.
    const RAISED_SURFACE_TEXT: Record<string, string[]> = {
        // The party icon circles sit in .party-picker-card, `background: var(--surface-2)`; their tint is blended over it.
        'features/parties/components/PartyPicker.css|.party-icon-circle': ['--surface-2'],
        'features/parties/components/PartyPicker.css|.party-icon-circle.individual': ['--surface-2'],
        'features/parties/components/PartyPicker.css|.party-icon-circle.organization': ['--surface-2'],
        // The category picker items sit in .picker-dropdown, `background: #1e293b` (= --surface-2); the hover tint
        // is measured on --surface-3 as the worst case.
        'features/catalog/components/CategoryPicker.css|.picker-item': ['--surface-2', '--surface-3'],
    };

    const where = (file: string, selector: string) => `${file}|${selector}`;
    const read = (what: string, f: () => Rgba | null): Rgba | null => {
        try { return f(); } catch (e) { throw new Error(`${what}: ${(e as Error).message}`); }
    };
    // A lone `var(--token)` is looked through to the token's value (--accent-grad is a gradient, not a flat colour).
    const isGradientOrImage = (v: string): boolean => {
        const ref = /^var\(\s*(--[\w-]+)\s*\)$/i.exec(v.trim());
        if (ref && tokens.has(ref[1])) return isGradientOrImage(tokens.get(ref[1])!);
        return /gradient\(|url\(|image-set\(|^none$/i.test(v.trim());
    };

    interface TextColour { file: string; where: string; raw: string; colour: Rgba; background: Rgba | null; under: Rgba | null; icon: boolean }
    // `body` is a declaration list (`a: b; c: d`).
    function textColours(file: string, selector: string, body: string, icon: boolean): TextColour[] {
        const decls = new Map<string, string>();
        for (const d of body.split(/[;,]\s*(?=[a-zA-Z-]+\s*:)/)) {
            const i = d.indexOf(':');
            if (i > 0) decls.set(d.slice(0, i).trim().toLowerCase(), d.slice(i + 1).replace(/!\s*important/i, '').replace(/;\s*$/, '').trim());
        }
        const value = decls.get('color');
        if (!value) return [];
        const ref = /^var\(\s*(--[\w-]+)\s*(?:,[\s\S]*)?\)$/i.exec(value);
        if (ref && tokens.has(ref[1]) && ref[1] in TEXT_TOKENS) return []; // covered by the token tests
        const what = `${file}: ${selector}`;
        const colour = read(`${what}: color`, () => parseColour(value));
        if (!colour) return []; // inherit / currentColor: no colour of its own
        const rawBg = decls.get('background') ?? decls.get('background-color');
        const own = rawBg && !isGradientOrImage(rawBg) ? read(`${what}: background`, () => parseColour(rawBg)) : null;
        const table = BACKGROUND_OF[where(file, selector)] ?? BACKGROUND_OF[where(file, value.trim().toLowerCase())];
        const under = table ? parseColour(table) : null;
        // A BACKGROUND_OF entry is the opaque colour behind a rule that has none (or a translucent one) of its own.
        return [{ file, where: selector, raw: value, colour, background: own ?? under, under, icon }];
    }

    function scan(): TextColour[] {
        const found: TextColour[] = [];
        for (const [file, css] of Object.entries(sheets)) {
            for (const m of stripCommentsAndStrings(css).matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
                const selector = m[1].trim().replace(/\s+/g, ' ');
                found.push(...textColours(file, selector, m[2], selector.split(',').every((s) => /icon/i.test(s))));
            }
        }
        for (const entry of readdirSync(srcDir, { recursive: true, encoding: 'utf8' })) {
            if (!/\.tsx$/.test(entry) || /\.(test|stories)\.tsx$/.test(entry)) continue;
            const src = readFileSync(join(srcDir, entry), 'utf8');
            // style={{ a: 'x', color: '#111' }}: object literals, converted to a declaration list.
            for (const m of src.matchAll(/style=\{\{([^{}]*)\}\}/g)) {
                const body = m[1].replace(/(\w+)\s*:\s*(?:'([^']*)'|"([^"]*)"|[^,]+)/g, (_all, k: string, a?: string, b?: string) => {
                    const v = a ?? b ?? _all.slice(_all.indexOf(':') + 1).trim();
                    return `${k.replace(/[A-Z]/g, (c) => `-${c.toLowerCase()}`)}: ${v};`;
                });
                found.push(...textColours(entry, '(inline style)', body, false));
            }
        }
        return found;
    }

    // The flat colours the text of `t` can end up on: its own opaque background, a translucent own background
    // blended over each surface, or the surfaces themselves.
    function backgroundsOf(t: TextColour): Rgba[] {
        if (t.background && t.background.a === 1) return [t.background];
        const names = [...BASE_SURFACES, ...(RAISED_SURFACE_TEXT[where(t.file, t.where)] ?? [])];
        const surfaces = t.under ? [t.under] : names.map((n) => parseColour(`var(${n})`)!);
        return surfaces.map((surface) => (t.background ? blend(t.background, surface) : surface));
    }

    const failing = (all: TextColour[]) => all.flatMap((t) => {
        const worst = Math.min(...backgroundsOf(t).map((bg) => contrast(toHex(blend(t.colour, bg)), toHex(bg))));
        const need = t.icon ? 3 : 4.5;
        return worst < need ? [`${t.file}: ${t.where} ${t.raw} is ${worst.toFixed(2)}:1, needs ${need}:1`] : [];
    });

    it('every text colour in the stylesheets and .tsx inline styles reaches 4.5:1 (icons 3:1)', () => {
        const all = scan();
        expect(Object.keys(sheets).length).toBeGreaterThan(10);
        expect(all.length).toBeGreaterThan(50);
        // (No .tsx inline style carries a colour any more: UI-019 moved them all to classes, and check-hardcoded-colours.mjs keeps hex out.)
        expect(failing(all)).toEqual([]);
    });

    it('every BACKGROUND_OF and RAISED_SURFACE_TEXT entry still names a rule the scan reads', () => {
        const all = scan();
        const keys = new Set(all.flatMap((t) => [where(t.file, t.where), where(t.file, t.raw.trim().toLowerCase())]));
        const stale = [...Object.keys(BACKGROUND_OF), ...Object.keys(RAISED_SURFACE_TEXT)].filter((k) => !keys.has(k));
        expect(stale).toEqual([]);
        for (const surfaces of Object.values(RAISED_SURFACE_TEXT)) for (const s of surfaces) expect(tokens.has(s), s).toBe(true);
    });

    it('.dev-login__title sets its own dark colour (the dark theme\'s near-white h2 is unreadable on the white card)', () => {
        const title = scan().find((t) => t.file === 'auth/LocalAuthProvider.css' && t.where === '.dev-login__title');
        expect(title, 'the .dev-login__title rule has no colour of its own').toBeDefined();
        expect(title!.under).toEqual(parseColour('#ffffff'));
        expect(failing([title!])).toEqual([]);
    });

    it('the scan flags low-contrast text, honours an own background, and ignores non-text colours', () => {
        const css = (body: string) => textColours('x.css', '.a', body, false);
        expect(failing(css('color: #64748b;'))).toHaveLength(1);
        expect(failing(css('color: #777; font-size: 1px'))).toHaveLength(1);
        expect(failing(css('color: #64748b;background: #ffffff'))).toEqual([]);
        expect(failing(css('color: #fff; background: var(--text)'))).toHaveLength(1);
        expect(failing(css('color: #64748b; background: var(--accent-grad)'))).toHaveLength(1); // a gradient token is no flat background: measured on the surfaces
        expect(failing(css('color: white;'))).toEqual([]);
        expect(failing(css('border-color: #64748b; background-color: #64748b; outline-color: #64748b; fill: #64748b;'))).toEqual([]);
        expect(failing(css('color: var(--text-faint);'))).toEqual([]);
        expect(failing(css('color: var(--nope, #64748b);'))).toHaveLength(1);
        expect(failing(css('color: var(--nope, #64748b); background: #fff'))).toEqual([]);
        expect(failing(css('color: var(--text-faint, #000);'))).toEqual([]); // a defined token wins over the fallback
        expect(failing(css('color: inherit;'))).toEqual([]);
        expect(failing(textColours('x.css', '.a-icon', 'color: #ef4444;', true))).toEqual([]);
        expect(failing(textColours('x.css', '.a-icon', 'color: #475569;', true))).toHaveLength(1);
    });

    it('a token that is not a text token is measured as text: color: var(--danger) fails (UI-006)', () => {
        const css = (body: string) => textColours('x.css', '.a', body, false);
        expect(failing(css('color: var(--danger);'))).toHaveLength(1); // 4.48:1 on --surface, 3.98:1 on --surface-2
        expect(failing(css('color: var(--danger-text);'))).toEqual([]);
        expect(failing(css('color: var(--danger, #fff);'))).toHaveLength(1); // the token wins, not the fallback
    });

    it('reads every colour form, and THROWS on one it cannot read instead of skipping it', () => {
        const css = (body: string) => textColours('x.css', '.a', body, false);
        // Each of these is a real, readable, low-contrast text colour on the dark surfaces.
        for (const low of ['rgb(100, 116, 139)', 'rgb(100 116 139)', 'rgba(100,116,139,1)', 'rgb(39% 45.5% 54.5%)', 'hsl(215, 16%, 47%)',
            'hsl(215deg 16% 47%)', 'hsla(215, 16%, 47%, 1)', '#64748bff', '#64748b', '#678', 'rgba(255, 255, 255, 0.3)', 'black', '#0008']) {
            expect(failing(css(`color: ${low};`)), low).toHaveLength(1);
        }
        // Readable and fine.
        for (const ok of ['rgb(255, 255, 255)', 'hsl(0, 0%, 100%)', '#ffffffff', '#fffe', 'rgba(255 255 255 / 90%)', 'var(--a, var(--b, white))', 'currentColor']) {
            expect(failing(css(`color: ${ok};`)), ok).toEqual([]);
        }
        // Forms the guard cannot read: loud, with the file and rule in the message.
        for (const unknown of ['gray', 'rebeccapurple', 'hwb(0 0% 0%)', 'color-mix(in srgb, red, blue)', 'oklch(0.5 0.1 200)', 'rgb(1, 2)', 'rgb(a, b, c)',
            '#12', '#12345', 'var(--nope)', 'var(--nope, gray)', 'var(--a, var(--nope))', 'light-dark(#fff, #000)', 'hsl(1, 2, 3)']) {
            expect(() => css(`color: ${unknown};`), unknown).toThrow(/x\.css: \.a: color/);
        }
        expect(() => css('color: #fff; background: gray;')).toThrow(/x\.css: \.a: background/);
    });

    it('reads var() fallbacks: nested, function-valued, and a defined token that is not a hex colour', () => {
        const css = (body: string) => textColours('x.css', '.a', body, false);
        expect(failing(css('color: var(--nope, var(--also-nope, #777));'))).toHaveLength(1);
        expect(failing(css('color: var(--nope, rgba(100, 116, 139, 1));'))).toHaveLength(1);
        expect(failing(css('color: var(--nope, rgb(100, 116, 139));'))).toHaveLength(1);
        expect(failing(css('color: var(--nope, var(--text));'))).toEqual([]); // fallback resolves through a token
        // --primary-soft is defined as rgba(), not hex: the token wins, so the #fff fallback must NOT be what is measured.
        expect(failing(css('color: var(--primary-soft, #fff);'))).toHaveLength(1);
        expect(failing(css('color: var(--danger-text, var(--nope));'))).toEqual([]);
        expect(parseColour('var(--primary-soft, #fff)')).toEqual({ r: 99, g: 102, b: 241, a: 0.14 });
        expect(parseColour('var(--bg-app)')).toEqual({ r: 11, g: 17, b: 32, a: 1 });
        expect(() => parseColour('var(--loop-a)', ['--loop-a'])).toThrow(/circular/);
    });

    it('blends a translucent background over the surfaces instead of ignoring the tint', () => {
        const css = (body: string) => textColours('x.css', '.a', body, false);
        // The same text on a tint of its own colour is measured on the BLENDED colour: opaque would say 5+:1.
        expect(failing(css('color: #fb7185; background: rgba(251, 113, 133, 0.9);'))).toHaveLength(1);
        expect(failing(css('color: #fb7185; background: var(--danger-soft);'))).toEqual([]);
        expect(failing(css('color: #fb7185; background-color: #fb718580;'))).toHaveLength(1); // 8-digit hex tint
        expect(failing(css('color: #fb7185; background: transparent;'))).toEqual([]); // transparent = the surface itself
        expect(failing(css('color: #fb7185; background: linear-gradient(#fff, #eee);'))).toEqual([]); // not flat: the surfaces
        expect(failing(css('color: rgba(255, 255, 255, 0.4);'))).toHaveLength(1); // translucent TEXT is blended too
        const blended = blend(parseColour('rgba(239, 68, 68, 0.1)')!, parseColour('var(--surface)')!);
        expect(toHex(blended)).toBe('#2c2335');
    });

    it('measures a rule listed in RAISED_SURFACE_TEXT on --surface-2 / --surface-3 as well', () => {
        // #8393ab reaches 4.5:1 on the base surfaces but not on --surface-3.
        const t = textColours('x.css', '.row-label', 'color: #8393ab;', false);
        expect(failing(t)).toEqual([]);
        const raised = textColours('x.css', '.row-label', 'color: #8393ab;', false);
        RAISED_SURFACE_TEXT['x.css|.row-label'] = ['--surface-3'];
        try { expect(failing(raised)).toHaveLength(1); } finally { delete RAISED_SURFACE_TEXT['x.css|.row-label']; }
    });
});

describe('shared button styles live in index.css', () => {
    it('no page stylesheet redefines .btn-icon or .btn-sm', () => {
        const offenders = Object.entries(sheets)
            .filter(([file, css]) => file !== 'index.css' && /\.btn-(icon|sm)\b(?!-)/.test(css))
            .map(([file]) => file);
        expect(offenders).toEqual([]);
    });

    it('no page stylesheet defines a button variant class, so a variant looks the same on every route', () => {
        // Page CSS loads with its route chunk and is global: an override of .btn-danger in one page's sheet
        // changed every danger button once that route had been visited. The tree-row disclosure toggle
        // (.btn-icon-toggle) is a different widget and stays page-local.
        const variant = /\.btn-(?:primary|secondary|ghost|success|danger|link|outline[\w-]*|icon(?!-toggle)[\w-]*)(?![\w-])/;
        const offenders = Object.entries(sheets)
            .filter(([file, css]) => file !== 'index.css' && variant.test(css))
            .map(([file]) => file);
        expect(offenders).toEqual([]);
    });

    it('the .btn-icon rules use colour tokens, not hard-coded colours', () => {
        const rules = [...indexCss.matchAll(/(?:^|\n)(\.btn-icon[^{]*)\{([^}]*)\}/g)];
        expect(rules.length).toBeGreaterThanOrEqual(4);
        for (const [, selector, body] of rules) {
            expect(body, selector).not.toMatch(/#[0-9a-fA-F]{3,6}\b/);
        }
    });
});

// ---- UI-010: shared form-control styles and the input focus indicator ----------------------------
// The selector list of the shared control rule: every text-entry <input type> the app renders must be
// in it, or the field falls back to the browser's white box on the dark theme (type="tel" once did).
const controlRule = /(?:^|\n)(\.input,[^{]*)\{/.exec(indexCss);
const controlSelectors = (controlRule?.[1] ?? '').split(',').map((s) => s.trim());
const TEXT_ENTRY_TYPES = ['text', 'email', 'number', 'search', 'password', 'url', 'tel', 'date', 'time', 'datetime-local', 'month', 'week'];
// <input type> values that are not text-entry controls: they keep their own look.
const NON_TEXT_TYPES = new Set(['button', 'submit', 'reset', 'checkbox', 'radio', 'hidden', 'file', 'range', 'color', 'image']);

describe('shared form-control styles (UI-010)', () => {
    it('the shared rule exists and styles .input, .select, .textarea, select and textarea', () => {
        expect(controlRule).not.toBeNull();
        for (const s of ['.input', '.select', '.textarea', 'select', 'textarea']) expect(controlSelectors).toContain(s);
    });

    for (const type of TEXT_ENTRY_TYPES) {
        it(`input[type="${type}"] shares the form-control styles`, () => {
            expect(controlSelectors).toContain(`input[type="${type}"]`);
        });
    }

    it('every literal <input type> in the app source is either listed or a non-text control', () => {
        const used = new Set<string>();
        for (const entry of readdirSync(srcDir, { recursive: true, encoding: 'utf8' })) {
            if (!/\.tsx$/.test(entry) || /\.(test|stories)\.tsx$/.test(entry)) continue;
            const src = readFileSync(join(srcDir, entry), 'utf8');
            for (const tag of src.matchAll(/<input\b[^>]*?\btype="([\w-]+)"/g)) used.add(tag[1]);
        }
        expect(used.size).toBeGreaterThan(3);
        const unstyled = [...used].filter((t) => !NON_TEXT_TYPES.has(t) && !controlSelectors.includes(`input[type="${t}"]`));
        expect(unstyled).toEqual([]);
    });
});

// Masks comments and the contents of string literals in one linear pass and returns two strings of the same
// length as the input: `structure` (comments blanked, string contents replaced by `_`, quotes kept) is what rules
// are located and matched in, and `text` (comments blanked, strings intact) is what a failure message quotes, so a
// reported selector reads `[data-x="a"]:focus`, not `[data-x=""]:focus`. Strings are scanned so that a `/*` inside
// one (content: "/*") does not start a comment that swallows the following rules, and a brace or `;` inside one
// does not split a rule. An unterminated comment blanks the rest; an unterminated string ends at the line end.
function maskCss(css: string): { structure: string; text: string } {
    const structure: string[] = [];
    const text: string[] = [];
    for (let i = 0; i < css.length;) {
        const c = css[i];
        if (c === '/' && css[i + 1] === '*') {
            const close = css.indexOf('*/', i + 2);
            const end = close < 0 ? css.length : close + 2;
            const blank = ' '.repeat(end - i);
            structure.push(blank);
            text.push(blank);
            i = end;
        } else if (c === '"' || c === "'") {
            let j = i + 1;
            while (j < css.length && css[j] !== c && css[j] !== '\n') j += css[j] === '\\' ? 2 : 1;
            j = Math.min(j, css.length);
            const closed = css[j] === c;
            const end = closed ? j + 1 : j;
            structure.push(c, '_'.repeat(j - i - 1), closed ? c : '');
            text.push(css.slice(i, end));
            i = end;
        } else {
            structure.push(c);
            text.push(c);
            i++;
        }
    }
    return { structure: structure.join(''), text: text.join('') };
}

// Comments blanked and string contents replaced by `_` (the structural view of the sheet).
const stripCommentsAndStrings = (css: string): string => maskCss(css).structure;

// A CSS zero length: 0, 0px, 0.0em, 00rem ...
const ZERO_LENGTH = /^[+-]?0+(?:\.0+)?[a-z%]*$/;

// `calc(0px)`, `calc(0)` and a bare `(0px)` (also nested: `calc((0px))`) are the zero they wrap. Not folded:
// arithmetic (`calc(1px - 1px)`, `calc(0px + 0px)`) and `var()`.
function unwrapZeroCalc(value: string): string {
    const wrapped = /(?<![\w-])(?:calc)?\(\s*([+-]?0+(?:\.0+)?[a-z%]*)\s*\)/g;
    for (let prev = ''; prev !== value;) { prev = value; value = value.replace(wrapped, '$1'); }
    return value;
}

// True for a declaration that removes the outline: outline-style none, outline-width zero, or an `outline`
// shorthand with a `none` style or a zero width among its tokens (`none`, `0`, `0 none`, `none 0`, `0 solid red`,
// `red none 2px`), with or without !important, in any letter case. Parenthesised groups (`rgb(0 0 0)`) are
// collapsed first so a colour's `0` is not read as a width. Limits: a custom property (`outline: var(--x)`) is not
// resolved, and neither is `outline: inherit` or a rule that is overridden further down the cascade.
function dropsOutline(declaration: string): boolean {
    const colon = declaration.indexOf(':');
    if (colon < 0) return false;
    const prop = declaration.slice(0, colon).trim().toLowerCase();
    const value = declaration.slice(colon + 1).replace(/!\s*important\s*$/i, '').trim().toLowerCase();
    const tokens = unwrapZeroCalc(value).replace(/\([^)]*\)/g, '()').split(/\s+/);
    if (prop === 'outline') return tokens.some((t) => t === 'none' || ZERO_LENGTH.test(t));
    if (prop === 'outline-style') return tokens.length === 1 && tokens[0] === 'none';
    if (prop === 'outline-width') return tokens.length === 1 && ZERO_LENGTH.test(tokens[0]);
    return false;
}

// `:not(...)` (one level of nesting allowed) selects the elements that are NOT focused: not a focus rule.
const NOT_GROUP = /:not\((?:[^()]|\([^()]*\))*\)/gi;

const selectsFocus = (selector: string): boolean =>
    selector.replace(NOT_GROUP, '').split(',').some((s) => /:focus(?:-within)?(?![\w-])/i.test(s));

// The declarations that apply to a rule itself: its own, and those inside an at-rule nested in it (`@media`),
// but not those of a nested rule (`.a:focus { .b { outline: none } }` is `.a:focus .b`, its own selector).
function* ownDeclarations(container: Container): Generator<string> {
    for (const node of container.nodes as ChildNode[]) {
        if (node.type === 'decl') yield `${node.prop}: ${node.value}`;
        else if (node.type === 'atrule' && node.nodes) yield* ownDeclarations(node);
    }
}

// Selectors of the rules whose selector list has a :focus (or :focus-within, but not :focus-visible, and not
// inside a :not()) and whose own declarations drop the outline. The stylesheet is read by postcss, so CSS nesting
// (`.a:focus { outline: none; .b { color: red } }`, `.a { &:focus { outline: none } }`) is seen as the rules it is.
// Comments and strings are masked first (positions kept) so a `/*` or `}` inside a string cannot confuse it, and
// the reported selector is cut from the unmasked text. CSS postcss cannot parse (an unclosed block, a bare word,
// a stray `}`) THROWS rather than being scanned leniently: there is deliberately no second, nesting-blind detector.
// `outline: none` is flagged even when a box-shadow ring replaces it: the project requires a visible outline
// (WCAG 2.4.7 / 1.4.11 ring, and box-shadow is dropped in forced-colours mode), so a shadow-only ring is not accepted.
// Limit: a focus pseudo-class hidden in a functional pseudo-class other than :not (`:is(:focus)`,
// `:where(:focus)`) is not looked into.
function focusRulesDroppingOutline(css: string): string[] {
    const { structure, text } = maskCss(css);
    let root: postcss.Root;
    try {
        root = postcss.parse(structure);
    } catch (e) {
        if (e instanceof CssSyntaxError) throw new Error(`focus scan: stylesheet is not parseable CSS: ${e.reason}`, { cause: e });
        throw e;
    }
    const found: string[] = [];
    root.walkRules((rule) => {
        if (!selectsFocus(rule.selector)) return;
        const start = rule.source?.start?.offset ?? 0;
        if ([...ownDeclarations(rule)].some(dropsOutline)) found.push(text.slice(start, start + rule.selector.length).trim());
    });
    return found;
}

describe('input focus indicator (UI-010, WCAG 1.4.11 / 2.4.7)', () => {
    // Split into `selector { body` chunks instead of one backtracking regex.
    const focusChunk = indexCss.split('}').map((c) => c.split('{')).find(([sel]) => sel?.includes('input:focus-visible'));
    const focusRule = focusChunk ? [focusChunk.join('{'), focusChunk[0], focusChunk[1] ?? ''] : null;
    const body = focusRule?.[2] ?? '';

    it('input, select and textarea get a :focus-visible outline instead of dropping it', () => {
        expect(focusRule).not.toBeNull();
        for (const s of ['input:focus-visible', 'select:focus-visible', 'textarea:focus-visible']) expect(focusRule![1]).toContain(s);
        expect(body).toMatch(/outline:\s*2px solid var\(--[\w-]+\)\s*;/);
        expect(body).toMatch(/outline-offset:\s*[1-9]\d*px\s*;/);
        expect(body).not.toMatch(/outline:\s*(none|0)\b/);
    });

    it('no :focus rule in any stylesheet removes the outline', () => {
        const dropped = Object.entries(sheets).flatMap(([file, css]) => focusRulesDroppingOutline(css).map((sel) => `${file}: ${sel}`));
        // <main> is only a programmatic focus target (tabIndex -1): no ring around the whole page.
        expect(dropped).toEqual(['components/layout/Layout.css: .layout-content:focus']);
    });

    it('the scan flags a :focus rule that drops the outline, also inside @media, and nothing else', () => {
        const css = '/* .a:focus { outline: none } */ .a:focus-visible { outline: none }\n'
            + '@media (max-width: 1px) {\n  .b:hover, .c:focus { outline : 0; }\n  .d:focus { outline: 2px solid red; }\n}\n.e { outline: none }';
        expect(focusRulesDroppingOutline(css)).toEqual(['.b:hover, .c:focus']);
    });

    it('the scan also flags !important, outline-style, outline-width, upper case and :focus-within', () => {
        const dropping = [
            '.a:focus { outline: none !important }',
            '.a:focus { outline:0!important; }',
            '.a:focus { outline-style: none; }',
            '.a:focus { outline-style:NONE !IMPORTANT }',
            '.a:focus { outline-width: 0; }',
            '.a:focus { outline-width: 0px !important }',
            '.a:focus { color: red; outline: 0px }',
            '.A:FOCUS { OUTLINE: NONE }',
            '.a:focus-within { outline: none }',
            '.a:Focus-Within > b { Outline-Style: None; }',
        ];
        for (const css of dropping) expect(focusRulesDroppingOutline(css), css).toHaveLength(1);
        const keeping = [
            '.a:focus { outline: 2px solid red !important }',
            '.a:focus { outline-style: solid; outline-width: 2px }',
            '.a:focus-visible { outline: none }',
            '.a:focus-visible-ish { outline: none }',
            '.a:hover { outline-width: 0 }',
            '.a:focus { outline-color: none; border: 0 }',
            '.a:focus { content: "outline: none"; }',
        ];
        for (const css of keeping) expect(focusRulesDroppingOutline(css), css).toEqual([]);
    });

    it('the scan flags the multi-token outline shorthands that remove the ring', () => {
        const dropping = [
            '.a:focus { outline: 0 none }',
            '.a:focus { outline: none 0 }',
            '.a:focus { outline: none 0px !important }',
            '.a:focus { outline: 0 solid red }',
            '.a:focus { outline: red none 2px }',
            '.a:focus { outline: 0em dotted }',
            '.a:focus { outline: rgb(0 0 0) none }',
            '.a:focus { OUTLINE: 0.0px SOLID }',
        ];
        for (const css of dropping) expect(focusRulesDroppingOutline(css), css).toHaveLength(1);
        const keeping = [
            '.a:focus { outline: 2px solid red }',
            '.a:focus { outline: rgb(0 0 0) solid 2px }',
            '.a:focus { outline: rgb(0, 0, 0) solid 10px }',
            '.a:focus { outline: 2px dotted #000 }',
            '.a:focus { outline: auto 5px }',
            '.a:focus { outline: var(--ring) }',
            '.a:focus { outline-width: 0 1px }',
            '.a:focus { outline-style: none solid }',
        ];
        for (const css of keeping) expect(focusRulesDroppingOutline(css), css).toEqual([]);
    });

    it('the scan ignores :not(:focus) rules, but still flags a :focus next to one', () => {
        const notFocus = [
            'input:not(:focus) { outline: none }',
            '.a:not(:focus-within) { outline: 0 none }',
            '.a:not(.b, :focus) { outline: none }',
            '.a:not(:is(.b)):not(:focus) { outline: none }',
        ];
        for (const css of notFocus) expect(focusRulesDroppingOutline(css), css).toEqual([]);
        expect(focusRulesDroppingOutline('.a:not(:focus), .b:focus { outline: none }')).toEqual(['.a:not(:focus), .b:focus']);
        expect(focusRulesDroppingOutline('.a:focus:not(.b) { outline: none }')).toEqual(['.a:focus:not(.b)']);
    });

    it('the scan reports selectors with their real string contents and not a rule whose focus is only in a string', () => {
        expect(focusRulesDroppingOutline('[data-x="a b"]:focus { outline: none }')).toEqual(['[data-x="a b"]:focus']);
        expect(focusRulesDroppingOutline("a[href='x{y};z']:focus { outline: 0 none }")).toEqual(["a[href='x{y};z']:focus"]);
        expect(focusRulesDroppingOutline('/* c */ .a:focus /* d */ { outline: none }')).toEqual(['.a:focus']);
        expect(focusRulesDroppingOutline('[data-x=":focus"] { outline: none }')).toEqual([]);
    });

    it('the scan is not fooled by comment markers or braces inside CSS strings, or an unterminated comment', () => {
        // The old comment strip read the `/*` in the string as a comment start and dropped the rule after it.
        expect(focusRulesDroppingOutline('.x::before { content: "/*"; }\n.a:focus { outline: none }')).toEqual(['.a:focus']);
        expect(focusRulesDroppingOutline(".x::before { content: '/*'; }\n.a:focus { outline: none }")).toEqual(['.a:focus']);
        expect(focusRulesDroppingOutline('.x::before { content: "}{;"; }\n.a:focus { outline: none }')).toEqual(['.a:focus']);
        expect(focusRulesDroppingOutline('.x::before { content: "a\\"/*b"; }\n.a:focus { outline: none }')).toEqual(['.a:focus']);
        // A real comment ending after a string still hides the rule inside it; an unterminated one hides the rest.
        expect(focusRulesDroppingOutline('.x { content: "*/"; } /* .a:focus { outline: none } */')).toEqual([]);
        expect(focusRulesDroppingOutline('.a:focus { outline: none } /* unterminated .b:focus { outline: none }')).toEqual(['.a:focus']);
        // An unterminated string stops at the line end (the masker) and cannot swallow the next rule; postcss then
        // rejects the unclosed string, so the scan throws instead of guessing.
        expect(() => focusRulesDroppingOutline('.x { content: "oops\n}\n.a:focus { outline: none }')).toThrow(/not parseable CSS/);
    });

    it('the scan reads CSS nesting: a nested rule does not hide the outline its parent drops', () => {
        const dropping = [
            '.a:focus { outline: none; .b { color: red } }',
            '.a:focus { .b { color: red } outline: none; }',
            '.a:focus { color: red; .b { color: blue } outline: 0 }',
            '.a:focus { outline: none; &:hover { color: red } }',
            '.a { &:focus { outline: none } }',
            '.a:focus { @media (min-width: 1px) { outline: none } }',
            '.x { .a:focus { outline-style: none; .b { color: red } } }',
            '@media (min-width: 1px) { .a:focus { outline: none; .b { color: red } } }',
        ];
        for (const css of dropping) expect(focusRulesDroppingOutline(css), css).toHaveLength(1);
        expect(focusRulesDroppingOutline('.a:focus { outline: none; .b { color: red } }')).toEqual(['.a:focus']);
        expect(focusRulesDroppingOutline('/* c */ .a:focus /* d */ { outline: none; .b { x: y } }')).toEqual(['.a:focus']);
        const keeping = [
            '.a:focus { outline: 2px solid red; .b { color: red } }',
            '.a:focus { .b { color: red } outline: 2px solid red; }',
            '.a:focus { .b { outline: none } }',
            '.a:focus { outline: 2px solid red; &:hover { outline: none } }',
            '.a:focus { @media (min-width: 1px) { outline: 2px solid red } .b { outline: none } }',
            '.a { .b { outline: none } &:focus-visible { outline: none } }',
        ];
        for (const css of keeping) expect(focusRulesDroppingOutline(css), css).toEqual([]);
        // A nested rule that is itself a focus rule is reported on its own selector.
        expect(focusRulesDroppingOutline('.a { outline: none; .b:focus { outline: none } }')).toEqual(['.b:focus']);
    });

    it('the scan sees a zero calc() as a zero width', () => {
        // The zero-calc folding lives in dropsOutline, which every parse goes through (postcss is the only detector).
        const dropping = [
            '.a:focus { outline: calc(0px) }',
            '.a:focus { outline: calc(0) solid red }',
            '.a:focus { outline: calc( 0px ) dotted }',
            '.a:focus { outline: calc((0px)) solid }',
            '.a:focus { outline: solid CALC(0.0em) red !important }',
            '.a:focus { outline-width: calc(0px) }',
            '.a:focus { outline: 0px }',
            '.a:focus { outline: 0 }',
            '.a:focus { outline: none }',
            '.a:focus { outline-width: 0 }',
        ];
        for (const css of dropping) expect(focusRulesDroppingOutline(css), css).toHaveLength(1);
        const keeping = [
            '.a:focus { outline: calc(2px) solid red }',
            '.a:focus { outline: calc(10px) solid }',
            '.a:focus { outline: calc(0px + 2px) solid }',
            '.a:focus { outline: solid rgb(0) calc(2px) }',
            '.a:focus { outline-width: calc(1px) }',
            '.a:focus { outline: solid color-mix(in srgb, red, blue 0%) 2px }',
        ];
        for (const css of keeping) expect(focusRulesDroppingOutline(css), css).toEqual([]);
    });

    it('the scan throws on CSS postcss cannot parse, and every real sheet parses', () => {
        expect(() => focusRulesDroppingOutline('.a:focus { outline: none }}')).toThrow(/not parseable CSS/);
        expect(() => focusRulesDroppingOutline('.a:focus { outline: none; ')).toThrow(/not parseable CSS/);
        expect(() => focusRulesDroppingOutline('.a:focus { bare }')).toThrow(/not parseable CSS/);
        for (const [file, css] of Object.entries(sheets)) expect(() => postcss.parse(maskCss(css).structure), file).not.toThrow();
    });

    it('the scan stays linear on long pathological input', () => {
        const started = performance.now();
        const hostile = `.a:focus { ${'outline:'.repeat(50_000)} }` + ' '.repeat(100_000) + `/*${'/*'.repeat(50_000)}` + `"${'\\'.repeat(50_000)}`;
        // The input is malformed on purpose, so the scan throws; what matters is that it does so quickly.
        expect(() => focusRulesDroppingOutline(hostile)).toThrow(/not parseable CSS/);
        expect(performance.now() - started).toBeLessThan(1000);
    });

    it('the page-local input wrappers and the debug drawer keep the ring at 3:1 on their real surfaces', () => {
        const ring = resolve('var(--primary-text)');
        // Search boxes and the category picker sit in a translucent black wrapper (alpha <= 0.3) on a card or page surface.
        for (const bg of SURFACES) {
            const hex = resolve(`var(${bg})`);
            const dimmed = `#${[1, 3, 5].map((i) => Math.floor(parseInt(hex.slice(i, i + 2), 16) * 0.7).toString(16).padStart(2, '0')).join('')}`;
            expect(contrast(ring, dimmed), `wrapper over ${bg}`).toBeGreaterThanOrEqual(3);
        }
        // The drawer paints var(--color-bg-dark), an alias of --bg-app-2.
        const drawer = sheets['features/debug/DebugConsolePage.css'];
        expect(drawer).toMatch(/\.console-details:focus-visible\s*\{\s*outline:\s*2px solid var\(--primary-text\);/);
        expect(contrast(ring, resolve('var(--bg-app-2)'))).toBeGreaterThanOrEqual(3);
    });

    it('the ring colour is a token that reaches 3:1 on every surface a control sits on', () => {
        const ring = /outline:\s*2px solid (var\(--[\w-]+\))/.exec(body)?.[1];
        expect(ring).toBeDefined();
        for (const bg of SURFACES) {
            expect(contrast(resolve(ring!), resolve(`var(${bg})`)), `${ring} on ${bg}`).toBeGreaterThanOrEqual(3);
        }
    });

    it('the date input does not suppress the global focus ring', () => {
        expect(sheets['design-system/components/common/DateInput.css']).not.toMatch(/outline:\s*none/);
    });
});

describe('category picker fits a phone (UI-010)', () => {
    it('the picker list never forces a fixed minimum width wider than its container', () => {
        const css = sheets['features/catalog/components/CategoryPicker.css'];
        const rule = /\.category-picker-list\s*\{([^}]*)\}/.exec(css);
        expect(rule).not.toBeNull();
        // A bare `min-width: 500px` made the picker 224px wider than the card at 390px.
        expect(rule![1]).toMatch(/min-width:\s*min\(\s*500px\s*,\s*100%\s*\)\s*;/);
        expect(rule![1]).not.toMatch(/min-width:\s*\d+px/);
    });
});
