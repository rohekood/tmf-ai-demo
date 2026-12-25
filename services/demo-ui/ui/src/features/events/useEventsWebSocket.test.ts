import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { renderHook, act } from '@testing-library/react'
import { useEventsWebSocket } from './useEventsWebSocket'
import { MAX_RECONNECT_ATTEMPTS } from '../debug/useDebugWebSocket'

const auth = vi.hoisted(() => ({
    value: { isAuthenticated: true, getAccessTokenSilently: vi.fn() },
}))
vi.mock('../../auth/context', () => ({ useAuth: () => auth.value }))

class FakeWebSocket {
    static instances: FakeWebSocket[] = []
    onopen: (() => void) | null = null
    onmessage: ((e: { data: string }) => void) | null = null
    onclose: (() => void) | null = null
    onerror: (() => void) | null = null
    close = vi.fn(() => { this.onclose?.() })
    url: string
    protocols: string[]
    constructor(url: string, protocols: string[]) {
        this.url = url
        this.protocols = protocols
        FakeWebSocket.instances.push(this)
    }
}

const last = () => FakeWebSocket.instances[FakeWebSocket.instances.length - 1]
const flush = (ms = 0) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })

beforeEach(() => {
    vi.useFakeTimers()
    FakeWebSocket.instances = []
    vi.stubGlobal('WebSocket', FakeWebSocket)
    auth.value = { isAuthenticated: true, getAccessTokenSilently: vi.fn().mockResolvedValue('jwt') }
})
afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
})

describe('useEventsWebSocket', () => {
    it('does not connect when unauthenticated', async () => {
        auth.value = { isAuthenticated: false, getAccessTokenSilently: vi.fn() }
        const { result } = renderHook(() => useEventsWebSocket())
        await flush()
        expect(FakeWebSocket.instances).toHaveLength(0)
        expect(result.current.isConnected).toBe(false)
    })

    it('sends the JWT as a subprotocol, never in the URL, and no client id', async () => {
        const { result } = renderHook(() => useEventsWebSocket())
        await flush()
        expect(last().protocols).toEqual(['tmf.v1', 'access_token.jwt'])
        expect(last().url).toMatch(/\/ws\/events$/)
        expect(last().url).not.toContain('jwt')
        act(() => last().onopen!())
        expect(result.current.status).toBe('live')
        expect(result.current.isConnected).toBe(true)
    })

    it('collects events (newest first, capped) and ignores malformed frames', async () => {
        const err = vi.spyOn(console, 'error').mockImplementation(() => {})
        const { result } = renderHook(() => useEventsWebSocket())
        await flush()
        act(() => last().onmessage!({ data: '{"n":1}' }))
        act(() => last().onmessage!({ data: '{"n":2}' }))
        act(() => last().onmessage!({ data: 'nope' }))
        expect(result.current.events).toEqual([{ n: 2 }, { n: 1 }])
        expect(err).toHaveBeenCalledTimes(1)
        for (let i = 0; i < 120; i++) act(() => last().onmessage!({ data: `{"i":${i}}` }))
        expect(result.current.events).toHaveLength(100)
    })

    it('reconnects with backoff after a close, resets on open, and gives up', async () => {
        const { result } = renderHook(() => useEventsWebSocket())
        await flush()
        act(() => last().onclose!())
        act(() => last().onclose!()) // a reconnect is already pending: ignored
        expect(result.current.status).toBe('reconnecting')
        await flush(1000)
        expect(FakeWebSocket.instances).toHaveLength(2)
        act(() => last().onopen!())
        expect(result.current.status).toBe('live')

        for (let i = 0; i < MAX_RECONNECT_ATTEMPTS; i++) {
            act(() => last().onclose!())
            await flush(30000)
        }
        act(() => last().onclose!())
        expect(result.current.status).toBe('offline')
    })

    it('closes a failing socket and retries when the token cannot be fetched', async () => {
        const { result } = renderHook(() => useEventsWebSocket())
        await flush()
        act(() => last().onerror!())
        expect(last().close).toHaveBeenCalled()
        expect(result.current.status).toBe('reconnecting')

        auth.value.getAccessTokenSilently.mockRejectedValue(new Error('no token'))
        await flush(1000)
        expect(FakeWebSocket.instances).toHaveLength(1) // no token, no socket
        expect(result.current.status).toBe('reconnecting')
    })

    it('closes without reconnecting on unmount and cancels a pending retry', async () => {
        const { unmount } = renderHook(() => useEventsWebSocket())
        await flush()
        const ws = last()
        unmount()
        expect(ws.close).toHaveBeenCalled()
        expect(FakeWebSocket.instances).toHaveLength(1)

        const second = renderHook(() => useEventsWebSocket())
        await flush()
        act(() => last().onclose!())
        second.unmount()
        await flush(60000)
        expect(FakeWebSocket.instances).toHaveLength(2)

        // unmount before the socket was ever created
        const third = renderHook(() => useEventsWebSocket())
        third.unmount()
        await flush()
    })

    it('calls onEvent once per event, with the latest callback', async () => {
        const first = vi.fn()
        const second = vi.fn()
        const { rerender } = renderHook(({ cb }) => useEventsWebSocket(cb), { initialProps: { cb: first } })
        await flush()
        act(() => last().onmessage!({ data: JSON.stringify({ n: 1 }) }))
        rerender({ cb: second })
        act(() => last().onmessage!({ data: JSON.stringify({ n: 2 }) }))
        act(() => last().onmessage!({ data: 'not json' }))
        expect(first).toHaveBeenCalledTimes(1)
        expect(first).toHaveBeenCalledWith({ n: 1 })
        expect(second).toHaveBeenCalledTimes(1)
        expect(second).toHaveBeenCalledWith({ n: 2 })
    })
})
