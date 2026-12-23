// WCAG AA regression guard for the design tokens (UI-006). jsdom does not compute colours, so
// this reads the real CSS: the token values come from `:root` in index.css, the button pairs from
// the `.btn-*` rules, and a scan over every stylesheet and .tsx inline style measures hard-coded text colours.
import { describe, expect, it } from 'vitest';
import { readdirSync, readFileSync } from 'node:fs';
import { join } from 'node:path';

// Read from disk: Vitest replaces imported CSS (including `?raw`) with an empty string.
const srcDir = __dirname;
const sheets: Record<string, string> = {};
for (const entry of readdirSync(srcDir, { recursive: true, encoding: 'utf8' })) {
    if (entry.endsWith('.css')) sheets[entry] = readFileSync(join(srcDir, entry), 'utf8');
}
const indexCss = sheets['index.css'];

const tokens = new Map<string, string>();
for (const m of indexCss.matchAll(/^\s*(--[\w-]+):\s*(#[0-9a-fA-F]{3,6})\s*;/gm)) tokens.set(m[1], m[2]);

function resolve(value: string): string {
    const v = value.trim();
    const ref = /^var\((--[\w-]+)\)$/.exec(v);
    if (ref) return resolve(tokens.get(ref[1]) ?? `missing ${ref[1]}`);
    expect(v, `"${v}" is not a hex colour or a token that is one`).toMatch(/^#[0-9a-fA-F]{3,6}$/);
    return v.length === 4 ? `#${[...v.slice(1)].map((c) => c + c).join('')}` : v;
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

describe('text tokens reach WCAG AA (4.5:1) on the surfaces they sit on', () => {
    // --text-faint is deliberately weaker: only the page and input backgrounds (placeholders, hints).
    const cases: Array<[string, string[]]> = [
        ['--text', SURFACES],
        ['--text-muted', SURFACES],
        ['--primary-text', ['--bg-app', '--bg-app-2', '--surface', '--surface-input']],
        ['--primary-text-hover', SURFACES],
        ['--text-faint', ['--bg-app', '--bg-app-2', '--surface-input']],
        ['--danger-text', SURFACES],
    ];
    for (const [fg, surfaces] of cases) {
        for (const bg of surfaces) {
            it(`${fg} on ${bg}`, () => {
                expect(contrast(resolve(`var(${fg})`), resolve(`var(${bg})`))).toBeGreaterThanOrEqual(4.5);
            });
        }
    }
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

describe('no hard-coded text colour that fails contrast', () => {
    // Every literal text colour (`color: #hex`, white, black) in a stylesheet or a .tsx inline style is measured
    // against the background it sits on, so a new low-contrast grey fails here whatever its hex. Scope, on purpose:
    //  - only the `color` property: borders, outlines, fills, backgrounds and shadows are non-text colours with a
    //    3:1 rule of their own (see the token tests above) and would be false positives at 4.5:1;
    //  - `var(--token)` values are covered by the token tests above, so only literals are scanned here;
    //  - a rule whose selector names an icon (every selector of the rule: `...-icon`, `.icon-btn...`) styles a glyph, a graphical object
    //    (WCAG 1.4.11), so it needs 3:1 instead of 4.5:1;
    //  - the background is the rule's own `background` when it is a hex or token, else a table entry for a
    //    background set by a parent rule (BACKGROUND_OF), else every base surface (page, card, input) at its worst.
    const BASE_SURFACES = ['--bg-app', '--bg-app-2', '--surface', '--surface-input'];
    // Text whose background comes from another rule or element: key `<file>|<selector or colour>` -> hex.
    const BACKGROUND_OF: Record<string, string> = {
        // .toast paints `background: white`; the message is a child.
        'design-system/components/common/Toast.css|.toast-message': '#ffffff',
        'design-system/components/common/Toast.css|.toast-close': '#ffffff',
        // The toast icons colour a glyph (`var(--x, #fallback)`, --x is not a token) on the same white toast.
        'design-system/components/common/Toast.css|.toast--success .toast-icon': '#ffffff',
        'design-system/components/common/Toast.css|.toast--error .toast-icon': '#ffffff',
        'design-system/components/common/Toast.css|.toast--info .toast-icon': '#ffffff',
        // The dev-login dialog card is `background: '#fff'`; the error line is a child.
        'auth/LocalAuthProvider.tsx|#b00020': '#ffffff',
    };
    const NAMED: Record<string, string> = { white: '#ffffff', black: '#000000' };

    const literal = (v: string): string | null => {
        const t = v.trim().toLowerCase();
        if (NAMED[t]) return NAMED[t];
        // `var(--not-a-token, #fallback)`: the fallback is what renders, so it is the colour to measure.
        const fb = /^var\(\s*(--[\w-]+)\s*,\s*([^()]+?)\s*\)$/.exec(t);
        if (fb && !tokens.has(fb[1])) return literal(fb[2]);
        return /^#[0-9a-f]{3}(?:[0-9a-f]{3})?$/.test(t) ? resolve(t) : null;
    };
    const backgroundOf = (v: string | undefined): string | null => {
        if (!v) return null;
        const ref = /^var\((--[\w-]+)\)$/.exec(v.trim());
        return literal(ref ? (tokens.get(ref[1]) ?? '') : v);
    };

    interface TextColour { file: string; where: string; colour: string; background: string | null; icon: boolean }
    // `body` is a declaration list (`a: b; c: d`); `bodyBg` its own background value, if any.
    function textColours(file: string, where: string, body: string, icon: boolean): TextColour[] {
        const decls = new Map<string, string>();
        for (const d of body.split(/[;,]\s*(?=[a-zA-Z-]+\s*:)/)) {
            const i = d.indexOf(':');
            if (i > 0) decls.set(d.slice(0, i).trim().toLowerCase(), d.slice(i + 1).replace(/!\s*important/i, '').replace(/;\s*$/, '').trim());
        }
        const colour = literal(decls.get('color') ?? '');
        if (!colour) return [];
        const own = backgroundOf(decls.get('background') ?? decls.get('background-color'));
        const table = BACKGROUND_OF[`${file}|${where}`] ?? BACKGROUND_OF[`${file}|${colour}`] ?? null;
        return [{ file, where, colour, background: own ?? table, icon }];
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

    const failing = (all: TextColour[]) => all.flatMap((t) => {
        const backgrounds = t.background ? [t.background] : BASE_SURFACES.map((s) => resolve(`var(${s})`));
        const worst = Math.min(...backgrounds.map((bg) => contrast(t.colour, bg)));
        const need = t.icon ? 3 : 4.5;
        return worst < need ? [`${t.file}: ${t.where} ${t.colour} is ${worst.toFixed(2)}:1, needs ${need}:1`] : [];
    });

    it('every literal text colour in the stylesheets and .tsx inline styles reaches 4.5:1 (icons 3:1)', () => {
        const all = scan();
        expect(Object.keys(sheets).length).toBeGreaterThan(10);
        expect(all.length).toBeGreaterThan(50);
        expect(all.some((t) => t.file.endsWith('.tsx'))).toBe(true);
        expect(failing(all)).toEqual([]);
    });

    it('the scan flags low-contrast text, honours an own background, and ignores non-text colours', () => {
        const css = (body: string) => textColours('x.css', '.a', body, false);
        expect(failing(css('color: #64748b;'))).toHaveLength(1);
        expect(failing(css('color: #777; font-size: 1px'))).toHaveLength(1);
        expect(failing(css('color: gray;'))).toEqual([]); // unknown keyword: not a literal this scan reads
        expect(failing(css('color: #64748b;background: #ffffff'))).toEqual([]);
        expect(failing(css('color: #fff; background: var(--text)'))).toHaveLength(1);
        expect(failing(css('color: white;'))).toEqual([]);
        expect(failing(css('border-color: #64748b; background-color: #64748b; outline-color: #64748b; fill: #64748b;'))).toEqual([]);
        expect(failing(css('color: var(--text-faint);'))).toEqual([]);
        expect(failing(css('color: var(--nope, #64748b);'))).toHaveLength(1);
        expect(failing(css('color: var(--nope, #64748b); background: #fff'))).toEqual([]);
        expect(failing(css('color: var(--text-faint, #000);'))).toEqual([]); // a defined token wins over the fallback
        expect(failing(textColours('x.css', '.a-icon', 'color: #ef4444;', true))).toEqual([]);
        expect(failing(textColours('x.css', '.a-icon', 'color: #475569;', true))).toHaveLength(1);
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

// Strips comments and the contents of string literals in one linear pass. Strings are scanned too so that a
// `/*` inside one (content: "/*") does not start a comment that swallows the following rules, and a brace inside
// one does not split a rule; the quotes stay, the text between them goes.
function stripCommentsAndStrings(css: string): string {
    let out = '';
    for (let i = 0; i < css.length;) {
        const c = css[i];
        if (c === '/' && css[i + 1] === '*') {
            const close = css.indexOf('*/', i + 2);
            if (close < 0) break;
            out += ' ';
            i = close + 2;
        } else if (c === '"' || c === "'") {
            let j = i + 1;
            while (j < css.length && css[j] !== c && css[j] !== '\n') j += css[j] === '\\' ? 2 : 1;
            out += c + c;
            i = j + 1;
        } else {
            out += c;
            i++;
        }
    }
    return out;
}

// True for a declaration that removes the outline: outline / outline-style set to none, outline / outline-width
// set to 0, with or without !important, in any letter case.
function dropsOutline(declaration: string): boolean {
    const colon = declaration.indexOf(':');
    if (colon < 0) return false;
    const prop = declaration.slice(0, colon).trim().toLowerCase();
    const value = declaration.slice(colon + 1).replace(/!\s*important\s*$/i, '').trim().toLowerCase();
    if (prop === 'outline') return value === 'none' || value === '0' || value === '0px';
    if (prop === 'outline-style') return value === 'none';
    if (prop === 'outline-width') return value === '0' || value === '0px';
    return false;
}

// Selectors of the rules whose selector list has a :focus (or :focus-within, but not :focus-visible) and whose
// body drops the outline. Linear: comments and strings are cut in one pass, rules are found by splitting on
// braces (a chunk ends at a `}`; the text after its last `{` is the body, the text before it back to the
// previous `{` or `;` the selector) and each declaration is split on `;` and the first `:`, so there is no
// backtracking regex over a rule body.
function focusRulesDroppingOutline(css: string): string[] {
    const found: string[] = [];
    for (const chunk of stripCommentsAndStrings(css).split('}')) {
        const brace = chunk.lastIndexOf('{');
        if (brace < 0) continue;
        const selector = chunk.slice(0, brace).split(/[{;]/).pop()!.trim();
        const selectsFocus = selector.split(',').some((s) => /:focus(?:-within)?(?![\w-])/i.test(s));
        if (selectsFocus && chunk.slice(brace + 1).split(';').some(dropsOutline)) found.push(selector);
    }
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
            '.a:focus { malformed }',
        ];
        for (const css of keeping) expect(focusRulesDroppingOutline(css), css).toEqual([]);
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
        // An unterminated string stops at the line end and cannot swallow the next rule.
        expect(focusRulesDroppingOutline('.x { content: "oops\n}\n.a:focus { outline: none }')).toEqual(['.a:focus']);
    });

    it('the scan stays linear on long pathological input', () => {
        const started = performance.now();
        const hostile = `.a:focus { ${'outline:'.repeat(50_000)} }` + ' '.repeat(100_000) + `/*${'/*'.repeat(50_000)}` + `"${'\\'.repeat(50_000)}`;
        focusRulesDroppingOutline(hostile);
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
