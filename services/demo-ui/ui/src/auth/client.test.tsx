import { render, screen } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import type { ReactNode } from 'react'

const auth0 = vi.hoisted(() => ({
    props: undefined as Record<string, unknown> | undefined,
    state: { isAuthenticated: true, isLoading: false, user: { name: 'U' }, loginWithRedirect: vi.fn(), logout: vi.fn(), getAccessTokenSilently: vi.fn() },
}))
vi.mock('@auth0/auth0-react', () => ({
    Auth0Provider: ({ children, ...props }: { children: ReactNode }) => { auth0.props = props; return <>{children}</> },
    useAuth0: () => auth0.state,
}))

import { AuthProvider } from './client'
import { useAuth } from './context'

function Probe() {
    const a = useAuth()
    return <div data-testid="p">{`${a.enabled}|${a.disabledReason ?? 'none'}|${a.isAuthenticated}`}</div>
}

const setWindowConfig = (cfg: Record<string, string> | undefined) => {
    (window as unknown as { __APP_CONFIG__?: unknown }).__APP_CONFIG__ = cfg
}
const full = { AUTH0_DOMAIN: 'd.auth0.com', AUTH0_CLIENT_ID: 'cid', AUTH0_AUDIENCE: 'aud' }

describe('AuthProvider', () => {
    beforeEach(() => {
        auth0.props = undefined
        vi.stubEnv('VITE_AUTH0_DOMAIN', '')
        vi.stubEnv('VITE_AUTH0_CLIENT_ID', '')
        vi.stubEnv('VITE_AUTH0_AUDIENCE', '')
    })
    afterEach(() => {
        setWindowConfig(undefined)
        vi.unstubAllEnvs()
        vi.unstubAllGlobals()
        vi.restoreAllMocks()
    })

    it('is disabled with reason not-configured when config is missing', () => {
        const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
        render(<AuthProvider><Probe /></AuthProvider>)
        expect(screen.getByTestId('p')).toHaveTextContent('false|not-configured|false')
        expect(warn).toHaveBeenCalledWith(expect.stringContaining('configuration missing'))
        expect(auth0.props).toBeUndefined()
    })

    it('is disabled with reason insecure-origin on a non-secure, non-local host', () => {
        setWindowConfig(full)
        const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
        vi.stubGlobal('location', { hostname: 'example.com', origin: 'http://example.com' })
        vi.stubGlobal('isSecureContext', false)
        render(<AuthProvider><Probe /></AuthProvider>)
        expect(screen.getByTestId('p')).toHaveTextContent('false|insecure-origin|false')
        expect(warn).toHaveBeenCalledWith(expect.stringContaining('http://example.com'))
    })

    it('treats a secure context on any host as secure', () => {
        setWindowConfig(full)
        vi.stubGlobal('location', { hostname: 'example.com', origin: 'https://example.com' })
        vi.stubGlobal('isSecureContext', true)
        render(<AuthProvider><Probe /></AuthProvider>)
        expect(screen.getByTestId('p')).toHaveTextContent('true|none|true')
    })

    it('configures Auth0 and bridges its state when enabled on localhost', () => {
        setWindowConfig(full)
        render(<AuthProvider><Probe /></AuthProvider>)
        expect(screen.getByTestId('p')).toHaveTextContent('true|none|true')
        expect(auth0.props).toMatchObject({
            domain: 'd.auth0.com', clientId: 'cid', cacheLocation: 'localstorage', useRefreshTokens: true,
            authorizationParams: { audience: 'aud', redirect_uri: window.location.origin },
        })
    })
})
