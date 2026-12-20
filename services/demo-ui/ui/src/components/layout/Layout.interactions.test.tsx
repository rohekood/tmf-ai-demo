import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, it, expect, vi } from 'vitest'
import { MemoryRouter } from 'react-router-dom'
import { Layout } from './Layout'

let loading = false
vi.mock('../../auth/context', () => ({
    useAuth: () => ({
        isAuthenticated: true, isLoading: loading, user: { name: 'T' },
        logout: vi.fn(), loginWithRedirect: vi.fn(),
    }),
}))
vi.mock('../../features/ordering/CartBadge', () => ({ CartBadge: () => null }))

const renderLayout = () => render(<MemoryRouter><Layout /></MemoryRouter>)

describe('Layout interactions', () => {
    it('shows a loader while the session resolves', () => {
        loading = true
        renderLayout()
        expect(screen.getByText('Loading session...')).toBeInTheDocument()
        expect(screen.queryByRole('banner')).not.toBeInTheDocument()
        loading = false
    })

    it('collapses and expands the sidebar', async () => {
        loading = false
        const { container } = renderLayout()
        const main = container.querySelector('.layout-main')!
        expect(main).not.toHaveClass('layout-main--collapsed')
        await userEvent.click(screen.getByTitle('Collapse Sidebar'))
        expect(main).toHaveClass('layout-main--collapsed')
        await userEvent.click(screen.getByTitle('Expand Sidebar'))
        expect(main).not.toHaveClass('layout-main--collapsed')
    })

    it('opens the mobile menu, hides its toggle, and closes via the overlay', async () => {
        const { container } = renderLayout()
        expect(container.querySelector('.mobile-overlay')).toBeNull()
        await userEvent.click(screen.getByRole('button', { name: 'Toggle menu' }))
        expect(container.querySelector('aside')).toHaveClass('sidebar--open')
        expect(screen.queryByRole('button', { name: 'Toggle menu' })).not.toBeInTheDocument()
        await userEvent.click(container.querySelector('.mobile-overlay')!)
        expect(container.querySelector('.mobile-overlay')).toBeNull()
        expect(container.querySelector('aside')).not.toHaveClass('sidebar--open')
    })
})
