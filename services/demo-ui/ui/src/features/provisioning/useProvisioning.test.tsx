import { describe, it, expect, vi } from 'vitest'
import { renderHook, waitFor } from '@testing-library/react'
import { createQueryWrapper } from '../../test/queryWrapper'

const auth = vi.hoisted(() => ({ isAuthenticated: false }))
vi.mock('../../auth/context', () => ({ useAuth: () => auth }))
vi.mock('../../api/client', () => ({ apiClient: { get: vi.fn() } }))

import { apiClient } from '../../api/client'
import { useProvisioning } from './useProvisioning'

describe('useProvisioning', () => {
    it('stays idle for anonymous users', () => {
        auth.isAuthenticated = false
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useProvisioning(), { wrapper })
        expect(result.current.isLoading).toBe(false)
        expect(result.current.status).toBeUndefined()
        expect(apiClient.get).not.toHaveBeenCalled()
    })

    it('reports status and customer id for authenticated users', async () => {
        auth.isAuthenticated = true
        vi.mocked(apiClient.get).mockResolvedValue({ data: { status: 'ready', customer: { id: 'c9' } } })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useProvisioning(), { wrapper })
        expect(result.current.isLoading).toBe(true)
        await waitFor(() => expect(result.current.status).toBe('ready'))
        expect(result.current.customerId).toBe('c9')
        expect(result.current.isError).toBe(false)
    })

    it('reports errors from the resolve call', async () => {
        auth.isAuthenticated = true
        vi.mocked(apiClient.get).mockRejectedValue(new Error('x'))
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useProvisioning(), { wrapper })
        await waitFor(() => expect(result.current.isError).toBe(true))
        expect(result.current.status).toBeUndefined()
    })

    it.each([404, 409, 502])('treats a %i from the resolve call as an error with no status', async (code) => {
        auth.isAuthenticated = true
        vi.mocked(apiClient.get).mockRejectedValue({ response: { status: code, data: { error: 'x' } } })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useProvisioning(), { wrapper })
        await waitFor(() => expect(result.current.isError).toBe(true))
        expect(result.current.status).toBeUndefined()
        expect(result.current.customerId).toBeUndefined()
    })
})
