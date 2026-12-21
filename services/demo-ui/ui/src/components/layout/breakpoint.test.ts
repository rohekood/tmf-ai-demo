import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { describe, it, expect } from 'vitest'
import { DESKTOP_QUERY, DRAWER_MAX_WIDTH_PX } from './breakpoint'

const read = (file: string) => readFileSync(resolve(__dirname, file), 'utf8')

describe('drawer breakpoint', () => {
  it('derives the desktop query from the drawer max width', () => {
    expect(DESKTOP_QUERY).toBe('(min-width: 769px)')
  })

  it.each(['Layout.css', 'Sidebar.css'])('%s uses the shared max-width', (file) => {
    const css = read(file)
    const widths = [...css.matchAll(/@media\s*\(max-width:\s*(\d+)px\)/g)].map((m) => Number(m[1]))
    expect(widths.length).toBeGreaterThan(0)
    for (const w of widths) expect(w).toBe(DRAWER_MAX_WIDTH_PX)
  })
})
