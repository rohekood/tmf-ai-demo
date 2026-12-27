import { describe, it, expect } from 'vitest'
import { rowName } from './rowName'

describe('rowName', () => {
    it('returns the trimmed name when present', () => {
        expect(rowName('  Gold Plan ', 'offering', 'o1')).toBe('Gold Plan')
    })
    it.each([[''], ['   '], [undefined], [null]])('falls back to the kind and id for %j', (name) => {
        expect(rowName(name, 'offering', 'o1')).toBe('offering o1')
    })
    it('falls back to the kind alone when the id is missing too', () => {
        expect(rowName(undefined, 'offering', undefined)).toBe('offering')
    })
})
