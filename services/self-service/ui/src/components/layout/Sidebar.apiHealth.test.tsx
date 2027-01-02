import { render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { Sidebar } from './Sidebar'

vi.mock('../../auth/context', () => ({
    useAuth: () => ({ isAuthenticated: true, isLoading: false, user: { name: 'T', email: 't@example.com' }, logout: vi.fn(), loginWithRedirect: vi.fn() }),
}))
vi.mock('../../features/products/api', () => ({ useMyProductsAvailable: () => true }))
vi.mock('../../features/engagement/api', () => ({ useMyNotificationsAvailable: () => true }))
vi.mock('../../features/ordering/CartBadge', () => ({ CartBadge: () => null }))

const renderSidebar = (collapsed = false) =>
    render(
        <QueryClientProvider client={new QueryClient()}>
            <MemoryRouter>
                <Sidebar collapsed={collapsed} mobileOpen={false} onToggleCollapse={() => {}} onClose={() => {}} />
            </MemoryRouter>
        </QueryClientProvider>,
    )

describe('Sidebar API status', () => {
    const fetchMock = vi.fn()
    beforeEach(() => {
        fetchMock.mockReset()
        vi.stubGlobal('fetch', fetchMock)
    })
    afterEach(() => vi.unstubAllGlobals())

    it('says it is checking, not online, before the health probe answers', () => {
        fetchMock.mockReturnValue(new Promise(() => {}))
        renderSidebar()
        expect(screen.getByRole('status')).toHaveTextContent('Checking API')
        expect(screen.queryByText('API online')).not.toBeInTheDocument()
    })

    it('says online once the probe succeeds', async () => {
        fetchMock.mockResolvedValue(new Response('ok'))
        renderSidebar()
        await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('API online'))
        expect(screen.getByRole('status')).toHaveAttribute('title', 'API connection online')
    })

    it('does not claim the API is online when the probe fails', async () => {
        fetchMock.mockResolvedValue(new Response('down', { status: 503 }))
        renderSidebar()
        await waitFor(() => expect(fetchMock).toHaveBeenCalled())
        expect(screen.getByRole('status')).not.toHaveTextContent('API online')
    })

    it('keeps the status text for assistive tech when collapsed', async () => {
        fetchMock.mockResolvedValue(new Response('ok'))
        renderSidebar(true)
        await waitFor(() => expect(screen.getByRole('status')).toHaveTextContent('API online'))
        expect(screen.getByText('API online')).toHaveClass('sr-only')
    })

    it('has no hard-coded connected class', async () => {
        fetchMock.mockResolvedValue(new Response('down', { status: 503 }))
        const { container } = renderSidebar()
        await waitFor(() => expect(fetchMock).toHaveBeenCalled())
        expect(container.querySelector('.sidebar-status-dot--connected')).toBeNull()
    })
})
