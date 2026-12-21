import { describe, it, expect, vi } from 'vitest'
import { renderHook, waitFor, act } from '@testing-library/react'
import { createQueryWrapper } from '../../test/queryWrapper'

vi.mock('../../api/client', () => ({
    apiClient: { get: vi.fn(), post: vi.fn(), delete: vi.fn() },
}))

import { apiClient } from '../../api/client'
import * as api from './api'

describe('ordering api functions', () => {
    it('checkQualification POSTs the address', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { available: true } })
        await expect(api.checkQualification({ address: {} } as never)).resolves.toEqual({ available: true })
        expect(apiClient.post).toHaveBeenCalledWith('/api/qualification/check', { address: {} })
    })
    it('getQualificationSession GETs by id', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: { id: 's' } })
        await expect(api.getQualificationSession('s1')).resolves.toEqual({ id: 's' })
        expect(apiClient.get).toHaveBeenCalledWith('/api/qualification/session/s1')
    })
    it('addCartItem POSTs the item', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { cartId: 'c1' } })
        await expect(api.addCartItem({ offeringId: 'o' } as never)).resolves.toEqual({ cartId: 'c1' })
        expect(apiClient.post).toHaveBeenCalledWith('/api/cart/items', { offeringId: 'o' })
    })
    it('getCart and removeCartItem hit cart endpoints', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: { id: 'c1' } })
        await expect(api.getCart('c1')).resolves.toEqual({ id: 'c1' })
        expect(apiClient.get).toHaveBeenCalledWith('/api/cart/c1')
        vi.mocked(apiClient.delete).mockResolvedValue({})
        await api.removeCartItem('c1', 'i1')
        expect(apiClient.delete).toHaveBeenCalledWith('/api/cart/c1/items/i1')
    })
    it('checkout POSTs and getSagaStatus GETs', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { sagaId: 'sg' } })
        await expect(api.checkout({ cartId: 'c' } as never)).resolves.toEqual({ sagaId: 'sg' })
        expect(apiClient.post).toHaveBeenCalledWith('/api/orders/checkout', { cartId: 'c' })
        vi.mocked(apiClient.get).mockResolvedValue({ data: { status: 'COMPLETED' } })
        await expect(api.getSagaStatus('sg')).resolves.toEqual({ status: 'COMPLETED' })
        expect(apiClient.get).toHaveBeenCalledWith('/api/orders/saga/sg')
    })
})

describe('ordering hooks', () => {
    it('queries are disabled without an id', () => {
        vi.mocked(apiClient.get).mockClear()
        const { wrapper } = createQueryWrapper()
        renderHook(() => api.useQualificationSession(), { wrapper })
        renderHook(() => api.useCart(), { wrapper })
        renderHook(() => api.useSagaStatus(), { wrapper })
        expect(apiClient.get).not.toHaveBeenCalled()
    })

    it('queries fetch with an id', async () => {
        vi.mocked(apiClient.get).mockImplementation(async (url: string) => ({ data: { url } }))
        const { wrapper } = createQueryWrapper()
        const q = renderHook(() => api.useQualificationSession('s1'), { wrapper })
        const c = renderHook(() => api.useCart('c1'), { wrapper })
        await waitFor(() => expect(q.result.current.data).toEqual({ url: '/api/qualification/session/s1' }))
        await waitFor(() => expect(c.result.current.data).toEqual({ url: '/api/cart/c1' }))
    })

    it('mutations call through', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { ok: 1 } })
        vi.mocked(apiClient.delete).mockResolvedValue({})
        const { wrapper } = createQueryWrapper()
        const a = renderHook(() => api.useCheckQualification(), { wrapper })
        const b = renderHook(() => api.useAddCartItem(), { wrapper })
        const d = renderHook(() => api.useRemoveCartItem(), { wrapper })
        const e = renderHook(() => api.useCheckout(), { wrapper })
        await act(async () => {
            await a.result.current.mutateAsync({} as never)
            await b.result.current.mutateAsync({} as never)
            await d.result.current.mutateAsync({ cartId: 'c', itemId: 'i' })
            await e.result.current.mutateAsync({} as never)
        })
        expect(apiClient.delete).toHaveBeenCalledWith('/api/cart/c/items/i')
        expect(apiClient.post).toHaveBeenCalledTimes(3)
    })

    it('saga status polls every 3s until COMPLETED or FAILED', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: { status: 'RUNNING' } })
        const { wrapper, queryClient } = createQueryWrapper()
        renderHook(() => api.useSagaStatus('sg'), { wrapper })
        await waitFor(() => expect(apiClient.get).toHaveBeenCalled())
        const options = queryClient.getQueryCache().find({ queryKey: ['sagaStatus', 'sg'] })!.options as unknown as { refetchInterval: unknown }
        const interval = options.refetchInterval as (q: { state: { data?: { status: string } } }) => number | false
        expect(interval({ state: { data: undefined } })).toBe(3000)
        expect(interval({ state: { data: { status: 'RUNNING' } } })).toBe(3000)
        expect(interval({ state: { data: { status: 'COMPLETED' } } })).toBe(false)
        expect(interval({ state: { data: { status: 'FAILED' } } })).toBe(false)
    })

    it('retries saga status 404s (saga not created yet) longer than other errors', () => {
        const notFound = { response: { status: 404 } }
        expect(api.shouldRetrySagaStatus(9, notFound)).toBe(true)
        expect(api.shouldRetrySagaStatus(10, notFound)).toBe(false)
        expect(api.shouldRetrySagaStatus(2, { response: { status: 500 } })).toBe(true)
        expect(api.shouldRetrySagaStatus(3, { response: { status: 500 } })).toBe(false)
        expect(api.shouldRetrySagaStatus(1, new Error('network'))).toBe(true)
        expect(api.shouldRetrySagaStatus(3, new Error('network'))).toBe(false)
    })
})
