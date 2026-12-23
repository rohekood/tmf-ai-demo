import { mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join, relative, resolve, sep } from 'node:path'
import ts from 'typescript'
import { afterEach, describe, expect, it } from 'vitest'

// The design system sits below the app (README "Source layout and import direction"). The eslint
// rule only matches import strings at a fixed depth, so it misses deeper files and path re-entry
// such as `../../../../ui/src/auth/x`. This test resolves every relative specifier against the
// importing file and checks where it lands, whatever the depth or spelling. It is the
// authoritative guard; the eslint rule is editor feedback.
const SRC = resolve(__dirname, '..')
const DESIGN_SYSTEM = join(SRC, 'design-system')

/** Resolved targets (relative to src/, POSIX separators) a design-system file may import. */
const ALLOWED = [
    /^design-system(\/|$)/,
    /^lib(\/|$)/,
    /^components\/dialogs\/Modal(\.\w+)?(\/|$)/,
    /^components\/form\/FormField(\.\w+)?(\/|$)/,
    /^components\/state\/LoadingState(\.\w+)?(\/|$)/,
]

/** Extensions a design-system file may have. Anything else could hide imports, so it fails loudly. */
const KNOWN_EXTENSIONS = ['.ts', '.tsx', '.css']
const SCANNED = /\.(ts|tsx|css)$/

/** Every file under `dir`, recursively. Test files are walked too: they obey the same direction. */
const allFiles = (dir: string): string[] =>
    readdirSync(dir, { withFileTypes: true }).flatMap((entry) => {
        const path = join(dir, entry.name)
        return entry.isDirectory() ? allFiles(path) : [path]
    })

/** Files of an extension this guard does not scan (relative to `dir`). Must stay empty. */
const unknownFiles = (dir: string): string[] =>
    allFiles(dir)
        .filter((f) => !KNOWN_EXTENSIONS.some((ext) => f.endsWith(ext)))
        .map((f) => relative(dir, f))

/** Every scanned (.ts/.tsx/.css) file under `dir`, recursively. */
const sourceFiles = (dir: string): string[] => allFiles(dir).filter((f) => SCANNED.test(f))

/** Static imports, `export ... from` and dynamic `import()` specifiers of a source text. */
const tsSpecifiers = (text: string): string[] =>
    ts.preProcessFile(text, true, true).importedFiles.map((f) => f.fileName)

/** `@import "x"`, `@import url(x)` and any `url(x)` targets of a stylesheet, comments stripped. */
const cssSpecifiers = (text: string): string[] => {
    const code = text.replace(/\/\*[\s\S]*?\*\//g, '')
    const found = [
        ...code.matchAll(/@import\s+(?:url\(\s*)?(['"])(.*?)\1/gi),
        ...code.matchAll(/url\(\s*(['"]?)([^'")]*?)\1\s*\)/gi),
    ].map((m) => m[2])
    return [...new Set(found)]
}

const specifiers = (text: string, file = 'x.ts'): string[] =>
    file.endsWith('.css') ? cssSpecifiers(text) : tsSpecifiers(text)

/** CSS specifiers that never point into the source tree: data URIs, scheme/protocol URLs, absolute paths, fragments. */
const CSS_NON_RELATIVE = /^(data:|[a-z][a-z0-9+.-]*:|\/|#)/i

/** Whether a specifier is resolved against the importing file. In CSS a bare `sub/x.png` is relative too. */
const isRelative = (file: string, specifier: string): boolean =>
    file.endsWith('.css') ? specifier !== '' && !CSS_NON_RELATIVE.test(specifier) : specifier.startsWith('.')

/** The violation message for one import, or undefined when it is allowed. Packages are allowed. */
const violation = (file: string, specifier: string, src: string = SRC): string | undefined => {
    if (!isRelative(file, specifier)) return undefined
    const target = relative(src, resolve(dirname(file), specifier))
        .split(sep)
        .join('/')
    return ALLOWED.some((re) => re.test(target))
        ? undefined
        : `${relative(src, file)} imports "${specifier}" (resolves to ${target})`
}

/** Every violation found by walking `dir`, resolving imports as if `dir` were src/design-system. */
const violationsIn = (dir: string, src: string = SRC): string[] =>
    sourceFiles(dir).flatMap((file) =>
        specifiers(readFileSync(file, 'utf8'), file).flatMap((s) => violation(file, s, src) ?? []),
    )

describe('design-system import direction', () => {
    const files = sourceFiles(DESIGN_SYSTEM)

    it('scans a non-empty design-system tree', () => {
        expect(files.length).toBeGreaterThan(0)
    })

    it('imports only design-system, lib and the allowed leaf components', () => {
        expect(violationsIn(DESIGN_SYSTEM)).toEqual([])
    })

    it('contains only known file extensions (.ts, .tsx, .css)', () => {
        expect(unknownFiles(DESIGN_SYSTEM)).toEqual([])
    })

    it('walks test files too, so the Modal entry is exercised by Toast.test.tsx', () => {
        expect(files.some((f) => f.endsWith('Toast.test.tsx'))).toBe(true)
    })
})

describe('walker over a temporary tree', () => {
    let root: string | undefined
    afterEach(() => {
        if (root) rmSync(root, { recursive: true, force: true })
        root = undefined
    })

    const tree = (files: Record<string, string>) => {
        const base = mkdtempSync(join(tmpdir(), 'import-direction-'))
        root = base
        for (const [rel, text] of Object.entries(files)) {
            mkdirSync(dirname(join(base, 'design-system', rel)), { recursive: true })
            writeFileSync(join(base, 'design-system', rel), text)
        }
        return { dir: join(base, 'design-system'), base }
    }

    it('catches a violating file, including a test file, and passes clean ones', () => {
        const { dir, base } = tree({
            'ok/A.tsx': "import { x } from '../../lib/x'\nimport r from 'react'\n",
            'deep/er/Bad.ts': "import { a } from '../../../auth/a'\n",
            'ok/Bad.test.tsx': "import { b } from '../../features/b'\n",
        })
        const violations = violationsIn(dir, base)
        expect(violations).toHaveLength(2)
        expect(violations.join('\n')).toContain('auth/a')
        expect(violations.join('\n')).toContain('features/b')
    })

    it('flags a file with an unknown extension', () => {
        const { dir } = tree({
            'A.ts': '',
            'deep/Hidden.js': "import '../../features/x'",
            'Doc.mdx': '',
        })
        expect(unknownFiles(dir).sort()).toEqual([join('deep', 'Hidden.js'), 'Doc.mdx'].sort())
    })

    it('catches a css @import and url() reaching app code, and allows clean css', () => {
        const { dir, base } = tree({
            'ok.css': "@import './other.css';\n.a { background: url('data:image/png;base64,AA') }\n",
            'bad/Imp.css': "@import '../../features/x.css';\n",
            'bad/Url.css': '.a { background: url(../../auth/y.png) }\n/* @import "../../hooks/z.css" */\n',
        })
        const violations = violationsIn(dir, base)
        expect(violations).toHaveLength(2)
        expect(violations.join('\n')).toContain('features/x.css')
        expect(violations.join('\n')).toContain('auth/y.png')
    })

    it('catches upper-case URL( and @IMPORT, and bare-relative paths that escape the tree', () => {
        const { dir, base } = tree({
            'bad/Upper.css': '.a { background: URL(../../features/x.png) }\n@IMPORT "../../hooks/z.css";\n',
            'bad/Bare.css': '.a { background: url(sub/../../../features/d.png) }\n',
            'ok/Fine.css':
                ".a { background: url(sub/x.png) }\n.b { background: url(https://h/x.png) }\n.c { background: url(//h/x.png) }\n.d { background: url('/abs.png') }\n.e { filter: url(#f) }\n",
        })
        const violations = violationsIn(dir, base)
        expect(violations).toHaveLength(3)
        expect(violations.join('\n')).toContain('features/x.png')
        expect(violations.join('\n')).toContain('hooks/z.css')
        expect(violations.join('\n')).toContain('features/d.png')
    })

    it('reports nothing for a clean tree', () => {
        const { dir, base } = tree({ 'A.ts': "import { x } from '../lib/x'\n" })
        expect(violationsIn(dir, base)).toEqual([])
    })
})

describe('violation()', () => {
    const at = (rel: string) => join(DESIGN_SYSTEM, rel)

    it.each([
        ['components/common/X.tsx', '../../../lib/format'],
        ['components/common/X.tsx', '../../../components/dialogs/Modal'],
        ['components/common/X.tsx', '../../../components/form/FormField'],
        ['components/common/X.tsx', '../../../components/state/LoadingState'],
        ['components/common/X.tsx', '../Other'],
        ['components/common/X.tsx', 'react'],
        ['components/common/X.tsx', '@scope/pkg'],
    ])('allows %s -> %s', (file, spec) => {
        expect(violation(at(file), spec)).toBeUndefined()
    })

    it.each([
        ['a/b/c/d/e/f/X.tsx', '../../../../../../../auth/x'],
        ['components/common/X.tsx', '../../../../ui/src/auth/x'],
        ['components/common/X.tsx', '../.././../auth/x'],
        ['components/common/X.tsx', '../../../components/layout/Sidebar'],
        ['components/common/X.tsx', '../../../components/dialogs/ModalExtra'],
        ['components/common/X.tsx', '../../../features/x'],
    ])('rejects %s -> %s', (file, spec) => {
        expect(violation(at(file), spec)).toContain('imports')
    })
})

describe('violation() for css', () => {
    const css = join(DESIGN_SYSTEM, 'components/common/X.css')

    it.each([
        'sub/x.png',
        './x.png',
        'data:image/png;base64,AA',
        'http://h/x.png',
        'https://h/x',
        '//h/x',
        '/abs/x.png',
        '#frag',
        '',
    ])('allows %s', (spec) => {
        expect(violation(css, spec)).toBeUndefined()
    })

    it.each(['sub/../../../../features/d.png', '../../../features/x.png', 'sub/../../../../auth/y.css'])(
        'rejects %s',
        (spec) => {
            expect(violation(css, spec)).toContain('imports')
        },
    )
})

describe('cssSpecifiers()', () => {
    it('finds @import string, @import url() and url() targets, ignoring comments', () => {
        const text = [
            "@import './a.css';",
            '@import url("./b.css");',
            '@import url(./c.css);',
            '.x { background: url(../d.png) }',
            '/* @import "./e.css" */',
        ].join('\n')
        expect(cssSpecifiers(text)).toEqual(['./a.css', './b.css', './c.css', '../d.png'])
    })

    it('matches case-insensitively', () => {
        expect(cssSpecifiers('@IMPORT "./a.css"; .x { background: URL(./b.png) }')).toEqual([
            './a.css',
            './b.png',
        ])
    })
})

describe('specifiers()', () => {
    it('finds static, re-export and dynamic imports', () => {
        const text = [
            "import a from './a'",
            "import type { B } from './b'",
            "export { c } from './c'",
            "export * from './d'",
            "const e = import('./e')",
        ].join('\n')
        expect(specifiers(text)).toEqual(['./a', './b', './c', './d', './e'])
    })
})
