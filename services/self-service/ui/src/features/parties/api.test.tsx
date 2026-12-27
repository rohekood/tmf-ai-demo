import { describe, it, expect, vi } from 'vitest'
import { renderHook, waitFor, act } from '@testing-library/react'
import { createQueryWrapper } from '../../test/queryWrapper'

vi.mock('../../api/client', () => ({
    apiClient: { get: vi.fn(), post: vi.fn(), put: vi.fn(), delete: vi.fn() },
}))

import { apiClient } from '../../api/client'
import {
    useParties, useParty, useCreateParty, useUpdateParty, useDeleteParty, usePurgeParty,
} from './api'

describe('parties api', () => {
    it('useParties builds the query string from every filter', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: [{ id: 'p1' }] })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useParties({
            search: 's', name: 'n', givenName: 'g', familyName: 'f', tradingName: 't', type: 'individual', status: 'active',
        // eslint-disable-next-line @typescript-eslint/no-explicit-any
        } as any), { wrapper })
        await waitFor(() => expect(result.current.data).toEqual([{ id: 'p1' }]))
        expect(apiClient.get).toHaveBeenCalledWith(
            '/api/parties?search=s&name=n&givenName=g&familyName=f&tradingName=t&type=individual&status=active')
    })

    it('useParties without params requests an empty query', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: [] })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useParties(), { wrapper })
        await waitFor(() => expect(result.current.isSuccess).toBe(true))
        expect(apiClient.get).toHaveBeenCalledWith('/api/parties?')
    })

    it('useParty fetches by id and is disabled without one', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: { id: 'p1' } })
        const { wrapper } = createQueryWrapper()
        renderHook(() => useParty(undefined), { wrapper })
        expect(apiClient.get).not.toHaveBeenCalled()
        const { result } = renderHook(() => useParty('p1'), { wrapper })
        await waitFor(() => expect(result.current.data).toEqual({ id: 'p1' }))
        expect(apiClient.get).toHaveBeenCalledWith('/api/parties/p1')
    })

    it('useCreateParty POSTs and invalidates', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { id: 'p1' } })
        const { wrapper, queryClient } = createQueryWrapper()
        const spy = vi.spyOn(queryClient, 'invalidateQueries')
        const { result } = renderHook(() => useCreateParty(), { wrapper })
        // eslint-disable-next-line @typescript-eslint/no-explicit-any
        await act(async () => { await result.current.mutateAsync({ x: 1 } as any) })
        expect(apiClient.post).toHaveBeenCalledWith('/api/parties', { x: 1 })
        expect(spy).toHaveBeenCalledWith({ queryKey: ['parties'] })
    })

    it('useUpdateParty PUTs and caches', async () => {
        vi.mocked(apiClient.put).mockResolvedValue({ data: { id: 'p1', n: 2 } })
        const { wrapper, queryClient } = createQueryWrapper()
        const { result } = renderHook(() => useUpdateParty(), { wrapper })
        // eslint-disable-next-line @typescript-eslint/no-explicit-any
        await act(async () => { await result.current.mutateAsync({ id: 'p1' } as any) })
        expect(apiClient.put).toHaveBeenCalledWith('/api/parties/p1', { id: 'p1' })
        expect(queryClient.getQueryData(['parties', 'p1'])).toEqual({ id: 'p1', n: 2 })
    })

    it('useDeleteParty and usePurgeParty hit the right endpoints', async () => {
        vi.mocked(apiClient.delete).mockResolvedValue({})
        const { wrapper } = createQueryWrapper()
        const del = renderHook(() => useDeleteParty(), { wrapper })
        await act(async () => { await del.result.current.mutateAsync('p1') })
        expect(apiClient.delete).toHaveBeenCalledWith('/api/parties/p1')
        const purge = renderHook(() => usePurgeParty(), { wrapper })
        await act(async () => { await purge.result.current.mutateAsync('p1') })
        expect(apiClient.delete).toHaveBeenCalledWith('/api/parties/p1/purge')
    })
})
