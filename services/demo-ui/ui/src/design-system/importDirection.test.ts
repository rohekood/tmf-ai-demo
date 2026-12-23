import { readdirSync, readFileSync } from 'node:fs'
import { dirname, join, relative, resolve, sep } from 'node:path'
import ts from 'typescript'
import { describe, expect, it } from 'vitest'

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

/** Every non-test source file under `dir`, recursively. */
const sourceFiles = (dir: string): string[] =>
    readdirSync(dir, { withFileTypes: true }).flatMap((entry) => {
        const path = join(dir, entry.name)
        if (entry.isDirectory()) return sourceFiles(path)
        return /\.(ts|tsx)$/.test(entry.name) && !/\.test\.(ts|tsx)$/.test(entry.name) ? [path] : []
    })

/** Static imports, `export ... from` and dynamic `import()` specifiers of a source text. */
const specifiers = (text: string): string[] =>
    ts.preProcessFile(text, true, true).importedFiles.map((f) => f.fileName)

/** The violation message for one import, or undefined when it is allowed. Packages are allowed. */
const violation = (file: string, specifier: string): string | undefined => {
    if (!specifier.startsWith('.')) return undefined
    const target = relative(SRC, resolve(dirname(file), specifier)).split(sep).join('/')
    return ALLOWED.some((re) => re.test(target))
        ? undefined
        : `${relative(SRC, file)} imports "${specifier}" (resolves to src/${target})`
}

describe('design-system import direction', () => {
    const files = sourceFiles(DESIGN_SYSTEM)

    it('scans a non-empty design-system tree', () => {
        expect(files.length).toBeGreaterThan(0)
    })

    it('imports only design-system, lib and the allowed leaf components', () => {
        const violations = files.flatMap((file) =>
            specifiers(readFileSync(file, 'utf8')).flatMap((s) => violation(file, s) ?? []),
        )
        expect(violations).toEqual([])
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
