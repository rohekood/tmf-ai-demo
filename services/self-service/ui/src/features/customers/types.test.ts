import { describe, it, expect } from 'vitest'
import { getStatusColor, type CustomerStatus } from './types'

describe('getStatusColor', () => {
    it.each([
        ['active', 'green'],
        ['prospecting', 'yellow'],
        ['suspended', 'orange'],
        ['inactive', 'red'],
        ['deleted', 'red'],
        ['something-else', 'gray'],
    ])('%s -> %s', (status, color) => {
        expect(getStatusColor(status as CustomerStatus)).toBe(color)
    })
})
