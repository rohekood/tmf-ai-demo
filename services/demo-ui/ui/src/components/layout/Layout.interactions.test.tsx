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

    it('opens the mobile menu, keeps its toggle, and closes via the overlay', async () => {
        const { container } = renderLayout()
        const toggle = screen.getByRole('button', { name: 'Toggle menu' })
        expect(container.querySelector('.mobile-overlay')).toBeNull()
        expect(toggle).toHaveAttribute('aria-expanded', 'false')
        await userEvent.click(toggle)
        expect(container.querySelector('aside')).toHaveClass('sidebar--open')
        expect(toggle).toHaveAttribute('aria-expanded', 'true')
        await userEvent.click(container.querySelector('.mobile-overlay')!)
        expect(container.querySelector('.mobile-overlay')).toBeNull()
        expect(container.querySelector('aside')).not.toHaveClass('sidebar--open')
        expect(toggle).toHaveFocus()
    })

    it('toggles the drawer closed with the header toggle', async () => {
        const { container } = renderLayout()
        const toggle = screen.getByRole('button', { name: 'Toggle menu' })
        await userEvent.click(toggle)
        await userEvent.click(toggle)
        expect(container.querySelector('aside')).not.toHaveClass('sidebar--open')
    })

    it('moves focus into the drawer when it opens and offers a close control', async () => {
        const { container } = renderLayout()
        expect(screen.queryByRole('button', { name: 'Close menu' })).not.toBeInTheDocument()
        await userEvent.click(screen.getByRole('button', { name: 'Toggle menu' }))
        const close = screen.getByRole('button', { name: 'Close menu' })
        expect(close).toHaveFocus()
        await userEvent.click(close)
        expect(container.querySelector('aside')).not.toHaveClass('sidebar--open')
        expect(screen.getByRole('button', { name: 'Toggle menu' })).toHaveFocus()
        expect(screen.queryByRole('button', { name: 'Close menu' })).not.toBeInTheDocument()
    })

    it('closes the drawer when a nav link is activated', async () => {
        const { container } = renderLayout()
        await userEvent.click(screen.getByRole('button', { name: 'Toggle menu' }))
        expect(container.querySelector('aside')).toHaveClass('sidebar--open')
        await userEvent.click(screen.getByRole('link', { name: /Parties/ }))
        expect(container.querySelector('aside')).not.toHaveClass('sidebar--open')
        expect(container.querySelector('.mobile-overlay')).toBeNull()
        expect(screen.getByRole('button', { name: 'Toggle menu' })).toHaveFocus()
    })

    it('closes the drawer on Escape and returns focus to the toggle', async () => {
        const { container } = renderLayout()
        await userEvent.keyboard('{Escape}')
        expect(screen.getByRole('button', { name: 'Toggle menu' })).not.toHaveFocus()
        await userEvent.click(screen.getByRole('button', { name: 'Toggle menu' }))
        await userEvent.keyboard('a')
        expect(container.querySelector('aside')).toHaveClass('sidebar--open')
        await userEvent.keyboard('{Escape}')
        expect(container.querySelector('aside')).not.toHaveClass('sidebar--open')
        expect(screen.getByRole('button', { name: 'Toggle menu' })).toHaveFocus()
    })

    it('makes the skip link the first Tab stop and moves focus to <main>', async () => {
        renderLayout()
        await userEvent.tab()
        const skip = screen.getByRole('link', { name: 'Skip to main content' })
        expect(skip).toHaveFocus()
        expect(skip).toHaveAttribute('href', '#main-content')
        const main = screen.getByRole('main')
        expect(main).toHaveAttribute('id', 'main-content')
        expect(main).toHaveAttribute('tabindex', '-1')
        await userEvent.keyboard('{Enter}')
        expect(main).toHaveFocus()
    })

    it('keeps the skip link before the mobile menu toggle and still returns drawer focus', async () => {
        renderLayout()
        const skip = screen.getByRole('link', { name: 'Skip to main content' })
        const toggle = screen.getByRole('button', { name: 'Toggle menu' })
        expect(skip.compareDocumentPosition(toggle) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
        await userEvent.click(toggle)
        await userEvent.keyboard('{Escape}')
        expect(toggle).toHaveFocus()
    })
})
