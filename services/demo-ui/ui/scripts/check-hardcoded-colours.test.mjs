// @vitest-environment node
import { mkdtempSync, mkdirSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { execFileSync, spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { afterEach, describe, expect, it } from 'vitest';
import { ALLOWLIST, findHex, scanTree } from './check-hardcoded-colours.mjs';

const hexes = (text) => findHex(text).map((h) => h.hex);

describe('findHex', () => {
    it('detects 3, 4, 6 and 8 digit hex, upper and lower case', () => {
        expect(hexes('a{color:#fff;b:#FFFF;c:#a1b2c3;d:#A1B2C3D4}')).toEqual(['#fff', '#FFFF', '#a1b2c3', '#A1B2C3D4']);
    });
    it('detects hex inside template strings and reports 1-based line numbers', () => {
        expect(findHex('x\n`border: 1px solid #abc`')).toEqual([{ line: 2, hex: '#abc' }]);
    });
    it('does not match ids, anchors or non-colour hex-like tokens', () => {
        expect(hexes('#main { } a[href="#1-col"] #abcde #abcdefg #fffff')).toEqual([]);
    });
    it('ignores block comments, keeping line numbers', () => {
        expect(findHex('/* #fff\n #000 */\na{color:#111}')).toEqual([{ line: 3, hex: '#111' }]);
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
        const root = make({ 'a/x.css': 'a{color:#fff}', 'b/y.tsx': '\nconst c = "#000000";', 'z.ts': 'const c = "#abc";' });
        expect(scanTree(root).sort()).toEqual([
            'src/a/x.css:1  hard-coded colour #fff',
            'src/b/y.tsx:2  hard-coded colour #000000',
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
        expect(execFileSync('node', [script]).toString()).toContain('No hard-coded hex colours');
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
