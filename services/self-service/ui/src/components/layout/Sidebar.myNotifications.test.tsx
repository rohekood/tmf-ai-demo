import { render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createQueryWrapper } from '../../test/queryWrapper'
import { Sidebar } from './Sidebar'

const auth = vi.hoisted(() => ({ isAuthenticated: true }))
vi.mock('../../auth/context', () => ({
    useAuth: () => ({ isAuthenticated: auth.isAuthenticated, isLoading: false, user: { name: 'T', email: 't@example.com' } }),
}))
vi.mock('../../hooks/useApiHealth', () => ({ useApiHealth: () => 'online' }))
vi.mock('../../features/ordering/CartBadge', () => ({ CartBadge: () => null }))
vi.mock('../auth/LoginButton', () => ({ LoginButton: () => null }))
vi.mock('../../api/client', () => ({ apiClient: { get: vi.fn() } }))

import { apiClient } from '../../api/client'

const renderSidebar = (collapsed = false) => {
    const { wrapper: Wrapper } = createQueryWrapper()
    return render(
        <Wrapper>
            <MemoryRouter>
                <Sidebar collapsed={collapsed} mobileOpen={false} onToggleCollapse={() => {}} onClose={() => {}} />
            </MemoryRouter>
        </Wrapper>,
    )
}

beforeEach(() => {
    vi.clearAllMocks()
    auth.isAuthenticated = true
})

describe('Sidebar "Notifications" item', () => {
    it('is shown while the route works', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: { notifications: [] }, headers: {} })
        renderSidebar()
        await waitFor(() => expect(apiClient.get).toHaveBeenCalledWith('/api/me/notifications', expect.anything()))
        expect(screen.getByRole('link', { name: 'Notifications' })).toHaveAttribute('href', '/my-notifications')
    })

    it('keeps a title when the sidebar is collapsed', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: { notifications: [] }, headers: {} })
        renderSidebar(true)
        await waitFor(() => expect(apiClient.get).toHaveBeenCalled())
        expect(screen.getByTitle('Notifications')).toBeInTheDocument()
    })

    it('is hidden once the BFF answers 404 for the route', async () => {
        vi.mocked(apiClient.get).mockRejectedValue(Object.assign(new Error('nf'), { response: { status: 404 } }))
        renderSidebar()
        await waitFor(() => expect(screen.queryByRole('link', { name: 'Notifications' })).toBeNull())
        expect(screen.getByRole('link', { name: 'Shopping Cart' })).toBeInTheDocument()
    })

    it('does not probe for an anonymous visitor', () => {
        auth.isAuthenticated = false
        renderSidebar()
        expect(apiClient.get).not.toHaveBeenCalled()
        expect(screen.queryByRole('link', { name: 'Notifications' })).toBeNull()
    })
})
