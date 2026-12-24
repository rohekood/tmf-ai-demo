import { describe, it, expect, vi, beforeEach } from 'vitest'
import { renderHook, waitFor } from '@testing-library/react'
import { createQueryWrapper } from '../../test/queryWrapper'

vi.mock('../../api/client', () => ({ apiClient: { get: vi.fn() } }))

import { apiClient } from '../../api/client'
import { useMyProducts } from './api'

beforeEach(() => vi.clearAllMocks())

describe('products api', () => {
    it('requests /api/me/products with paging and reads X-Result-Count', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: [{ id: 'p1' }], headers: { 'x-result-count': '42' } })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useMyProducts({ offset: 20, limit: 20 }), { wrapper })
        await waitFor(() => expect(result.current.data).toEqual({ products: [{ id: 'p1' }], total: 42 }))
        expect(apiClient.get).toHaveBeenCalledWith('/api/me/products', { params: { offset: 20, limit: 20 } })
    })

    it('leaves total undefined when the count header is missing or not a number', async () => {
        const { wrapper } = createQueryWrapper()
        vi.mocked(apiClient.get).mockResolvedValueOnce({ data: [], headers: {} })
        const a = renderHook(() => useMyProducts({ offset: 0, limit: 5 }), { wrapper })
        await waitFor(() => expect(a.result.current.data).toEqual({ products: [], total: undefined }))
        vi.mocked(apiClient.get).mockResolvedValueOnce({ data: [], headers: { 'x-result-count': 'abc' } })
        const b = renderHook(() => useMyProducts({ offset: 5, limit: 5 }), { wrapper })
        await waitFor(() => expect(b.result.current.data).toEqual({ products: [], total: undefined }))
        vi.mocked(apiClient.get).mockResolvedValueOnce({ data: [] })
        const c = renderHook(() => useMyProducts({ offset: 10, limit: 5 }), { wrapper })
        await waitFor(() => expect(c.result.current.data).toEqual({ products: [], total: undefined }))
    })

    it('surfaces a request failure', async () => {
        vi.mocked(apiClient.get).mockRejectedValue(new Error('boom'))
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useMyProducts({ offset: 0, limit: 20 }), { wrapper })
        await waitFor(() => expect(result.current.error).toBeTruthy())
    })
})
