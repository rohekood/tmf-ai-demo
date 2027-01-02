import { describe, it, expect, vi, beforeEach } from 'vitest'
import { renderHook, waitFor } from '@testing-library/react'
import { createQueryWrapper } from '../../test/queryWrapper'

vi.mock('../../api/client', () => ({ apiClient: { get: vi.fn() } }))

import { apiClient } from '../../api/client'
import { fetchMyRecommendations, useMyRecommendations } from './api'

beforeEach(() => vi.clearAllMocks())

const item = { id: '1', priority: 1, productOffering: { id: 'o1', name: 'Fibre 1000' }, recommendationType: 'up-sell', reasonCode: 'faster', reason: 'Faster.' }

describe('recommendations api', () => {
    it('reads /api/me/recommendations and unwraps the list', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: { recommendations: [item] } })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useMyRecommendations(), { wrapper })
        await waitFor(() => expect(result.current.data).toEqual([item]))
        expect(apiClient.get).toHaveBeenCalledWith('/api/me/recommendations')
    })

    it('reads a reply without a list as no recommendations', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: {} })
        expect(await fetchMyRecommendations()).toEqual([])
    })

    it.each([
        ['route off (404)', Object.assign(new Error('nf'), { response: { status: 404 } })],
        ['server error', Object.assign(new Error('boom'), { response: { status: 500 } })],
        ['network failure', new Error('Network Error')],
    ])('reads a failure (%s) as no recommendations, never as an error', async (_name, err) => {
        vi.mocked(apiClient.get).mockRejectedValue(err)
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => useMyRecommendations(), { wrapper })
        await waitFor(() => expect(result.current.data).toEqual([]))
        expect(result.current.isError).toBe(false)
    })
})
