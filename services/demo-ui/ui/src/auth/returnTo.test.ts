import { describe, it, expect, vi, afterEach } from 'vitest'
import { safeReturnTo } from './returnTo'

describe('safeReturnTo', () => {
    afterEach(() => vi.unstubAllGlobals())

    it('sends the value to / when it cannot be resolved as a URL', () => {
        vi.stubGlobal('URL', class { constructor() { throw new TypeError('Invalid URL') } })
        expect(safeReturnTo('/customers')).toBe('/')
    })

    it.each(['/', '/customers', '/customers?x=1#top', '/%2F%2Fevil.com'])('keeps the same-origin path %s', (p) => {
        expect(safeReturnTo(p)).toBe(p)
    })

    it.each(['//evil.com', 'https://evil.com', '/\\evil.com', 'evil.com', '', undefined, null, 42,
        '/\t/evil.com', '/\n/evil.com', '/\r/evil.com', 'javascript:alert(1)', ' //evil.com', '\u2028//evil.com',
        '/.//evil.com', '/a/..//evil.com', '/%2e//evil.com', '/..//evil.com', '/./\t/evil.com'])(
        'sends %j to /',
        (p) => {
            expect(safeReturnTo(p)).toBe('/')
        },
    )

    // Re-resolving the candidate is normally a fixed point; these stub URL so the guards can be exercised.
    const stubSecondResolution = (second: { origin: string; pathname: string; search: string; hash: string }) => {
        const first = { origin: window.location.origin, pathname: '/ok', search: '', hash: '' }
        let calls = 0
        vi.stubGlobal('URL', class { constructor() { return calls++ === 0 ? first : second } })
    }

    it('sends the value to / when re-resolving the candidate changes origin', () => {
        stubSecondResolution({ origin: 'http://evil.com', pathname: '/ok', search: '', hash: '' })
        expect(safeReturnTo('/ok')).toBe('/')
    })

    it('sends the value to / when the candidate is not a fixed point of resolution', () => {
        stubSecondResolution({ origin: window.location.origin, pathname: '/other', search: '', hash: '' })
        expect(safeReturnTo('/ok')).toBe('/')
    })

    it('keeps an encoded U+2028 inside a same-origin path', () => {
        expect(safeReturnTo('/\u2028//evil.com')).toBe('/%E2%80%A8//evil.com')
    })

    it('never leaves the origin for generated dot-segment / separator combinations', () => {
        const origin = window.location.origin
        const prefixes = ['/', '/.', '/..', '/a/..', '/%2e', '/%2e%2e']
        const seps = ['/', '\\', '\t', '\n', '\r', '%2f', '%5c']
        const cases: string[] = []
        for (const p of prefixes) for (const s of seps) for (const s2 of ['/', '\\']) cases.push(`${p}${s}${s2}evil.com`)
        expect(cases.length).toBeGreaterThanOrEqual(50)
        for (const x of cases) {
            const out = safeReturnTo(x)
            expect(new URL(out, origin).origin, x).toBe(origin)
            expect(out.startsWith('//'), x).toBe(false)
            expect(out.startsWith('/\\'), x).toBe(false)
        }
    })
})
