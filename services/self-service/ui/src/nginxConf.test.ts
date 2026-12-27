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

// The BFF rate-limits anonymous callers per client address. nginx must hand it a clean
// X-Forwarded-For: the real client, resolved only through our own proxies, never the header the
// client sent appended to.
describe('nginx.conf client address', () => {
    it('resolves the client through X-Forwarded-For from private ranges only', () => {
        expect(conf).toContain('real_ip_header X-Forwarded-For;')
        expect(conf).toContain('real_ip_recursive on;')
        const trusted = [...conf.matchAll(/^\s*set_real_ip_from (\S+);/gm)].map((m) => m[1])
        expect(trusted).toEqual(['10.0.0.0/8', '172.16.0.0/12', '192.168.0.0/16', 'fc00::/7'])
    })

    it.each(['/api/', '/ws/'])('overwrites X-Forwarded-For with the resolved client on %s', (location) => {
        const b = block(location)
        expect(b).toContain('proxy_set_header X-Forwarded-For $remote_addr;')
        expect(b).not.toContain('$proxy_add_x_forwarded_for')
    })
})
