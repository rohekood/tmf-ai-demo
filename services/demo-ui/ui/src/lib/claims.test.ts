import { describe, it, expect } from 'vitest'
import { claimString, claimInitial } from './claims'

describe('claimString', () => {
    it('returns trimmed non-empty strings', () => {
        expect(claimString('  Ann ')).toBe('Ann')
    })
    it.each([12345, {}, null, undefined, '', '   ', ['a']])('returns undefined for %j', (v) => {
        expect(claimString(v)).toBeUndefined()
    })
})

describe('claimInitial', () => {
    it('prefers the name', () => expect(claimInitial('zed', 'a@b.c')).toBe('Z'))
    it('falls back to the email', () => expect(claimInitial(12345, 'a@b.c')).toBe('A'))
    it('falls back to U', () => expect(claimInitial({}, 7)).toBe('U'))
})
