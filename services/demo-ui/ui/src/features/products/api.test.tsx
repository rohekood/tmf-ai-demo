import { describe, it, expect, vi, beforeEach } from 'vitest'
import { renderHook, waitFor } from '@testing-library/react'
import { createQueryWrapper } from '../../test/queryWrapper'

vi.mock('../../api/client', () => ({ apiClient: { get: vi.fn() } }))

import { apiClient } from '../../api/client'
import { useMyProducts } from './api'

beforeEach(() => vi.clearAllMocks())

describe('products api', () => {
    it('requests /api/me/products with paging and returns the rows', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: [{ id: 'p1' }], headers: { 'x-result-count': '1' } })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useMyProducts({ offset: 20, limit: 20 }), { wrapper })
        await waitFor(() => expect(result.current.data).toEqual([{ id: 'p1' }]))
        expect(apiClient.get).toHaveBeenCalledWith('/api/me/products', { params: { offset: 20, limit: 20 } })
    })

    it('surfaces a request failure', async () => {
        vi.mocked(apiClient.get).mockRejectedValue(new Error('boom'))
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useMyProducts({ offset: 0, limit: 20 }), { wrapper })
        await waitFor(() => expect(result.current.error).toBeTruthy())
    })
})
