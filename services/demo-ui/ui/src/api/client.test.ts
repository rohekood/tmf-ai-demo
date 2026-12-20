import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import type { AxiosAdapter, InternalAxiosRequestConfig } from 'axios'
import { apiClient, setAuthToken } from './client'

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
        apiClient.defaults.adapter = okAdapter
    })
    afterEach(() => {
        apiClient.defaults.adapter = originalAdapter
        vi.restoreAllMocks()
    })

    it('collapses a duplicated /api/api/ prefix', async () => {
        await apiClient.get('/api/api/parties')
        expect(seen?.url).toBe('/api/parties')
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

    it('warns on 401 and re-rejects the error', async () => {
        const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
        apiClient.defaults.adapter = async (config) => {
            const err = Object.assign(new Error('nope'), { response: { status: 401 }, config })
            throw err
        }
        await expect(apiClient.get('/x')).rejects.toThrow('nope')
        expect(warn).toHaveBeenCalledWith(expect.stringContaining('Unauthorized'))
    })

    it('does not warn for other errors', async () => {
        const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
        apiClient.defaults.adapter = async (config) => {
            throw Object.assign(new Error('boom'), { response: { status: 500 }, config })
        }
        await expect(apiClient.get('/x')).rejects.toThrow('boom')
        expect(warn).not.toHaveBeenCalled()
    })

    it('propagates request interceptor errors', async () => {
        const handler = apiClient.interceptors.request as unknown as {
            handlers: Array<{ rejected: (e: unknown) => Promise<unknown> }>
        }
        const rejected = handler.handlers.find(Boolean)!.rejected
        await expect(rejected(new Error('bad'))).rejects.toThrow('bad')
    })
})
