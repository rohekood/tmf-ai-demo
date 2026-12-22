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

    it('still redirects once, then throttles in memory so it cannot loop', async () => {
        const login = vi.fn<(returnTo: string) => Promise<void>>().mockResolvedValue(undefined)
        // the refreshed token is rejected again: the second 401 must not redirect a second time
        configureAuthBridge({ getAccessToken: vi.fn().mockResolvedValue('still-bad'), login })
        vi.spyOn(console, 'error').mockImplementation(() => {})
        setAuthToken('stale')
        await expect(apiClient.get('/x')).rejects.toThrow('nope')
        expect(login).toHaveBeenCalledTimes(1)
        setAuthToken('stale')
        await expect(apiClient.get('/x')).rejects.toThrow('nope')
        expect(login).toHaveBeenCalledTimes(1)
    })
})
