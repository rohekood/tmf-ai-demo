import { render, screen } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import { LoginPage } from './LoginPage'

let state: { enabled: boolean; disabledReason?: string } = { enabled: false }
vi.mock('../../auth/context', () => ({
    useAuth: () => ({ ...state, loginWithRedirect: vi.fn() }),
}))

describe('LoginPage when auth is disabled', () => {
    it('explains missing configuration', () => {
        state = { enabled: false, disabledReason: 'not-configured' }
        render(<LoginPage />)
        expect(screen.getByRole('button', { name: 'Auth Not Configured' })).toBeDisabled()
        expect(screen.getByText(/AUTH0_\* environment variables/)).toBeInTheDocument()
    })

    it('explains an insecure origin', () => {
        state = { enabled: false, disabledReason: 'insecure-origin' }
        render(<LoginPage />)
        expect(screen.getByRole('button', { name: 'Auth Requires HTTPS or localhost' })).toBeDisabled()
        expect(screen.getByText(/secure origin/)).toBeInTheDocument()
    })

    it('shows no note when enabled', () => {
        state = { enabled: true }
        render(<LoginPage />)
        expect(screen.getByRole('button', { name: 'Log In' })).toBeEnabled()
        expect(screen.queryByText(/secure origin|AUTH0_/)).not.toBeInTheDocument()
    })
})
