import { render, screen } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach, afterEach, onTestFinished } from 'vitest'
import { useEffect, type ReactNode } from 'react'

const auth0 = vi.hoisted(() => ({
    props: undefined as Record<string, unknown> | undefined,
    state: { isAuthenticated: true, isLoading: false, user: { name: 'U' }, loginWithRedirect: vi.fn(), logout: vi.fn(), getAccessTokenSilently: vi.fn() },
}))
vi.mock('@auth0/auth0-react', () => ({
    Auth0Provider: ({ children, ...props }: { children: ReactNode }) => { auth0.props = props; return <>{children}</> },
    useAuth0: () => auth0.state,
}))

import { AuthProvider } from './client'
import { useAuth, type AuthClient } from './context'
import { CART_ID_KEY, getQualifiedLines, saveQualifiedService } from '../features/ordering/storage'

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

    it('onRedirectCallback only follows same-origin paths, else goes to /', () => {
        setWindowConfig(full)
        render(<AuthProvider><Probe /></AuthProvider>)
        const cb = auth0.props!.onRedirectCallback as (s?: { returnTo?: string }) => void
        const replace = vi.spyOn(window.history, 'replaceState').mockImplementation(() => {})
        cb({ returnTo: '/customers?x=1' })
        expect(replace).toHaveBeenLastCalledWith({}, document.title, '/customers?x=1')
        for (const bad of ['//evil.com', 'https://evil.com', '/\\evil.com']) {
            cb({ returnTo: bad })
            expect(replace).toHaveBeenLastCalledWith({}, document.title, '/')
        }
        cb(undefined)
        expect(replace).toHaveBeenLastCalledWith({}, document.title, '/')
    })

    it('onRedirectCallback falls back to / when replaceState throws', () => {
        setWindowConfig(full)
        render(<AuthProvider><Probe /></AuthProvider>)
        const cb = auth0.props!.onRedirectCallback as (s?: { returnTo?: string }) => void
        const replace = vi.spyOn(window.history, 'replaceState')
            .mockImplementationOnce(() => { throw new DOMException('nope', 'SecurityError') })
            .mockImplementation(() => {})
        cb({ returnTo: '/customers' })
        expect(replace).toHaveBeenCalledTimes(2)
        expect(replace).toHaveBeenLastCalledWith({}, document.title, '/')
    })

    it('uses the dev local login, never Auth0, when the build-time flag is on', () => {
        vi.stubEnv('VITE_DEV_LOCAL_AUTH', 'true')
        setWindowConfig(full)
        render(<AuthProvider><Probe /></AuthProvider>)
        expect(screen.getByTestId('p')).toHaveTextContent('true|none|false')
        expect(auth0.props).toBeUndefined()
    })

    it('is not switchable through the editable runtime config', () => {
        setWindowConfig({ ...full, DEV_LOCAL_AUTH: 'true', VITE_DEV_LOCAL_AUTH: 'true' } as Record<string, string>)
        render(<AuthProvider><Probe /></AuthProvider>)
        expect(auth0.props).toMatchObject({ domain: 'd.auth0.com' })
    })

    it('ignores the dev flag in a production build and uses Auth0', () => {
        vi.stubEnv('VITE_DEV_LOCAL_AUTH', 'true')
        vi.stubEnv('MODE', 'production')
        setWindowConfig(full)
        render(<AuthProvider><Probe /></AuthProvider>)
        expect(auth0.props).toMatchObject({ domain: 'd.auth0.com' })
    })

    it('logout forgets remembered qualified addresses, then calls Auth0 logout with the same options', () => {
        setWindowConfig(full)
        saveQualifiedService('cart-1', { street: 'Main St', number: '10', city: 'Tallinn', zip: '10001' }, 'o1', 'Fibre 500')
        const seen = {} as { client: AuthClient }
        function Grab() { const c = useAuth(); useEffect(() => { seen.client = c }); return null }
        render(<AuthProvider><Grab /></AuthProvider>)
        const opts = { logoutParams: { returnTo: 'http://localhost' } }
        seen.client.logout(opts)
        expect(getQualifiedLines('cart-1')).toEqual({})
        expect(auth0.state.logout).toHaveBeenCalledWith(opts)
    })

    it('forgets remembered qualified addresses when the Auth0 session ends without logout', () => {
        setWindowConfig(full)
        saveQualifiedService('cart-1', { street: 'Main St', number: '10', city: 'Tallinn', zip: '10001' }, 'o1', 'Fibre 500')
        const { rerender } = render(<AuthProvider><Probe /></AuthProvider>)
        expect(Object.keys(getQualifiedLines('cart-1'))).toHaveLength(1)
        auth0.state = { ...auth0.state, isAuthenticated: false, user: undefined as never }
        rerender(<AuthProvider><Probe /></AuthProvider>)
        expect(getQualifiedLines('cart-1')).toEqual({})
        auth0.state = { ...auth0.state, isAuthenticated: true, user: { name: 'U' } }
    })

    it('never keeps the cart for an unverifiable owner (no crypto.subtle): real auth clears it', async () => {
        setWindowConfig(full)
        const before = auth0.state
        auth0.state = { ...before, user: { name: 'U', sub: 'auth0|A' } as typeof before.user }
        onTestFinished(() => { auth0.state = before })
        localStorage.setItem(CART_ID_KEY, 'cart-1')
        vi.stubGlobal('crypto', {})
        render(<AuthProvider><Probe /></AuthProvider>)
        await vi.waitFor(() => expect(localStorage.getItem(CART_ID_KEY)).toBeNull(), { timeout: 5000 })
    })
})
