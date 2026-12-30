import { describe, it, expect, vi, beforeEach } from 'vitest'
import { renderHook, waitFor } from '@testing-library/react'
import { createQueryWrapper } from '../../test/queryWrapper'

vi.mock('../../api/client', () => ({ apiClient: { get: vi.fn(), post: vi.fn() } }))

import { apiClient } from '../../api/client'
import { isRouteOff, terminateProduct, useMyProducts, useMyProductsAvailable, useTerminateProduct, MY_PRODUCTS_KEY } from './api'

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

describe('ending a product', () => {
    it('POSTs the terminate route of the product, id escaped, and returns the answer', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { id: 'a/b', orderId: 'o1', state: 'terminating' } })
        await expect(terminateProduct('a/b')).resolves.toEqual({ id: 'a/b', orderId: 'o1', state: 'terminating' })
        expect(apiClient.post).toHaveBeenCalledWith('/api/me/products/a%2Fb/terminate')
    })

    it('refetches the products after a successful end', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { id: 'p1', orderId: 'o1', state: 'terminating' } })
        const { wrapper, queryClient } = createQueryWrapper()
        const invalidate = vi.spyOn(queryClient, 'invalidateQueries')
        const { result } = renderHook(() => useTerminateProduct(), { wrapper })
        result.current.mutate('p1')
        await waitFor(() => expect(invalidate).toHaveBeenCalledWith({ queryKey: [MY_PRODUCTS_KEY] }))
    })

    it('stops polling when the interval function answers false', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: [{ id: 'p1', status: 'terminated' }], headers: {} })
        const { wrapper } = createQueryWrapper()
        const interval = vi.fn(() => false as const)
        renderHook(() => useMyProducts({ offset: 0, limit: 20 }, true, interval), { wrapper })
        await waitFor(() => expect(interval).toHaveBeenCalledWith({ items: [{ id: 'p1', status: 'terminated' }], total: undefined }))
    })

    it('polls the products when asked to', async () => {
        vi.useFakeTimers({ shouldAdvanceTime: true })
        try {
            vi.mocked(apiClient.get).mockResolvedValue({ data: [], headers: {} })
            const { wrapper } = createQueryWrapper()
            renderHook(() => useMyProducts({ offset: 0, limit: 20 }, true, 1000), { wrapper })
            await waitFor(() => expect(apiClient.get).toHaveBeenCalledTimes(1))
            await vi.advanceTimersByTimeAsync(1100)
            expect(vi.mocked(apiClient.get).mock.calls.length).toBeGreaterThanOrEqual(2)
        } finally {
            vi.useRealTimers()
        }
    })
})
