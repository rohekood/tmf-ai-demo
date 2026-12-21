import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { renderHook, act } from '@testing-library/react'
import { useDebugWebSocket, getWebSocketUrl, MAX_RECONNECT_ATTEMPTS, getReconnectDelay } from './useDebugWebSocket'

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
const flush = () => act(async () => { await vi.advanceTimersByTimeAsync(0) })

beforeEach(() => {
    vi.useFakeTimers()
    FakeWebSocket.instances = []
    vi.stubGlobal('WebSocket', FakeWebSocket)
    auth.value = { isAuthenticated: true, getAccessTokenSilently: vi.fn().mockResolvedValue('jwt') }
})
afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
    vi.unstubAllEnvs()
    vi.restoreAllMocks()
})

describe('useDebugWebSocket', () => {
    it('does not connect when unauthenticated', async () => {
        auth.value = { isAuthenticated: false, getAccessTokenSilently: vi.fn() }
        const { result } = renderHook(() => useDebugWebSocket())
        await flush()
        expect(FakeWebSocket.instances).toHaveLength(0)
        expect(result.current.status).toBe('connecting')
        expect(result.current.isConnected).toBe(false)
    })

    it('connects with the JWT as a subprotocol and goes live on open', async () => {
        const { result } = renderHook(() => useDebugWebSocket())
        await flush()
        expect(last().protocols).toEqual(['tmf.v1', 'access_token.jwt'])
        expect(last().url).toMatch(/\/ws\/debug$/)
        act(() => last().onopen!())
        expect(result.current.status).toBe('live')
        expect(result.current.isConnected).toBe(true)
        expect(result.current.error).toBeNull()
    })

    it('adds missing id and timestamp, keeps provided ones, newest first', async () => {
        const { result } = renderHook(() => useDebugWebSocket())
        await flush()
        act(() => last().onmessage!({ data: JSON.stringify({ topic: 'a' }) }))
        act(() => last().onmessage!({ data: JSON.stringify({ topic: 'b', id: 'fixed', timestamp: '2020-01-01T00:00:00Z' }) }))
        expect(result.current.messages.map(m => m.id)).toEqual(['fixed', expect.any(String)])
        expect(result.current.messages[0].timestamp).toBe('2020-01-01T00:00:00Z')
        expect(result.current.messages[1].timestamp).toEqual(expect.any(String))
    })

    it('keeps only the latest 100 messages and clearMessages empties them', async () => {
        const { result } = renderHook(() => useDebugWebSocket())
        await flush()
        for (let i = 0; i < 105; i++) {
            act(() => last().onmessage!({ data: JSON.stringify({ id: `m${i}`, timestamp: 't' }) }))
        }
        expect(result.current.messages).toHaveLength(100)
        expect(result.current.messages[0].id).toBe('m104')
        act(() => result.current.clearMessages())
        expect(result.current.messages).toEqual([])
    })

    it('logs and ignores unparseable messages', async () => {
        const err = vi.spyOn(console, 'error').mockImplementation(() => {})
        const { result } = renderHook(() => useDebugWebSocket())
        await flush()
        act(() => last().onmessage!({ data: 'not json' }))
        expect(err).toHaveBeenCalledWith('Failed to parse websocket message:', expect.any(Error))
        expect(result.current.messages).toEqual([])
    })

    it('reconnects with exponential backoff after a close and resets on open', async () => {
        const { result } = renderHook(() => useDebugWebSocket())
        await flush()
        act(() => last().onclose!())
        expect(result.current.status).toBe('reconnecting')
        expect(result.current.reconnectAttempt).toBe(1)
        // a second close while a retry is pending must not stack timers
        act(() => last().onclose!())
        expect(result.current.reconnectAttempt).toBe(1)
        await act(async () => { await vi.advanceTimersByTimeAsync(getReconnectDelay(0) - 1) })
        expect(FakeWebSocket.instances).toHaveLength(1)
        await act(async () => { await vi.advanceTimersByTimeAsync(1) })
        expect(FakeWebSocket.instances).toHaveLength(2)
        act(() => last().onopen!())
        expect(result.current.reconnectAttempt).toBe(0)
        expect(result.current.status).toBe('live')
    })

    it('logs only the first error of a streak, surfaces it and closes the socket', async () => {
        const err = vi.spyOn(console, 'error').mockImplementation(() => {})
        const { result } = renderHook(() => useDebugWebSocket())
        await flush()
        const first = last()
        act(() => first.onerror!())
        expect(first.close).toHaveBeenCalled()
        expect(result.current.error).toBe('Connection error')
        expect(err).toHaveBeenCalledTimes(1)
        await act(async () => { await vi.advanceTimersByTimeAsync(1000) })
        act(() => last().onerror!())
        expect(err).toHaveBeenCalledTimes(1)
    })

    it('gives up after the maximum attempts and can be retried manually', async () => {
        const err = vi.spyOn(console, 'error').mockImplementation(() => {})
        auth.value.getAccessTokenSilently = vi.fn().mockRejectedValue(new Error('no token'))
        const { result } = renderHook(() => useDebugWebSocket())
        await flush()
        expect(result.current.error).toBe('Failed to create WebSocket connection')
        for (let i = 0; i < MAX_RECONNECT_ATTEMPTS; i++) {
            await act(async () => { await vi.advanceTimersByTimeAsync(30000) })
        }
        expect(result.current.status).toBe('offline')
        expect(err).toHaveBeenCalledTimes(1) // logged once for the whole streak

        auth.value.getAccessTokenSilently.mockResolvedValue('jwt')
        await act(async () => { result.current.reconnect() })
        expect(result.current.status).toBe('connecting')
        expect(result.current.error).toBeNull()
        expect(result.current.reconnectAttempt).toBe(0)
        expect(FakeWebSocket.instances).toHaveLength(1)
    })

    it('manual reconnect cancels a pending backoff timer', async () => {
        const { result } = renderHook(() => useDebugWebSocket())
        await flush()
        act(() => last().onclose!())
        expect(result.current.status).toBe('reconnecting')
        await act(async () => { result.current.reconnect() })
        expect(FakeWebSocket.instances).toHaveLength(2)
        // the cancelled timer must not open a third connection
        await act(async () => { await vi.advanceTimersByTimeAsync(5000) })
        expect(FakeWebSocket.instances).toHaveLength(2)
    })

    it('cleans up the timer and socket on unmount', async () => {
        const { unmount } = renderHook(() => useDebugWebSocket())
        await flush()
        const ws = last()
        act(() => ws.onclose!())
        unmount()
        expect(ws.close).toHaveBeenCalled()
        await act(async () => { await vi.advanceTimersByTimeAsync(60000) })
        expect(FakeWebSocket.instances).toHaveLength(1)
    })
})

describe('getWebSocketUrl schemes and fallbacks', () => {
    it('uses wss when the page is https', () => {
        vi.stubGlobal('location', { protocol: 'https:', origin: 'https://app.example.com' })
        vi.stubEnv('VITE_API_BASE_URL', '')
        vi.stubEnv('VITE_API_URL', '')
        expect(getWebSocketUrl()).toBe('wss://app.example.com/ws/debug')
    })

    it('falls back to the API url when no base url is configured', () => {
        vi.stubEnv('VITE_API_BASE_URL', '')
        vi.stubEnv('VITE_API_URL', 'http://bff.example.com:9000')
        expect(getWebSocketUrl()).toBe('ws://bff.example.com:9000/ws/debug')
    })
})
