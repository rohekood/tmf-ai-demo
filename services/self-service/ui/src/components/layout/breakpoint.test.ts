import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { describe, it, expect } from 'vitest'
import { DESKTOP_QUERY, DRAWER_MAX_WIDTH_PX } from './breakpoint'

const read = (file: string) => readFileSync(resolve(__dirname, file), 'utf8')

/**
 * Every max-width (in px) used by a media query in the CSS. Throws on any
 * max-width in a media prelude that is not a plain `(max-width: Npx)` feature
 * (rem/em units, range syntax, ...) so it cannot be silently skipped.
 */
function mediaMaxWidthsPx(css: string): number[] {
  const widths: number[] = []
  for (const [, prelude] of css.replace(/\/\*[\s\S]*?\*\//g, ' ').matchAll(/@media([^{]*)\{/gi)) {
    const mentions = (prelude.match(/max-width/gi) ?? []).length
    const parsed = [...prelude.matchAll(/\(\s*max-width\s*:\s*(\d+)px\s*\)/gi)]
    if (parsed.length !== mentions) {
      throw new Error(`Unrecognised max-width in media query:${prelude}`)
    }
    widths.push(...parsed.map((m) => Number(m[1])))
  }
  return widths
}

describe('mediaMaxWidthsPx', () => {
  it('parses plain and screen-qualified px queries', () => {
    const css = '@media (max-width: 768px) { a{} } @media screen and (max-width:600px) and (orientation: portrait) { b{} }'
    expect(mediaMaxWidthsPx(css)).toEqual([768, 600])
  })

  it('ignores media queries without max-width', () => {
    expect(mediaMaxWidthsPx('@media (min-width: 769px) { a{} }')).toEqual([])
  })

  it('matches the at-rule case-insensitively', () => {
    expect(mediaMaxWidthsPx('@MEDIA (max-width: 100px) { a{} }')).toEqual([100])
  })

  it('ignores comments, including a brace inside one', () => {
    const css = '/* @media (max-width: 1px) { */ @media /* { */ (max-width: 100px) { a{} }'
    expect(mediaMaxWidthsPx(css)).toEqual([100])
  })

  it.each([
    '@media (max-width: 48rem) { a{} }',
    '@media (max-width: 48em) { a{} }',
    '@media (width <= 768px) and (max-width: 48rem) { a{} }',
    '@media (max-width: calc(100px + 1px)) { a{} }',
  ])('fails loudly on %s', (css) => {
    expect(() => mediaMaxWidthsPx(css)).toThrow(/Unrecognised max-width/)
  })
})

describe('drawer breakpoint', () => {
  it('derives the desktop query from the drawer max width', () => {
    expect(DESKTOP_QUERY).toBe('(min-width: 769px)')
  })

  it.each(['Layout.css', 'Sidebar.css'])('%s uses the shared max-width', (file) => {
    const css = read(file)
    const widths = mediaMaxWidthsPx(css)
    expect(widths.length).toBeGreaterThan(0)
    for (const w of widths) expect(w).toBe(DRAWER_MAX_WIDTH_PX)
  })
})
