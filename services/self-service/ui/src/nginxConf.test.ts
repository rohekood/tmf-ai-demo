import { readFileSync } from 'node:fs'
import { join } from 'node:path'
import { describe, expect, it } from 'vitest'

// The sidebar's API status reads GET /readyz from the page's own origin. If nginx.conf loses the
// exact-match location (or moves it behind the SPA fallback) the UI image answers 200 with
// index.html and the probe silently stops meaning anything; nothing else exercises the real file.
const conf = readFileSync(join(__dirname, '..', 'nginx.conf'), 'utf8')

/** The text of the `location <header> { ... }` block (it ends at the first closing brace on its own line). */
const block = (header: string): string => {
    const start = conf.indexOf(`location ${header} {`)
    expect(start, `location ${header}`).toBeGreaterThanOrEqual(0)
    return conf.slice(start, conf.indexOf('\n    }', start))
}

describe('nginx.conf /readyz route', () => {
    it('is an exact-match location', () => {
        expect(conf).toMatch(/^\s*location = \/readyz \{/m)
    })

    it('proxies to the BFF readiness route', () => {
        expect(block('= /readyz')).toContain('proxy_pass http://${BFF_HOST}:8080/readyz;')
    })

    it('comes before the SPA fallback location', () => {
        const fallback = conf.indexOf('location / {')
        expect(fallback).toBeGreaterThan(0)
        expect(conf.indexOf('location = /readyz {')).toBeLessThan(fallback)
        expect(block('/')).toContain('try_files $uri $uri/ /index.html;')
    })
})
