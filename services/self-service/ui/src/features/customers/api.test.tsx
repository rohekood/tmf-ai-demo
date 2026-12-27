import { describe, it, expect, vi } from 'vitest'
import { renderHook, waitFor, act } from '@testing-library/react'
import { createQueryWrapper } from '../../test/queryWrapper'

vi.mock('../../api/client', () => ({
    apiClient: { get: vi.fn(), post: vi.fn(), put: vi.fn(), delete: vi.fn() },
}))

import { apiClient } from '../../api/client'
import {
    useCustomers, useCustomer, useOnboardCustomer, useUpdateCustomer, useDeleteCustomer, useLogInteraction,
} from './api'

describe('customers api', () => {
    it('useCustomers builds the query string from every filter', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: [{ id: 'c1' }] })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(
            () => useCustomers({ search: 's', name: 'n', status: 'active', partyId: 'p' }), { wrapper })
        await waitFor(() => expect(result.current.data).toEqual([{ id: 'c1' }]))
        expect(apiClient.get).toHaveBeenCalledWith('/api/customers?search=s&name=n&status=active&partyId=p')
    })

    it('useCustomers without params requests an empty query', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: [] })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useCustomers(), { wrapper })
        await waitFor(() => expect(result.current.isSuccess).toBe(true))
        expect(apiClient.get).toHaveBeenCalledWith('/api/customers?')
    })

    it('useCustomer fetches by id and is disabled without one', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: { id: 'c1' } })
        const { wrapper } = createQueryWrapper()
        renderHook(() => useCustomer(undefined), { wrapper })
        expect(apiClient.get).not.toHaveBeenCalled()
        const { result } = renderHook(() => useCustomer('c1'), { wrapper })
        await waitFor(() => expect(result.current.data).toEqual({ id: 'c1' }))
        expect(apiClient.get).toHaveBeenCalledWith('/api/customers/c1')
    })

    it('useOnboardCustomer POSTs and invalidates the list', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { id: 'c1' } })
        const { wrapper, queryClient } = createQueryWrapper()
        const spy = vi.spyOn(queryClient, 'invalidateQueries')
        const { result } = renderHook(() => useOnboardCustomer(), { wrapper })
        // eslint-disable-next-line @typescript-eslint/no-explicit-any
        await act(async () => { await result.current.mutateAsync({ partyId: 'p' } as any) })
        expect(apiClient.post).toHaveBeenCalledWith('/api/customers', { partyId: 'p' })
        expect(spy).toHaveBeenCalledWith({ queryKey: ['customers'] })
    })

    it('useUpdateCustomer PUTs and caches the result', async () => {
        vi.mocked(apiClient.put).mockResolvedValue({ data: { id: 'c1', status: 'x' } })
        const { wrapper, queryClient } = createQueryWrapper()
        const { result } = renderHook(() => useUpdateCustomer(), { wrapper })
        // eslint-disable-next-line @typescript-eslint/no-explicit-any
        await act(async () => { await result.current.mutateAsync({ id: 'c1' } as any) })
        expect(apiClient.put).toHaveBeenCalledWith('/api/customers/c1', { id: 'c1' })
        expect(queryClient.getQueryData(['customers', 'c1'])).toEqual({ id: 'c1', status: 'x' })
    })

    it('useDeleteCustomer DELETEs and invalidates', async () => {
        vi.mocked(apiClient.delete).mockResolvedValue({})
        const { wrapper, queryClient } = createQueryWrapper()
        const spy = vi.spyOn(queryClient, 'invalidateQueries')
        const { result } = renderHook(() => useDeleteCustomer(), { wrapper })
        await act(async () => { await result.current.mutateAsync('c1') })
        expect(apiClient.delete).toHaveBeenCalledWith('/api/customers/c1')
        expect(spy).toHaveBeenCalled()
    })

    it('useLogInteraction POSTs and invalidates that customer', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({})
        const { wrapper, queryClient } = createQueryWrapper()
        const spy = vi.spyOn(queryClient, 'invalidateQueries')
        const { result } = renderHook(() => useLogInteraction(), { wrapper })
        // eslint-disable-next-line @typescript-eslint/no-explicit-any
        const payload = { customerId: 'c1', note: 'hi' } as any
        await act(async () => { await result.current.mutateAsync(payload) })
        expect(apiClient.post).toHaveBeenCalledWith('/api/customers/c1/interactions', payload)
        expect(spy).toHaveBeenCalledWith({ queryKey: ['customers', 'c1'] })
    })
})
