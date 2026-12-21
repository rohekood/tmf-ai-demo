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
        '/\t/evil.com', '/\n/evil.com', '/\r/evil.com', 'javascript:alert(1)', ' //evil.com'])(
        'sends %j to /',
        (p) => {
            expect(safeReturnTo(p)).toBe('/')
        },
    )
})
