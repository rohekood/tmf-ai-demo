// WCAG AA regression guard for the design tokens (UI-006). jsdom does not compute colours, so
// this reads the real CSS: the token values come from `:root` in index.css, the button pairs from
// the `.btn-*` rules, and a glob over every stylesheet forbids the old hard-coded muted grey.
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

describe('no hard-coded muted grey that fails contrast', () => {
    it('#64748b (3.45:1 on --surface) appears in no stylesheet', () => {
        expect(Object.keys(sheets).length).toBeGreaterThan(10);
        const offenders = Object.entries(sheets).filter(([, css]) => /#64748b/i.test(css)).map(([f]) => f);
        expect(offenders).toEqual([]);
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
