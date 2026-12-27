import { describe, it, expect, vi, afterEach } from 'vitest'
import { renderHook } from '@testing-library/react'
import type { ReactNode } from 'react'
import { AuthContext, fallbackAuthClient, useAuth, type AuthClient } from './context'

afterEach(() => vi.restoreAllMocks())

describe('auth context', () => {
    it('useAuth returns the disabled fallback client without a provider', () => {
        const { result } = renderHook(() => useAuth())
        expect(result.current).toBe(fallbackAuthClient)
        expect(result.current.enabled).toBe(false)
        expect(result.current.isAuthenticated).toBe(false)
    })

    it('useAuth returns the provided client', () => {
        const client = { ...fallbackAuthClient, enabled: true } as AuthClient
        const wrapper = ({ children }: { children: ReactNode }) => (
            <AuthContext.Provider value={client}>{children}</AuthContext.Provider>
        )
        const { result } = renderHook(() => useAuth(), { wrapper })
        expect(result.current).toBe(client)
    })

    it('fallback login and logout only warn', async () => {
        const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
        await fallbackAuthClient.loginWithRedirect()
        fallbackAuthClient.logout()
        expect(warn).toHaveBeenCalledTimes(2)
        expect(warn).toHaveBeenCalledWith(expect.stringContaining('insecure origins'))
    })

    it('fallback getAccessTokenSilently rejects', async () => {
        await expect(fallbackAuthClient.getAccessTokenSilently()).rejects.toThrow(/insecure origins/)
    })
})
