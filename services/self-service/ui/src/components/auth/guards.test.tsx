import { render, screen, waitFor } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { MemoryRouter, Routes, Route, useLocation } from 'react-router-dom'
import { IndexRedirect } from './IndexRedirect'
import { RequireAuth } from './RequireAuth'
import { ProvisioningGate } from './ProvisioningGate'
import { NotificationProvider } from '../../design-system/components/common/ToastProvider'

const auth = vi.hoisted(() => ({ value: {} as Record<string, unknown> }))
const prov = vi.hoisted(() => ({ value: {} as Record<string, unknown> }))
vi.mock('../../auth/context', () => ({ useAuth: () => auth.value }))
vi.mock('../../features/provisioning/useProvisioning', () => ({ useProvisioning: () => prov.value }))

function Where() {
    const loc = useLocation()
    return <div data-testid="where">{loc.pathname}{loc.search}|{JSON.stringify(loc.state)}</div>
}

const login = vi.fn()
beforeEach(() => { login.mockReset(); login.mockResolvedValue(undefined) })

describe('IndexRedirect', () => {
    const renderIt = () => render(
        <MemoryRouter initialEntries={['/']}>
            <Routes>
                <Route path="/" element={<IndexRedirect />} />
                <Route path="*" element={<Where />} />
            </Routes>
        </MemoryRouter>)

    it('shows a loader while loading', () => {
        auth.value = { isLoading: true, isAuthenticated: false }
        renderIt()
        expect(screen.getByText('Loading...')).toBeInTheDocument()
    })
    it('sends authenticated users to /parties', () => {
        auth.value = { isLoading: false, isAuthenticated: true }
        renderIt()
        expect(screen.getByTestId('where')).toHaveTextContent('/parties')
    })
    it('sends anonymous users to check availability', () => {
        auth.value = { isLoading: false, isAuthenticated: false }
        renderIt()
        expect(screen.getByTestId('where')).toHaveTextContent('/order/qualify')
    })
})

describe('RequireAuth', () => {
    const renderIt = () => render(
        <NotificationProvider>
            <MemoryRouter initialEntries={['/secret?x=1']}>
                <Routes>
                    <Route element={<RequireAuth />}>
                        <Route path="/secret" element={<div>secret</div>} />
                    </Route>
                    <Route path="*" element={<Where />} />
                </Routes>
            </MemoryRouter>
        </NotificationProvider>)

    it('shows a loader and does not log in while loading', () => {
        auth.value = { isLoading: true, isAuthenticated: false, enabled: true, loginWithRedirect: login }
        renderIt()
        expect(screen.getByText('Loading...')).toBeInTheDocument()
        expect(login).not.toHaveBeenCalled()
    })
    it('renders children when authenticated', () => {
        auth.value = { isLoading: false, isAuthenticated: true, enabled: true, loginWithRedirect: login }
        renderIt()
        expect(screen.getByText('secret')).toBeInTheDocument()
        expect(login).not.toHaveBeenCalled()
    })
    it('starts login preserving the requested path when anonymous', () => {
        auth.value = { isLoading: false, isAuthenticated: false, enabled: true, loginWithRedirect: login }
        renderIt()
        expect(login).toHaveBeenCalledWith({ appState: { returnTo: '/secret?x=1' } })
        expect(screen.getByText('Loading...')).toBeInTheDocument()
    })
    it('logs and shows an error toast when starting login rejects', async () => {
        const err = new Error('authorize failed')
        const spy = vi.spyOn(console, 'error').mockImplementation(() => {})
        login.mockRejectedValueOnce(err)
        auth.value = { isLoading: false, isAuthenticated: false, enabled: true, loginWithRedirect: login }
        renderIt()
        expect(await screen.findByRole('alert')).toHaveTextContent('Could not start sign in – try again')
        await waitFor(() => expect(spy).toHaveBeenCalledWith('Error starting sign in', err))
        spy.mockRestore()
    })
    it('falls back to the public page when auth is unavailable', () => {
        auth.value = { isLoading: false, isAuthenticated: false, enabled: false, loginWithRedirect: login }
        renderIt()
        expect(login).not.toHaveBeenCalled()
        expect(screen.getByTestId('where')).toHaveTextContent('/order/qualify')
    })
})

describe('ProvisioningGate', () => {
    const renderIt = () => render(
        <MemoryRouter initialEntries={['/secret?x=1']}>
            <Routes>
                <Route element={<ProvisioningGate />}>
                    <Route path="/secret" element={<div>secret</div>} />
                </Route>
                <Route path="*" element={<Where />} />
            </Routes>
        </MemoryRouter>)

    it('shows a loader while resolving', () => {
        prov.value = { isLoading: true, isError: false, status: undefined }
        renderIt()
        expect(screen.getByText('Loading...')).toBeInTheDocument()
    })
    it('renders the app when a customer exists', () => {
        prov.value = { isLoading: false, isError: false, status: 'ready' }
        renderIt()
        expect(screen.getByText('secret')).toBeInTheDocument()
    })
    it('redirects to complete-profile carrying returnTo when provisioning is needed', () => {
        prov.value = { isLoading: false, isError: false, status: 'needs_customer' }
        renderIt()
        expect(screen.getByTestId('where')).toHaveTextContent('/complete-profile|{"returnTo":"/secret?x=1"}')
    })
    it('redirects to complete-profile when the resolve failed, even if status looks ready', () => {
        prov.value = { isLoading: false, isError: true, status: 'ready' }
        renderIt()
        expect(screen.getByTestId('where')).toHaveTextContent('/complete-profile')
    })
})
