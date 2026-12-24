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
    it('has an empty allow-list (it must only shrink)', () => {
        expect(ALLOWLIST).toEqual([]);
    });
    it('passes on the real source tree', () => {
        const script = fileURLToPath(new URL('./check-hardcoded-colours.mjs', import.meta.url));
        expect(execFileSync('node', [script]).toString()).toContain('No hard-coded colour literals');
    });
    it('exits 1 on an rgba literal planted in the real tree', () => {
        const script = fileURLToPath(new URL('./check-hardcoded-colours.mjs', import.meta.url));
        const probe = join(fileURLToPath(new URL('../src', import.meta.url)), 'zz-plant-rgba-probe.css');
        writeFileSync(probe, 'a{background:rgba(1, 2, 3, 0.4)}');
        try {
            const r = spawnSync('node', [script], { encoding: 'utf8' });
            expect(r.status).toBe(1);
            expect(r.stderr).toContain('zz-plant-rgba-probe.css:1  hard-coded colour rgba(1, 2, 3, 0.4)');
        } finally {
            rmSync(probe, { force: true });
        }
    });
    it('exits 1 when run against a tree with a violation', () => {
        const script = fileURLToPath(new URL('./check-hardcoded-colours.mjs', import.meta.url));
        const probe = join(fileURLToPath(new URL('../src', import.meta.url)), 'zz-plant-probe.css');
        writeFileSync(probe, 'a{color:#123456}');
        try {
            const r = spawnSync('node', [script], { encoding: 'utf8' });
            expect(r.status).toBe(1);
            expect(r.stderr).toContain('zz-plant-probe.css:1');
        } finally {
            rmSync(probe, { force: true });
        }
    });
});

describe('lint:classes wiring', () => {
    it('is wired into lint:classes', async () => {
        const pkg = JSON.parse((await import('node:fs')).readFileSync(new URL('../package.json', import.meta.url), 'utf8'));
        expect(pkg.scripts['lint:classes']).toContain('check-hardcoded-colours.mjs');
    });
});
