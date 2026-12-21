import { render, screen, waitFor } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import { createMemoryRouter, RouterProvider } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'

// Every route renders through the real router, the real Layout and the real page; only the
// network and the auth/provisioning state are stubbed. WCAG 2.4.6 / axe page-has-heading-one:
// each page must expose exactly one h1 (the 404 and the error page included).
const { ctl } = vi.hoisted(() => ({ ctl: { fail: false } }))

vi.mock('./api/client', () => ({
    apiClient: {
        get: vi.fn(() => Promise.resolve({ data: [] })),
        post: vi.fn(() => Promise.resolve({ data: {} })),
        put: vi.fn(() => Promise.resolve({ data: {} })),
        patch: vi.fn(() => Promise.resolve({ data: {} })),
        delete: vi.fn(() => Promise.resolve({ data: {} })),
    },
    setAuthToken: vi.fn(),
}))
vi.mock('./auth/context', () => ({
    useAuth: () => ({
        enabled: true, isAuthenticated: true, isLoading: false, user: { name: 'T' },
        loginWithRedirect: vi.fn(), logout: vi.fn(),
    }),
}))
vi.mock('./features/provisioning/useProvisioning', () => ({
    useProvisioning: () => ({ isLoading: false, isError: false, status: 'ready', customerId: 'c1' }),
}))
vi.mock('./features/ordering/CartBadge', () => ({ CartBadge: () => null }))
vi.mock('./features/debug/useDebugWebSocket', () => ({
    useDebugWebSocket: () => ({
        messages: [], isConnected: false, status: 'offline', reconnectAttempt: 0,
        clearMessages: vi.fn(), reconnect: vi.fn(),
    }),
}))
vi.mock('./features/ordering/CartPage', () => ({
    default: () => {
        if (ctl.fail) throw new Error('cart exploded')
        return <h1>Cart</h1>
    },
}))

import { router } from './router'

const paths = [
    '/order/qualify', '/complete-profile',
    '/parties', '/parties/new', '/parties/1', '/parties/1/edit',
    '/customers', '/customers/new', '/customers/1', '/customers/1/edit',
    '/catalog/catalogs', '/catalog/catalogs/new', '/catalog/catalogs/1', '/catalog/catalogs/1/edit',
    '/catalog/categories', '/catalog/categories/new', '/catalog/categories/1', '/catalog/categories/1/edit',
    '/catalog/specifications', '/catalog/specifications/new', '/catalog/specifications/1',
    '/catalog/specifications/1/edit',
    '/catalog/offerings', '/catalog/offerings/new', '/catalog/offerings/1', '/catalog/offerings/1/edit',
    '/order/cart', '/order/checkout', '/order/status/s1', '/order/confirmation/o1',
    '/debug', '/no/such/page',
]

const renderAt = (path: string) => {
    const memory = createMemoryRouter(router.routes, { initialEntries: [path] })
    render(
        <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
            <RouterProvider router={memory} />
        </QueryClientProvider>,
    )
}

describe('one h1 per page', () => {
    it.each(paths)('%s renders exactly one h1', async (path) => {
        renderAt(path)
        await waitFor(() => expect(screen.getAllByRole('heading', { level: 1 })).toHaveLength(1))
        // Layout provides the banner/main landmarks and its own branding is not a heading.
        expect(screen.getAllByRole('main')).toHaveLength(1)
        expect(screen.getAllByRole('heading', { level: 1 })).toHaveLength(1)
    })

    it('the route error page renders exactly one h1', async () => {
        ctl.fail = true
        const spy = vi.spyOn(console, 'error').mockImplementation(() => {})
        renderAt('/order/cart')
        await waitFor(() => expect(screen.getAllByRole('heading', { level: 1 })).toHaveLength(1))
        expect(screen.getByRole('heading', { level: 1, name: 'Something went wrong' })).toBeInTheDocument()
        spy.mockRestore()
        ctl.fail = false
    })
})
