import { describe, it, expect } from 'vitest'
import { safeReturnTo } from './returnTo'

describe('safeReturnTo', () => {
    it.each(['/', '/customers', '/customers?x=1#top'])('keeps the same-origin path %s', (p) => {
        expect(safeReturnTo(p)).toBe(p)
    })

    it.each(['//evil.com', 'https://evil.com', '/\\evil.com', 'evil.com', '', undefined, null, 42])(
        'sends %s to /',
        (p) => {
            expect(safeReturnTo(p)).toBe('/')
        },
    )
})
