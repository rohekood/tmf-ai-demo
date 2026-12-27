import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { AxiosAdapter } from 'axios'
import { breakSessionStorage } from '../test/brokenSessionStorage'
import { apiClient, configureAuthBridge, markAuthReady, setAuthToken } from './client'

let restore: () => void

describe('401 login-redirect throttle with unusable sessionStorage', () => {
    const originalAdapter = apiClient.defaults.adapter
    beforeEach(() => {
        restore = breakSessionStorage()
        markAuthReady()
        const unauthorized: AxiosAdapter = async (config) => {
            throw Object.assign(new Error('nope'), { response: { status: 401 }, config })
        }
        apiClient.defaults.adapter = unauthorized
    })
    afterEach(() => {
        restore()
        apiClient.defaults.adapter = originalAdapter
        vi.restoreAllMocks()
        configureAuthBridge(null)
        setAuthToken(null)
    })

    // Guarantee: with sessionStorage unusable the 401 handler never starts a login redirect. The cooldown
    // lives in sessionStorage, so without it a persistently rejected token could loop login -> 401 -> login
    // across page loads (each load would start with no memory of the last redirect).
    it.each(['methods', 'access'] as const)('never redirects to login and rejects with the original 401 (%s)', async (mode) => {
        restore()
        restore = breakSessionStorage(mode)
        const login = vi.fn<(returnTo: string) => Promise<void>>().mockResolvedValue(undefined)
        configureAuthBridge({ getAccessToken: vi.fn().mockResolvedValue('still-bad'), login })
        const err = vi.spyOn(console, 'error').mockImplementation(() => {})
        setAuthToken('stale')
        await expect(apiClient.get('/x')).rejects.toThrow('nope')
        expect(login).not.toHaveBeenCalled()
        expect(err).toHaveBeenCalledWith(expect.stringContaining('sessionStorage is unavailable'))
    })
})
