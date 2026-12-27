// @vitest-environment node
import { mkdtempSync, mkdirSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { execFileSync, spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { afterEach, describe, expect, it } from 'vitest';
import { ALLOWLIST, findColours, scanTree } from './check-hardcoded-colours.mjs';

const found = (text) => findColours(text).map((h) => h.colour);

describe('findColours', () => {
    it('detects rgb, rgba, hsl and hsla calls in every syntax and case', () => {
        expect(found('a{b:rgb(1,2,3);c:RGBA(1, 2, 3, .5);d:hsl(10 20% 30%);e:hsla(10,20%,30%,0.4);f:rgb(1 2 3 / 50%)}')).toEqual([
            'rgb(1,2,3)', 'RGBA(1, 2, 3, .5)', 'hsl(10 20% 30%)', 'hsla(10,20%,30%,0.4)', 'rgb(1 2 3 / 50%)',
        ]);
    });
    it('finds a call inside a shadow, a gradient, a var() fallback and a template string, with its line number', () => {
        expect(findColours('x\na{box-shadow:0 1px 2px rgba(0,0,0,.1);background:linear-gradient(red,hsl(1,2%,3%));c:var(--a, rgb(1,2,3))}\n`x ${1} rgba(9,9,9,1)`')).toEqual([
            { line: 2, colour: 'rgba(0,0,0,.1)' },
            { line: 2, colour: 'hsl(1,2%,3%)' },
            { line: 2, colour: 'rgb(1,2,3)' },
            { line: 3, colour: 'rgba(9,9,9,1)' },
        ]);
    });
    it('does not flag tokens, names that merely contain rgb or hsl, or commented calls', () => {
        expect(found('a{b:var(--primary-a10);c:var(--white-a05);--rgb: 1;d:url(x-rgb(1))} /* rgba(1,2,3,.4) */')).toEqual([]);
    });
    it('detects 3, 4, 6 and 8 digit hex, upper and lower case', () => {
        expect(found('a{color:#fff;b:#FFFF;c:#a1b2c3;d:#A1B2C3D4}')).toEqual(['#fff', '#FFFF', '#a1b2c3', '#A1B2C3D4']);
    });
    it('detects hex inside template strings and reports 1-based line numbers', () => {
        expect(findColours('x\n`border: 1px solid #abc`')).toEqual([{ line: 2, colour: '#abc' }]);
    });
    it('does not match ids, anchors or non-colour hex-like tokens', () => {
        expect(found('#main { } a[href="#1-col"] #abcde #abcdefg #fffff')).toEqual([]);
    });
    it('ignores block comments, keeping line numbers', () => {
        expect(findColours('/* #fff\n #000 */\na{color:#111}')).toEqual([{ line: 3, colour: '#111' }]);
    });
});

const named = (text) => findColours(text, { named: true }).map((h) => h.colour);

describe('findColours: modern colour functions', () => {
    it.each(['hwb(194 0% 0%)', 'lab(29.2 39.3 20)', 'lch(52% 72 40)', 'oklab(59% 0.1 0.1)', 'oklch(60% 0.15 50 / 0.5)', 'color(display-p3 1 0 0)', 'COLOR(srgb 1 0 0)'])('flags %s', (c) => {
        expect(found(`a{b:${c}}`)).toEqual([c]);
    });
    it('does not flag color-mix(), tokens or longer names', () => {
        expect(found('a{b:color-mix(in srgb, var(--a), var(--b));c:var(--lab);d:label(x);e:var(--color)}')).toEqual([]);
    });
});

describe('findColours: multi-line calls', () => {
    it('reports a multi-line rgba( call in full, on its starting line', () => {
        expect(findColours('a{\n  b: 1;\n  box-shadow: 0 0 1px rgba(\n    1,\n    2,\n    3, 0.4\n  ), 0 0 2px #fff;\n}')).toEqual([
            { line: 3, colour: 'rgba(\n    1,\n    2,\n    3, 0.4\n  )' },
            { line: 7, colour: '#fff' },
        ]);
    });
    it('keeps later line numbers right after a multi-line call and a multi-line comment', () => {
        expect(findColours('/* a\n b */\na{b:hsl(\n1,\n2%,3%)}\nc{d:#abc}')).toEqual([
            { line: 3, colour: 'hsl(\n1,\n2%,3%)' },
            { line: 6, colour: '#abc' },
        ]);
    });
});

describe('findColours: named colours (css only)', () => {
    it('flags names in colour-bearing declarations, with the line', () => {
        expect(findColours('a{\n color: white;\n background:red;\n border: 1px solid Black;\n outline-color: rebeccapurple;\n fill: navy;\n stroke: teal;\n box-shadow: 0 0 1px silver;\n text-shadow: 1px 1px gold;\n caret-color: tomato}', { named: true })).toEqual([
            { line: 2, colour: 'white' },
            { line: 3, colour: 'red' },
            { line: 4, colour: 'Black' },
            { line: 5, colour: 'rebeccapurple' },
            { line: 6, colour: 'navy' },
            { line: 7, colour: 'teal' },
            { line: 8, colour: 'silver' },
            { line: 9, colour: 'gold' },
            { line: 10, colour: 'tomato' },
        ]);
    });
    it('flags a name inside a gradient or a var() fallback, and each name in a list', () => {
        expect(named('a{background:linear-gradient(to right, red, var(--x, blue));border-left:2px dashed green}')).toEqual(['red', 'blue', 'green']);
    });
    it('ignores keywords', () => {
        expect(named('a{color:transparent;background:currentColor;border:none;outline:inherit;fill:initial;stroke:unset;color:revert}')).toEqual([]);
    });
    it('ignores names outside colour declarations, in url(), strings, tokens, selectors and comments', () => {
        expect(named('.white{white-space:nowrap;font-family:"red";content:"white";background:url(red.png) no-repeat;color:var(--white-a05);width:calc(1px*2)}\n.red-text{border-style:solid} /* color: red */')).toEqual([]);
    });
    it('flags a named colour in a custom-property value, but not a token reference or a non-colour word', () => {
        expect(named('a{--x: red;--Brand-bg:White;--y:linear-gradient(blue,var(--z));--ok:var(--red);--w:1px;--font:"red";--c:transparent}')).toEqual(['red', 'White', 'blue']);
    });
    it('does not check names unless asked (ts and tsx)', () => {
        expect(found('a{color:white;background:red}')).toEqual([]);
    });
});

describe('scanTree', () => {
    const dirs = [];
    const make = (files) => {
        const root = mkdtempSync(join(tmpdir(), 'hexscan-'));
        dirs.push(root);
        for (const [rel, text] of Object.entries(files)) {
            mkdirSync(join(root, rel, '..'), { recursive: true });
            writeFileSync(join(root, rel), text);
        }
        return root;
    };
    afterEach(() => dirs.splice(0).forEach((d) => rmSync(d, { recursive: true, force: true })));

    it('reports css, ts and tsx violations as src/<file>:<line>', () => {
        const root = make({ 'a/x.css': 'a{color:#fff}', 'b/y.tsx': '\nconst c = "#000000";', 'z.ts': 'const c = "#abc";', 'w.css': 'a{b:rgba(1, 2, 3, 0.5)}' });
        expect(scanTree(root).sort()).toEqual([
            'src/a/x.css:1  hard-coded colour #fff',
            'src/b/y.tsx:2  hard-coded colour #000000',
            'src/w.css:1  hard-coded colour rgba(1, 2, 3, 0.5)',
            'src/z.ts:1  hard-coded colour #abc',
        ]);
    });
    it('skips index.css, tests, stories, non-source files and allow-listed files', () => {
        const root = make({
            'index.css': ':root{--a:#fff}',
            'a.test.tsx': '"#fff"',
            'a.stories.tsx': '"#fff"',
            'a.json': '"#fff"',
            'old.css': 'a{color:#fff}',
        });
        expect(scanTree(root, ['old.css'])).toEqual([]);
        expect(scanTree(root)).toEqual(['src/old.css:1  hard-coded colour #fff']);
    });
    it('flags named colours in css only, never in ts or tsx', () => {
        const root = make({ 'a.css': 'a{\n color: white}', 'b.tsx': 'const s = { color: "white", background: "red" };', 'c.ts': 'const white = 1; // color: red' });
        expect(scanTree(root)).toEqual(['src/a.css:2  hard-coded colour white']);
    });
    it('reports a multi-line rgba( call in full from its first line', () => {
        const root = make({ 'm.css': 'a{\n b: rgba(\n 1, 2,\n 3, .5)}' });
        expect(scanTree(root)).toEqual(['src/m.css:2  hard-coded colour rgba(\n 1, 2,\n 3, .5)']);
    });
    it('has an empty allow-list (it must only shrink)', () => {
        expect(ALLOWLIST).toEqual([]);
    });
    it('passes on the real source tree', () => {
        const script = fileURLToPath(new URL('./check-hardcoded-colours.mjs', import.meta.url));
        expect(execFileSync('node', [script]).toString()).toContain('No hard-coded colour literals');
    });
    it('exits 1 on an rgba literal in a tree passed as an argument', () => {
        const script = fileURLToPath(new URL('./check-hardcoded-colours.mjs', import.meta.url));
        const root = make({ 'zz-plant-rgba-probe.css': 'a{background:rgba(1, 2, 3, 0.4)}' });
        const r = spawnSync('node', [script, root], { encoding: 'utf8' });
        expect(r.status).toBe(1);
        expect(r.stderr).toContain('zz-plant-rgba-probe.css:1  hard-coded colour rgba(1, 2, 3, 0.4)');
    });
    it('exits 1 when run against a tree with a hex violation, and 0 on a clean one', () => {
        const script = fileURLToPath(new URL('./check-hardcoded-colours.mjs', import.meta.url));
        const r = spawnSync('node', [script, make({ 'zz-plant-probe.css': 'a{color:#123456}' })], { encoding: 'utf8' });
        expect(r.status).toBe(1);
        expect(r.stderr).toContain('zz-plant-probe.css:1');
        expect(spawnSync('node', [script, make({ 'ok.css': 'a{color:var(--text)}' })], { encoding: 'utf8' }).status).toBe(0);
    });
});

describe('lint:classes wiring', () => {
    it('is wired into lint:classes', async () => {
        const pkg = JSON.parse((await import('node:fs')).readFileSync(new URL('../package.json', import.meta.url), 'utf8'));
        expect(pkg.scripts['lint:classes']).toContain('check-hardcoded-colours.mjs');
    });
});
