import { describe, it, expect, vi, beforeEach } from 'vitest'
import { renderHook, waitFor } from '@testing-library/react'
import { createQueryWrapper } from '../../test/queryWrapper'

vi.mock('../../api/client', () => ({ apiClient: { get: vi.fn() } }))

import { apiClient } from '../../api/client'
import { isRouteOff, useMyLoyaltyAccount, useMyNotifications, useMyNotificationsAvailable } from './api'

beforeEach(() => vi.clearAllMocks())

const notFound = Object.assign(new Error('nf'), { response: { status: 404 } })

describe('engagement api', () => {
    it('requests /api/me/notifications with paging and returns the rows with X-Total-Count', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: { notifications: [{ id: 'm1' }] }, headers: { 'x-total-count': '41' } })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useMyNotifications({ offset: 20, limit: 20 }), { wrapper })
        await waitFor(() => expect(result.current.data).toEqual({ items: [{ id: 'm1' }], total: 41 }))
        expect(apiClient.get).toHaveBeenCalledWith('/api/me/notifications', { params: { offset: 20, limit: 20 } })
    })

    it.each([
        ['missing', {}],
        ['not a number', { 'x-total-count': 'abc' }],
        ['negative', { 'x-total-count': '-1' }],
        ['no headers at all', undefined],
    ])('leaves the total unknown when X-Total-Count is %s', async (_name, headers) => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: { notifications: [] }, headers })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useMyNotifications({ offset: 0, limit: 20 }), { wrapper })
        await waitFor(() => expect(result.current.data).toEqual({ items: [], total: undefined }))
    })

    it('does not fetch while disabled', () => {
        const { wrapper } = createQueryWrapper()
        renderHook(() => useMyNotifications({ offset: 0, limit: 20 }, false), { wrapper })
        renderHook(() => useMyLoyaltyAccount(false), { wrapper })
        expect(apiClient.get).not.toHaveBeenCalled()
    })

    it('returns the points account, or null when the customer has none', async () => {
        const { wrapper } = createQueryWrapper()
        vi.mocked(apiClient.get).mockResolvedValueOnce({ data: { account: { id: 'a1', balance: { amount: 5, unit: 'point' } } } })
        const first = renderHook(() => useMyLoyaltyAccount(), { wrapper })
        await waitFor(() => expect(first.result.current.data).toEqual({ id: 'a1', balance: { amount: 5, unit: 'point' } }))
        expect(apiClient.get).toHaveBeenCalledWith('/api/me/loyalty')

        const { wrapper: other } = createQueryWrapper()
        vi.mocked(apiClient.get).mockResolvedValueOnce({ data: { account: null } })
        const second = renderHook(() => useMyLoyaltyAccount(), { wrapper: other })
        await waitFor(() => expect(second.result.current.data).toBeNull())
    })

    it('isRouteOff is true only for a 404', () => {
        expect(isRouteOff(notFound)).toBe(true)
        expect(isRouteOff(new Error('x'))).toBe(false)
        expect(isRouteOff(null)).toBe(false)
    })

    it('does not retry a 404 but retries another failure once', async () => {
        const { wrapper } = createQueryWrapper()
        vi.mocked(apiClient.get).mockRejectedValue(notFound)
        const { result } = renderHook(() => useMyNotifications({ offset: 0, limit: 20 }), { wrapper })
        await waitFor(() => expect(result.current.error).toBeTruthy())
        expect(apiClient.get).toHaveBeenCalledTimes(1)
    })

    it('useMyNotificationsAvailable is false only after a 404', async () => {
        const { wrapper } = createQueryWrapper()
        vi.mocked(apiClient.get).mockRejectedValue(notFound)
        const { result } = renderHook(() => useMyNotificationsAvailable(true), { wrapper })
        await waitFor(() => expect(result.current).toBe(false))

        const { wrapper: ok } = createQueryWrapper()
        vi.mocked(apiClient.get).mockResolvedValue({ data: { notifications: [] }, headers: {} })
        const good = renderHook(() => useMyNotificationsAvailable(true), { wrapper: ok })
        await waitFor(() => expect(apiClient.get).toHaveBeenCalledTimes(2))
        expect(good.result.current).toBe(true)
    })
})
