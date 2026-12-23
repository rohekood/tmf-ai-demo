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

/** Every .ts/.tsx file under `dir`, recursively. Test files are walked too: they obey the same direction. */
const sourceFiles = (dir: string): string[] =>
    readdirSync(dir, { withFileTypes: true }).flatMap((entry) => {
        const path = join(dir, entry.name)
        if (entry.isDirectory()) return sourceFiles(path)
        return /\.(ts|tsx)$/.test(entry.name) ? [path] : []
    })

/** Static imports, `export ... from` and dynamic `import()` specifiers of a source text. */
const specifiers = (text: string): string[] =>
    ts.preProcessFile(text, true, true).importedFiles.map((f) => f.fileName)

/** The violation message for one import, or undefined when it is allowed. Packages are allowed. */
const violation = (file: string, specifier: string, src: string = SRC): string | undefined => {
    if (!specifier.startsWith('.')) return undefined
    const target = relative(src, resolve(dirname(file), specifier)).split(sep).join('/')
    return ALLOWED.some((re) => re.test(target))
        ? undefined
        : `${relative(src, file)} imports "${specifier}" (resolves to ${target})`
}

/** Every violation found by walking `dir`, resolving imports as if `dir` were src/design-system. */
const violationsIn = (dir: string, src: string = SRC): string[] =>
    sourceFiles(dir).flatMap((file) =>
        specifiers(readFileSync(file, 'utf8')).flatMap((s) => violation(file, s, src) ?? []),
    )

describe('design-system import direction', () => {
    const files = sourceFiles(DESIGN_SYSTEM)

    it('scans a non-empty design-system tree', () => {
        expect(files.length).toBeGreaterThan(0)
    })

    it('imports only design-system, lib and the allowed leaf components', () => {
        expect(violationsIn(DESIGN_SYSTEM)).toEqual([])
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
