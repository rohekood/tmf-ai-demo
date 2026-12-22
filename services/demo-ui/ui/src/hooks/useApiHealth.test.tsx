import { act, renderHook, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { ReactNode } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { API_HEALTH_FAILURE_THRESHOLD, API_HEALTH_POLL_INTERVAL_MS, API_HEALTH_QUERY_KEY, useApiHealth } from './useApiHealth'

const reply = (body: string, status = 200) => new Response(body, { status })

function setup() {
    const queryClient = new QueryClient()
    const wrapper = ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    )
    return { queryClient, ...renderHook(() => useApiHealth(), { wrapper }) }
}

describe('useApiHealth', () => {
    const fetchMock = vi.fn()
    beforeEach(() => {
        fetchMock.mockReset()
        vi.stubGlobal('fetch', fetchMock)
    })
    afterEach(() => {
        vi.useRealTimers()
        vi.unstubAllGlobals()
    })

    it('is checking until the first probe settles, then online', async () => {
        let resolve!: (r: Response) => void
        fetchMock.mockReturnValueOnce(new Promise<Response>((r) => { resolve = r }))
        const { result } = setup()
        expect(result.current).toBe('checking')
        await act(async () => resolve(reply('ok')))
        await waitFor(() => expect(result.current).toBe('online'))
    })

    it('probes the public readiness route without credentials or a token', async () => {
        fetchMock.mockResolvedValue(reply('ok'))
        setup()
        await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
        const [url, init] = fetchMock.mock.calls[0]
        expect(url).toBe('/readyz')
        expect(init.credentials).toBe('omit')
        expect(init.headers).toBeUndefined()
    })

    it('a 503, a thrown fetch and an SPA fallback page all count as failures', async () => {
        vi.useFakeTimers({ shouldAdvanceTime: true })
        fetchMock
            .mockResolvedValueOnce(reply('broker connection not ready', 503))
            .mockRejectedValueOnce(new TypeError('network'))
        const { result } = setup()
        await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
        expect(result.current).toBe('checking')
        await act(() => vi.advanceTimersByTimeAsync(API_HEALTH_POLL_INTERVAL_MS))
        await waitFor(() => expect(result.current).toBe('offline'))

        fetchMock.mockResolvedValueOnce(reply('<!doctype html>'))
        await act(() => vi.advanceTimersByTimeAsync(API_HEALTH_POLL_INTERVAL_MS))
        await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(3))
        expect(result.current).toBe('offline')
    })

    it(`needs ${API_HEALTH_FAILURE_THRESHOLD} consecutive failures to flip an online API to offline, and recovers on one success`, async () => {
        vi.useFakeTimers({ shouldAdvanceTime: true })
        fetchMock.mockResolvedValueOnce(reply('ok')).mockResolvedValueOnce(reply('', 503))
        const { result } = setup()
        await waitFor(() => expect(result.current).toBe('online'))
        await act(() => vi.advanceTimersByTimeAsync(API_HEALTH_POLL_INTERVAL_MS))
        await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
        expect(result.current).toBe('online')

        fetchMock.mockResolvedValueOnce(reply('', 503))
        await act(() => vi.advanceTimersByTimeAsync(API_HEALTH_POLL_INTERVAL_MS))
        await waitFor(() => expect(result.current).toBe('offline'))

        fetchMock.mockResolvedValueOnce(reply('ok'))
        await act(() => vi.advanceTimersByTimeAsync(API_HEALTH_POLL_INTERVAL_MS))
        await waitFor(() => expect(result.current).toBe('online'))
    })

    it('polls on an interval that is not kept running in a hidden tab', async () => {
        fetchMock.mockResolvedValue(reply('ok'))
        const { queryClient } = setup()
        await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
        const options = queryClient.getQueryCache().find({ queryKey: API_HEALTH_QUERY_KEY })!.observers[0].options
        expect(options.refetchInterval).toBe(API_HEALTH_POLL_INTERVAL_MS)
        expect(options.refetchIntervalInBackground).toBe(false)
    })

    it('abandons a probe that is aborted', async () => {
        fetchMock.mockImplementation((_url: string, init: RequestInit) =>
            new Promise((_resolve, reject) => init.signal!.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')))))
        const { unmount } = setup()
        await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
        unmount()
    })
})
