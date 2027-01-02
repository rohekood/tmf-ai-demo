import { render, screen } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import { MemoryRouter } from 'react-router-dom'
import { Sidebar } from './Sidebar'
import { NotificationProvider } from '../../design-system/components/common/ToastProvider'

type TestUser = { name?: string; email?: string; picture?: string }
let auth: { isAuthenticated: boolean; isLoading: boolean; user?: TestUser } = { isAuthenticated: false, isLoading: false }
vi.mock('../../auth/context', () => ({
    useAuth: () => ({ ...auth, enabled: true, loginWithRedirect: vi.fn(), logout: vi.fn() }),
}))
vi.mock('../../hooks/useApiHealth', () => ({ useApiHealth: () => 'online' }))
vi.mock('../../features/products/api', () => ({ useMyProductsAvailable: () => true }))
vi.mock('../../features/engagement/api', () => ({ useMyNotificationsAvailable: () => true }))
vi.mock('../../features/ordering/CartBadge', () => ({ CartBadge: () => null }))

const renderSidebar = (props: { collapsed?: boolean; mobileOpen?: boolean; at?: string } = {}) =>
    render(
        <NotificationProvider>
            <MemoryRouter initialEntries={[props.at ?? '/']}>
                <Sidebar collapsed={props.collapsed ?? false} mobileOpen={props.mobileOpen ?? false} onToggleCollapse={() => {}} onClose={() => {}} />
            </MemoryRouter>
        </NotificationProvider>,
    )

describe('Sidebar states', () => {
    it('anonymous: only public nav plus a login prompt', () => {
        auth = { isAuthenticated: false, isLoading: false }
        renderSidebar()
        expect(screen.queryByRole('link', { name: 'Parties' })).not.toBeInTheDocument()
        expect(screen.getByRole('link', { name: 'Check Availability' })).toBeInTheDocument()
        expect(screen.getByText('Please login to continue')).toBeInTheDocument()
    })

    it('anonymous and collapsed: no login prompt', () => {
        auth = { isAuthenticated: false, isLoading: false }
        renderSidebar({ collapsed: true })
        expect(screen.queryByText('Please login to continue')).not.toBeInTheDocument()
    })

    it('loading: no user section at all', () => {
        auth = { isAuthenticated: false, isLoading: true }
        renderSidebar()
        expect(screen.queryByText('Please login to continue')).not.toBeInTheDocument()
    })

    it('authenticated without picture or name falls back to "U"', () => {
        auth = { isAuthenticated: true, isLoading: false, user: {} }
        renderSidebar()
        expect(screen.getByText('U')).toBeInTheDocument()
    })

    it('authenticated without a picture shows the first initial', () => {
        auth = { isAuthenticated: true, isLoading: false, user: { name: 'Zed' } }
        renderSidebar()
        expect(screen.getByText('Z')).toBeInTheDocument()
    })

    it('picture without a name uses the generic alt text', () => {
        auth = { isAuthenticated: true, isLoading: false, user: { picture: 'https://x/y.png' } }
        renderSidebar()
        expect(screen.getByAltText('User')).toHaveAttribute('src', 'https://x/y.png')
    })

    it('marks the current route active and applies mobile-open class', () => {
        auth = { isAuthenticated: true, isLoading: false, user: { name: 'A' } }
        const { container } = renderSidebar({ at: '/parties', mobileOpen: true })
        expect(screen.getByRole('link', { name: 'Parties' })).toHaveClass('sidebar-nav-item--active')
        expect(screen.getByRole('link', { name: 'Customers' })).not.toHaveClass('sidebar-nav-item--active')
        expect(container.querySelector('aside')).toHaveClass('sidebar--open')
    })
})

describe('Sidebar with non-string or empty Auth0 claims', () => {
    it.each([
        ['a numeric name', { name: 12345 }, 'U'],
        ['an object name', { name: { first: 'x' } }, 'U'],
        ['an empty name', { name: '   ' }, 'U'],
        ['a missing name', {}, 'U'],
        ['a numeric name with an email', { name: 12345, email: 'bo@x.io' }, 'B'],
        ['a numeric picture', { picture: 42, name: 'Zed' }, 'Z'],
        ['a javascript: picture', { picture: 'javascript:alert(1)', name: 'Zed' }, 'Z'],
        ['a data: picture', { picture: 'data:image/png;base64,AAAA', name: 'Zed' }, 'Z'],
        ['a remote http: picture', { picture: 'http://example.com/a.png', name: 'Zed' }, 'Z'],
    ])('renders without throwing for %s', (_label, user, initial) => {
        auth = { isAuthenticated: true, isLoading: false, user: user as unknown as TestUser }
        renderSidebar()
        expect(screen.getByText(initial)).toBeInTheDocument()
        expect(screen.queryByRole('img')).not.toBeInTheDocument()
    })

    it('does not render non-string name or email text', () => {
        auth = { isAuthenticated: true, isLoading: false, user: { name: 12345, email: { a: 1 } } as unknown as TestUser }
        renderSidebar()
        expect(screen.queryByText('12345')).not.toBeInTheDocument()
    })
})
