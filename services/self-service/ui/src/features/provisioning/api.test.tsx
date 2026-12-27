import { describe, it, expect, vi } from 'vitest'
import { renderHook, waitFor, act } from '@testing-library/react'
import { createQueryWrapper } from '../../test/queryWrapper'

vi.mock('../../api/client', () => ({
    apiClient: { get: vi.fn(), post: vi.fn() },
}))

import { apiClient } from '../../api/client'
import {
    resolveCustomer, provisionCustomer, useResolveCustomer, useProvisionCustomer, meCustomerQueryKey,
} from './api'

describe('provisioning api', () => {
    it('resolveCustomer GETs /api/me/customer and unwraps data', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: { status: 'ready', partyId: 'p1' } })
        await expect(resolveCustomer()).resolves.toEqual({ status: 'ready', partyId: 'p1' })
        expect(apiClient.get).toHaveBeenCalledWith('/api/me/customer')
    })

    it('provisionCustomer POSTs the request', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { status: 'ready' } })
        const req = { givenName: 'A', familyName: 'B' }
        await expect(provisionCustomer(req)).resolves.toEqual({ status: 'ready' })
        expect(apiClient.post).toHaveBeenCalledWith('/api/me/provision', req)
    })

    it('useResolveCustomer only fetches when enabled', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: { status: 'needs_party' } })
        const off = createQueryWrapper()
        renderHook(() => useResolveCustomer(false), { wrapper: off.wrapper })
        expect(apiClient.get).not.toHaveBeenCalled()

        const on = createQueryWrapper()
        const { result } = renderHook(() => useResolveCustomer(true), { wrapper: on.wrapper })
        await waitFor(() => expect(result.current.data).toEqual({ status: 'needs_party' }))
        expect(on.queryClient.getQueryData(meCustomerQueryKey)).toEqual({ status: 'needs_party' })
    })

    it('useProvisionCustomer runs the mutation', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { status: 'ready' } })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useProvisionCustomer(), { wrapper })
        await act(async () => { await result.current.mutateAsync({ givenName: 'A', familyName: 'B' }) })
        expect(apiClient.post).toHaveBeenCalledTimes(1)
    })
})
