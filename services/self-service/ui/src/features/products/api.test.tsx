import { describe, it, expect, vi, beforeEach } from 'vitest'
import { renderHook, waitFor } from '@testing-library/react'
import { createQueryWrapper } from '../../test/queryWrapper'

vi.mock('../../api/client', () => ({ apiClient: { get: vi.fn() } }))

import { apiClient } from '../../api/client'
import { isRouteOff, useMyProducts, useMyProductsAvailable } from './api'

beforeEach(() => vi.clearAllMocks())

const notFound = Object.assign(new Error('nf'), { response: { status: 404 } })

describe('products api', () => {
    it('requests /api/me/products with paging and returns the rows with X-Total-Count', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: [{ id: 'p1' }], headers: { 'x-result-count': '1', 'x-total-count': '41' } })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useMyProducts({ offset: 20, limit: 20 }), { wrapper })
        await waitFor(() => expect(result.current.data).toEqual({ items: [{ id: 'p1' }], total: 41 }))
        expect(apiClient.get).toHaveBeenCalledWith('/api/me/products', { params: { offset: 20, limit: 20 } })
    })

    it.each([
        ['missing', {}],
        ['not a number', { 'x-total-count': 'abc' }],
        ['negative', { 'x-total-count': '-1' }],
        ['no headers at all', undefined],
    ])('leaves the total unknown when X-Total-Count is %s', async (_name, headers) => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: [], headers })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useMyProducts({ offset: 0, limit: 20 }), { wrapper })
        await waitFor(() => expect(result.current.data).toEqual({ items: [], total: undefined }))
    })

    it('surfaces a request failure', async () => {
        vi.mocked(apiClient.get).mockRejectedValue(new Error('boom'))
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useMyProducts({ offset: 0, limit: 20 }), { wrapper })
        await waitFor(() => expect(result.current.error).toBeTruthy(), { timeout: 4000 }) // one retry, 1s later
    })

    it('does not fetch while disabled', () => {
        const { wrapper } = createQueryWrapper()
        renderHook(() => useMyProducts({ offset: 0, limit: 20 }, false), { wrapper })
        expect(apiClient.get).not.toHaveBeenCalled()
    })

    it('isRouteOff is true only for a 404', () => {
        expect(isRouteOff(notFound)).toBe(true)
        expect(isRouteOff(new Error('x'))).toBe(false)
        expect(isRouteOff(null)).toBe(false)
    })
})

describe('useMyProductsAvailable', () => {
    it('is true while loading and after a success, sharing the first-page request', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: [], headers: {} })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => ({ a: useMyProductsAvailable(true), b: useMyProducts({ offset: 0, limit: 20 }) }), { wrapper })
        expect(result.current.a).toBe(true)
        await waitFor(() => expect(result.current.b.data).toBeDefined())
        expect(result.current.a).toBe(true)
        expect(apiClient.get).toHaveBeenCalledTimes(1)
    })

    it('is false once the route answers 404, without retrying it', async () => {
        vi.mocked(apiClient.get).mockRejectedValue(notFound)
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useMyProductsAvailable(true), { wrapper })
        await waitFor(() => expect(result.current).toBe(false))
        expect(apiClient.get).toHaveBeenCalledTimes(1)
    })

    it('stays true on other failures and when disabled', async () => {
        vi.mocked(apiClient.get).mockRejectedValue(new Error('boom'))
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useMyProductsAvailable(true), { wrapper })
        await waitFor(() => expect(apiClient.get).toHaveBeenCalled())
        expect(result.current).toBe(true)
        const off = renderHook(() => useMyProductsAvailable(false), { wrapper: createQueryWrapper().wrapper })
        expect(off.result.current).toBe(true)
    })
})
