import { act, renderHook, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { ReactNode } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
    API_HEALTH_FAILURE_THRESHOLD,
    API_HEALTH_POLL_INTERVAL_MS,
    API_HEALTH_QUERY_KEY,
    API_HEALTH_TIMEOUT_MS,
    useApiHealth,
} from './useApiHealth'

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
        expect(init.cache).toBe('no-store')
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
        expect(API_HEALTH_POLL_INTERVAL_MS).toBe(10_000)
        expect(options.refetchInterval).toBe(10_000)
        expect(options.retry).toBe(false)
        expect(options.refetchIntervalInBackground).toBe(false)
    })

    it('abandons a probe that is aborted', async () => {
        fetchMock.mockImplementation((_url: string, init: RequestInit) =>
            new Promise((_resolve, reject) => init.signal!.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')))))
        const { unmount } = setup()
        await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
        unmount()
    })

    it('aborts the in-flight probe when the component unmounts', async () => {
        fetchMock.mockReturnValue(new Promise(() => {}))
        const { unmount } = setup()
        await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
        const signal = fetchMock.mock.calls[0][1].signal as AbortSignal
        expect(signal.aborted).toBe(false)
        unmount()
        await waitFor(() => expect(signal.aborted).toBe(true))
    })

    it('a non-2xx status is a failure even when the body says ok', async () => {
        vi.useFakeTimers({ shouldAdvanceTime: true })
        fetchMock.mockResolvedValue(reply('ok', 503))
        const { result } = setup()
        await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
        await act(() => vi.advanceTimersByTimeAsync(API_HEALTH_POLL_INTERVAL_MS))
        await waitFor(() => expect(result.current).toBe('offline'))
    })

    it('reads a body with surrounding whitespace as online', async () => {
        fetchMock.mockResolvedValue(reply('ok\n'))
        const { result } = setup()
        await waitFor(() => expect(result.current).toBe('online'))
    })

    it('treats a successful verdict as stale at once: a remount probes again', async () => {
        fetchMock.mockResolvedValue(reply('ok'))
        const { queryClient, result, unmount } = setup()
        await waitFor(() => expect(result.current).toBe('online'))
        expect(fetchMock).toHaveBeenCalledTimes(1)
        unmount()
        const wrapper = ({ children }: { children: ReactNode }) => (
            <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
        )
        renderHook(() => useApiHealth(), { wrapper })
        await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    })

    it('a success resets the failure count, so only consecutive failures flip it offline', async () => {
        vi.useFakeTimers({ shouldAdvanceTime: true })
        fetchMock
            .mockResolvedValueOnce(reply('ok'))
            .mockResolvedValueOnce(reply('', 503))
            .mockResolvedValueOnce(reply('ok'))
            .mockResolvedValueOnce(reply('', 503))
        const { result } = setup()
        await waitFor(() => expect(result.current).toBe('online'))
        for (let calls = 2; calls <= 4; calls++) {
            await act(() => vi.advanceTimersByTimeAsync(API_HEALTH_POLL_INTERVAL_MS))
            await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(calls))
            expect(result.current).toBe('online')
        }
    })

    it('counts a probe that outlives the timeout as a failure', async () => {
        expect(API_HEALTH_TIMEOUT_MS).toBe(5_000)
        const timeout = new AbortController()
        const timeoutSpy = vi.spyOn(AbortSignal, 'timeout').mockReturnValue(timeout.signal)
        fetchMock.mockImplementation((_url: string, init: RequestInit) =>
            new Promise((_resolve, reject) => {
                if (init.signal!.aborted) reject(new DOMException('timed out', 'TimeoutError'))
                init.signal!.addEventListener('abort', () => reject(new DOMException('timed out', 'TimeoutError')))
            }))
        vi.useFakeTimers({ shouldAdvanceTime: true })
        const { result } = setup()
        await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
        expect(timeoutSpy).toHaveBeenCalledWith(API_HEALTH_TIMEOUT_MS)
        expect(result.current).toBe('checking')
        await act(async () => timeout.abort())
        await act(() => vi.advanceTimersByTimeAsync(API_HEALTH_POLL_INTERVAL_MS))
        await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
        await waitFor(() => expect(result.current).toBe('offline'))
        timeoutSpy.mockRestore()
    })
})
