import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import type { AxiosAdapter, InternalAxiosRequestConfig } from 'axios'
import {
    apiClient,
    configureAuthBridge,
    AUTH_READY_TIMEOUT_MS,
    MAX_RATE_LIMIT_WAIT_MS,
    holdRequestsUntilAuthReady,
    markAuthReady,
    noteAuthState,
    onLateAuthReady,
    resetAuthTimeout,
    setAuthToken,
} from './client'

const bridgeFixture = (token = 'fresh') => ({
    authBridge: {
        getAccessToken: vi.fn<(force: boolean) => Promise<string>>().mockResolvedValue(token),
        login: vi.fn<(returnTo: string) => Promise<void>>().mockResolvedValue(undefined),
    },
})

// Replace the network adapter so the real request/response interceptors run
// against a controllable fake server.
let seen: InternalAxiosRequestConfig | undefined
const okAdapter: AxiosAdapter = async (config) => {
    seen = config
    return { data: 'ok', status: 200, statusText: 'OK', headers: {}, config }
}

describe('apiClient interceptors', () => {
    const originalAdapter = apiClient.defaults.adapter
    beforeEach(() => {
        seen = undefined
        setAuthToken(null)
        markAuthReady()
        configureAuthBridge(null)
        window.sessionStorage.clear()
        apiClient.defaults.adapter = okAdapter
    })
    afterEach(() => {
        apiClient.defaults.adapter = originalAdapter
        vi.restoreAllMocks()
        // Never leak the module-level timeout state into later tests, even if a test failed midway.
        markAuthReady()
        onLateAuthReady(null)
        resetAuthTimeout()
    })

    it('does not rewrite request urls (the base URL is an origin, so no double prefix)', async () => {
        await apiClient.get('/api/api/parties')
        expect(seen?.url).toBe('/api/api/parties')
    })

    it('leaves normal urls untouched and sends no auth header without a token', async () => {
        await apiClient.get('/api/parties')
        expect(seen?.url).toBe('/api/parties')
        expect(seen?.headers.Authorization).toBeUndefined()
    })

    it('adds a bearer token once set, and stops after it is cleared', async () => {
        setAuthToken('tok')
        await apiClient.get('/api/parties')
        expect(seen?.headers.Authorization).toBe('Bearer tok')
        setAuthToken(null)
        await apiClient.get('/api/parties')
        expect(seen?.headers.Authorization).toBeUndefined()
    })

    it('passes non-401 errors through untouched', async () => {
        const { authBridge } = bridgeFixture()
        configureAuthBridge(authBridge)
        setAuthToken('tok')
        apiClient.defaults.adapter = async (config) => {
            throw Object.assign(new Error('boom'), { response: { status: 500 }, config })
        }
        await expect(apiClient.get('/x')).rejects.toThrow('boom')
        expect(authBridge.getAccessToken).not.toHaveBeenCalled()
    })

    it('does not refresh a 401 when no auth bridge is registered', async () => {
        setAuthToken('tok')
        apiClient.defaults.adapter = async (config) => {
            throw Object.assign(new Error('nope'), { response: { status: 401 }, config })
        }
        await expect(apiClient.get('/x')).rejects.toThrow('nope')
    })

    it('does not refresh a 401 for a request that carried no token (public endpoint)', async () => {
        const { authBridge } = bridgeFixture()
        configureAuthBridge(authBridge)
        apiClient.defaults.adapter = async (config) => {
            throw Object.assign(new Error('nope'), { response: { status: 401 }, config })
        }
        await expect(apiClient.get('/x')).rejects.toThrow('nope')
        expect(authBridge.getAccessToken).not.toHaveBeenCalled()
        expect(authBridge.login).not.toHaveBeenCalled()
    })

    it('rejects a 401 that has no request config', async () => {
        configureAuthBridge(bridgeFixture().authBridge)
        const handler = apiClient.interceptors.response as unknown as {
            handlers: Array<{ rejected: (e: unknown) => Promise<unknown> }>
        }
        await expect(handler.handlers[0].rejected({ response: { status: 401 } })).rejects.toEqual({
            response: { status: 401 },
        })
    })

    describe('429 handling', () => {
        const rateLimited = (retryAfter: unknown, then: 'ok' | 'again' = 'ok', data?: unknown) => {
            let calls = 0
            apiClient.defaults.adapter = async (config) => {
                calls++
                if (calls > 1 && then === 'ok') {
                    return { data: 'ok', status: 200, statusText: 'OK', headers: {}, config }
                }
                const headers = retryAfter === undefined ? {} : { 'retry-after': retryAfter }
                throw Object.assign(new Error('slow down'), { response: { status: 429, headers, data }, config })
            }
            return () => calls
        }

        beforeEach(() => vi.useFakeTimers())
        afterEach(() => vi.useRealTimers())

        it('waits for Retry-After and retries once', async () => {
            const calls = rateLimited('2')
            const res = apiClient.get('/x')
            await vi.advanceTimersByTimeAsync(1999)
            expect(calls()).toBe(1)
            await vi.advanceTimersByTimeAsync(1)
            expect((await res).data).toBe('ok')
            expect(calls()).toBe(2)
        })

        it('accepts a numeric Retry-After', async () => {
            const calls = rateLimited(0)
            const res = apiClient.get('/x')
            await vi.advanceTimersByTimeAsync(0)
            expect((await res).data).toBe('ok')
            expect(calls()).toBe(2)
        })

        it('treats a request config without a method as a GET', async () => {
            const calls = rateLimited(0)
            const handler = apiClient.interceptors.response as unknown as {
                handlers: Array<{ rejected: (e: unknown) => Promise<unknown> }>
            }
            apiClient.defaults.adapter = async (config) => {
                calls()
                return { data: 'ok', status: 200, statusText: 'OK', headers: {}, config }
            }
            const res = handler.handlers[0].rejected({
                response: { status: 429, headers: { 'retry-after': 0 } },
                config: { url: '/x', headers: {} },
            })
            await vi.advanceTimersByTimeAsync(0)
            expect(((await res) as { data: string }).data).toBe('ok')
        })

        it('retries a HEAD', async () => {
            const calls = rateLimited(0)
            const res = apiClient.head('/x')
            await vi.advanceTimersByTimeAsync(0)
            expect((await res).data).toBe('ok')
            expect(calls()).toBe(2)
        })

        it.each(['post', 'put', 'patch', 'delete'] as const)(
            'retries a %s when the body code is RATE_LIMITED (the BFF limiter rejects before processing)',
            async (method) => {
                const calls = rateLimited(0, 'ok', { code: 'RATE_LIMITED' })
                const res = apiClient.request({ method, url: '/x' })
                await vi.advanceTimersByTimeAsync(0)
                expect((await res).data).toBe('ok')
                expect(calls()).toBe(2)
            }
        )

        it.each([
            ['no body', undefined],
            ['a different code', { code: 'UPSTREAM_BUSY' }],
            ['a non-object body', 'slow down'],
            ['a null body', null],
        ])('does not retry a POST whose 429 has %s (it may come from a proxy that already forwarded it)', async (_n, body) => {
            const calls = rateLimited(0, 'ok', body)
            await expect(apiClient.post('/x', {})).rejects.toThrow('slow down')
            expect(calls()).toBe(1)
        })

        it('retries only once: a second 429 is the caller\'s error', async () => {
            const calls = rateLimited('1', 'again')
            const res = apiClient.get('/x')
            const settled = expect(res).rejects.toThrow('slow down')
            await vi.advanceTimersByTimeAsync(1000)
            await settled
            expect(calls()).toBe(2)
        })

        it.each([
            ['a wait longer than the cap', '30'],
            ['a missing Retry-After', undefined],
            ['an HTTP-date Retry-After', 'Wed, 21 Oct 2026 07:28:00 GMT'],
            ['a negative Retry-After', '-1'],
            ['a non-scalar Retry-After', ['1']],
        ])('does not retry %s', async (_name, header) => {
            const calls = rateLimited(header)
            await expect(apiClient.get('/x')).rejects.toThrow('slow down')
            expect(calls()).toBe(1)
        })

        it('rejects a 429 that has no request config or headers', async () => {
            const handler = apiClient.interceptors.response as unknown as {
                handlers: Array<{ rejected: (e: unknown) => Promise<unknown> }>
            }
            await expect(handler.handlers[0].rejected({ response: { status: 429 } })).rejects.toEqual({
                response: { status: 429 },
            })
        })

        it('retries at the cap and not beyond it', async () => {
            const calls = rateLimited(String(MAX_RATE_LIMIT_WAIT_MS / 1000))
            const res = apiClient.get('/x')
            await vi.advanceTimersByTimeAsync(MAX_RATE_LIMIT_WAIT_MS)
            expect((await res).data).toBe('ok')
            expect(calls()).toBe(2)
        })
    })

    describe('request gating', () => {
        it('holds requests until auth is ready, then sends the token', async () => {
            holdRequestsUntilAuthReady()
            holdRequestsUntilAuthReady() // idempotent
            const pending = apiClient.get('/api/parties')
            await new Promise((r) => setTimeout(r, 20))
            expect(seen).toBeUndefined() // nothing went out yet
            setAuthToken('late')
            markAuthReady()
            await pending
            expect(seen?.headers.Authorization).toBe('Bearer late')
        })

        it('releases held requests unauthenticated when the session turns out anonymous', async () => {
            holdRequestsUntilAuthReady()
            const pending = apiClient.get('/api/public')
            markAuthReady()
            await pending
            expect(seen?.headers.Authorization).toBeUndefined()
        })

        describe('timeout', () => {
            beforeEach(() => vi.useFakeTimers())
            afterEach(() => vi.useRealTimers())

            it('releases held requests unauthenticated and logs after the timeout', async () => {
                const err = vi.spyOn(console, 'error').mockImplementation(() => {})
                holdRequestsUntilAuthReady()
                const pending = apiClient.get('/api/public')
                await vi.advanceTimersByTimeAsync(AUTH_READY_TIMEOUT_MS - 1)
                expect(seen).toBeUndefined()
                await vi.advanceTimersByTimeAsync(1)
                await pending
                expect(seen?.headers.Authorization).toBeUndefined()
                expect(err).toHaveBeenCalledWith(expect.stringContaining('not ready'))
                err.mockRestore()
            })

            it('tells the late-auth listener once auth settles after a timeout, so data can refetch', async () => {
                vi.spyOn(console, 'error').mockImplementation(() => {})
                const listener = vi.fn()
                onLateAuthReady(listener)
                holdRequestsUntilAuthReady()
                const pending = apiClient.get('/api/public')
                await vi.advanceTimersByTimeAsync(AUTH_READY_TIMEOUT_MS)
                await pending
                expect(listener).not.toHaveBeenCalled() // still unresolved
                setAuthToken('late')
                markAuthReady()
                expect(listener).toHaveBeenCalledTimes(1)
                markAuthReady()
                expect(listener).toHaveBeenCalledTimes(1) // only once per timeout
            })

            it('still tells the listener when a new session reset the timeout before the late settle', async () => {
                vi.spyOn(console, 'error').mockImplementation(() => {})
                const listener = vi.fn()
                onLateAuthReady(listener)
                holdRequestsUntilAuthReady()
                await vi.advanceTimersByTimeAsync(AUTH_READY_TIMEOUT_MS)
                resetAuthTimeout()
                markAuthReady()
                expect(listener).toHaveBeenCalledTimes(1)
            })

            it('gives a new session a fresh hold after a timeout', async () => {
                vi.spyOn(console, 'error').mockImplementation(() => {})
                holdRequestsUntilAuthReady()
                await vi.advanceTimersByTimeAsync(AUTH_READY_TIMEOUT_MS)
                holdRequestsUntilAuthReady() // no-op while timed out
                const open = apiClient.get('/api/a')
                await vi.advanceTimersByTimeAsync(0)
                expect(seen).toBeDefined()
                seen = undefined
                resetAuthTimeout()
                holdRequestsUntilAuthReady()
                const held = apiClient.get('/api/b')
                await vi.advanceTimersByTimeAsync(AUTH_READY_TIMEOUT_MS - 1)
                expect(seen).toBeUndefined()
                markAuthReady()
                await Promise.all([open, held])
            })

            it('logout after a gate timeout clears the timeout but does not arm a new hold', async () => {
                vi.spyOn(console, 'error').mockImplementation(() => {})
                noteAuthState(true)
                holdRequestsUntilAuthReady()
                await vi.advanceTimersByTimeAsync(AUTH_READY_TIMEOUT_MS)
                expect(vi.getTimerCount()).toBe(0)
                // Logout: the settled state flips. AuthTokenSync holds only when authenticated.
                noteAuthState(false)
                expect(vi.getTimerCount()).toBe(0) // no gate timer armed
                const pending = apiClient.get('/api/public')
                await vi.advanceTimersByTimeAsync(0)
                await pending // not held
                expect(seen?.headers.Authorization).toBeUndefined()
                expect(vi.getTimerCount()).toBe(0)
                // timedOut was cleared: the next authenticated session gets a real hold.
                noteAuthState(true)
                holdRequestsUntilAuthReady()
                expect(vi.getTimerCount()).toBe(1)
            })

            it('does not fire the timeout once auth became ready', async () => {
                const err = vi.spyOn(console, 'error').mockImplementation(() => {})
                holdRequestsUntilAuthReady()
                markAuthReady()
                await vi.advanceTimersByTimeAsync(AUTH_READY_TIMEOUT_MS * 2)
                expect(err).not.toHaveBeenCalled()
                err.mockRestore()
            })
        })

        it('does not call the late-auth listener when auth settled in time', () => {
            const listener = vi.fn()
            onLateAuthReady(listener)
            holdRequestsUntilAuthReady()
            markAuthReady()
            expect(listener).not.toHaveBeenCalled()
        })

        it('markAuthReady without a gate is a no-op', () => {
            expect(() => markAuthReady()).not.toThrow()
        })
    })

    describe('401 handling', () => {
        const unauthorizedUnless = (okToken: string) => {
            const calls: Array<string | undefined> = []
            apiClient.defaults.adapter = async (config) => {
                const header = config.headers.Authorization as string | undefined
                calls.push(header)
                if (header === `Bearer ${okToken}`) {
                    return { data: 'ok', status: 200, statusText: 'OK', headers: {}, config }
                }
                throw Object.assign(new Error('nope'), { response: { status: 401 }, config })
            }
            return calls
        }

        it('refreshes the token once and retries the request', async () => {
            const { authBridge } = bridgeFixture('fresh')
            configureAuthBridge(authBridge)
            setAuthToken('stale')
            const calls = unauthorizedUnless('fresh')
            const res = await apiClient.get('/x')
            expect(res.data).toBe('ok')
            expect(calls).toEqual(['Bearer stale', 'Bearer fresh'])
            expect(authBridge.getAccessToken).toHaveBeenCalledWith(true)
            expect(authBridge.login).not.toHaveBeenCalled()
        })

        it('shares one refresh between concurrent 401s', async () => {
            const { authBridge } = bridgeFixture('fresh')
            configureAuthBridge(authBridge)
            setAuthToken('stale')
            unauthorizedUnless('fresh')
            await Promise.all([apiClient.get('/a'), apiClient.get('/b')])
            expect(authBridge.getAccessToken).toHaveBeenCalledTimes(1)
        })

        it('redirects to login (preserving returnTo) once when the retry is still 401, without looping', async () => {
            const { authBridge } = bridgeFixture('fresh')
            configureAuthBridge(authBridge)
            setAuthToken('stale')
            window.history.pushState({}, '', '/customers?tab=1#h')
            const calls = unauthorizedUnless('never')
            await expect(apiClient.get('/x')).rejects.toThrow('nope')
            expect(calls).toHaveLength(2) // original + a single retry
            expect(authBridge.getAccessToken).toHaveBeenCalledTimes(1)
            expect(authBridge.login).toHaveBeenCalledTimes(1)
            expect(authBridge.login).toHaveBeenCalledWith('/customers?tab=1#h')
            // later 401s in the same page do not trigger further redirects
            setAuthToken('stale')
            const err = vi.spyOn(console, 'error').mockImplementation(() => {})
            await expect(apiClient.get('/y')).rejects.toThrow('nope')
            expect(authBridge.login).toHaveBeenCalledTimes(1)
            expect(err).toHaveBeenCalled()
        })

        it('redirects to login when the silent refresh fails', async () => {
            const { authBridge } = bridgeFixture('fresh')
            authBridge.getAccessToken.mockRejectedValue(new Error('login_required'))
            configureAuthBridge(authBridge)
            setAuthToken('stale')
            const calls = unauthorizedUnless('fresh')
            await expect(apiClient.get('/x')).rejects.toThrow('nope')
            expect(calls).toEqual(['Bearer stale'])
            expect(authBridge.login).toHaveBeenCalledTimes(1)
        })

        it('does not redirect again within the cooldown after a previous login redirect (cross-page loop guard)', async () => {
            const { authBridge } = bridgeFixture('fresh')
            configureAuthBridge(authBridge)
            setAuthToken('stale')
            window.sessionStorage.setItem('auth.401-login-redirect-at', String(Date.now()))
            const err = vi.spyOn(console, 'error').mockImplementation(() => {})
            unauthorizedUnless('never')
            await expect(apiClient.get('/x')).rejects.toThrow('nope')
            expect(authBridge.login).not.toHaveBeenCalled()
            expect(err).toHaveBeenCalled()
        })

        it('never stores the token in web storage', async () => {
            const { authBridge } = bridgeFixture('fresh')
            configureAuthBridge(authBridge)
            setAuthToken('stale')
            unauthorizedUnless('fresh')
            await apiClient.get('/x')
            expect(JSON.stringify({ ...window.sessionStorage, ...window.localStorage })).not.toContain('fresh')
        })
    })

    it('propagates request interceptor errors', async () => {
        const handler = apiClient.interceptors.request as unknown as {
            handlers: Array<{ rejected: (e: unknown) => Promise<unknown> }>
        }
        const rejected = handler.handlers.find(Boolean)!.rejected
        await expect(rejected(new Error('bad'))).rejects.toThrow('bad')
    })
})
