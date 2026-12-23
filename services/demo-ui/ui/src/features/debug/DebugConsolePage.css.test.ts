import { readFileSync } from 'node:fs'
import { join } from 'node:path'
import { describe, it, expect } from 'vitest'

// jsdom does not lay out CSS, so the narrow-layout contract is pinned on the stylesheet text; the smoke run
// (debug-console-layout-narrow) measures the real boxes at 390px.
const css = readFileSync(join(process.cwd(), 'src/features/debug/DebugConsolePage.css'), 'utf8')

describe('DebugConsolePage.css narrow layout', () => {
    it('stacks the filter panel above the feed in a single column at 1024px and below', () => {
        const block = css.match(/@media \(max-width: 1024px\) \{\s*\.console-layout \{([^}]*)\}/)
        expect(block?.[1]).toContain('grid-template-columns: minmax(0, 1fr)')
    })

    it('switches the message pane at once on phones instead of sliding it over the feed', () => {
        const block = css.match(/@media \(max-width: 640px\), \(prefers-reduced-motion: reduce\) \{([^}]*)\}/)
        expect(block?.[1]).toContain('.console-details.is-open')
        expect(block?.[1]).toContain('transition: none')
    })
})
