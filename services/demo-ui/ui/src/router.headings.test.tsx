import { render, screen, waitFor } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import { createMemoryRouter, RouterProvider } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'

// Every route renders through the real router, the real Layout and the real page; only the
// network and the auth/provisioning state are stubbed. WCAG 2.4.6 / axe page-has-heading-one:
// each page must expose exactly one h1 (the 404 and the error page included).
const { ctl } = vi.hoisted(() => ({ ctl: { fail: false, layoutFail: false } }))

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
    useAuth: () => {
        if (ctl.layoutFail) throw new Error('layout exploded')
        return {
        enabled: true, isAuthenticated: true, isLoading: false, user: { name: 'T' },
        loginWithRedirect: vi.fn(), logout: vi.fn(),
        }
    },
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

// Derived from the router config so a new route cannot go unchecked: every routable path
// (index routes included, params filled with a fixture, the '*' catch-all as an unknown URL).
type RouteNode = { path?: string; index?: boolean; children?: RouteNode[] }
const collectPaths = (nodes: RouteNode[], base = ''): string[] =>
    nodes.flatMap((node) => {
        const own = node.path === '*' ? '/no/such/page' : node.path ? `${base}/${node.path}`.replace(/\/+/g, '/') : base
        const next = node.path === '*' ? base : own
        if (node.children) return collectPaths(node.children, next)
        // Layout-less index redirect at '/' is not a page of its own.
        return node.index && next === '' ? [] : [own.replace(/:\w+/g, '1') || '/']
    })
const paths = [...new Set(collectPaths(router.routes as RouteNode[]))].filter((p) => p !== '/')

// Lazy page chunks are transformed on first import, which is slow under coverage and CI load.
const SLOW = 20000

const renderAt = (path: string) => {
    const memory = createMemoryRouter(router.routes, { initialEntries: [path] })
    render(
        <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
            <RouterProvider router={memory} />
        </QueryClientProvider>,
    )
}

describe('one h1 per page', () => {
    it('covers the known routes (404 included)', () => {
        expect(paths.length).toBeGreaterThanOrEqual(32)
        expect(paths).toContain('/no/such/page')
        expect(paths).toContain('/order/qualify')
        expect(paths).toContain('/catalog/offerings/1/edit')
        expect(paths).toContain('/debug')
    })

    it.each(paths)('%s renders exactly one h1', async (path) => {
        renderAt(path)
        await waitFor(() => expect(screen.getAllByRole('heading', { level: 1 })).toHaveLength(1), { timeout: SLOW - 2000 })
        // Layout provides the banner/main landmarks and its own branding is not a heading.
        expect(screen.getAllByRole('main')).toHaveLength(1)
        expect(screen.getAllByRole('heading', { level: 1 })).toHaveLength(1)
    }, SLOW)

    it('the route error page renders exactly one h1', async () => {
        ctl.fail = true
        const spy = vi.spyOn(console, 'error').mockImplementation(() => {})
        try {
            renderAt('/order/cart')
            await waitFor(() => expect(screen.getAllByRole('heading', { level: 1 })).toHaveLength(1), { timeout: SLOW - 2000 })
            expect(screen.getByRole('heading', { level: 1, name: 'Something went wrong' })).toBeInTheDocument()
        } finally {
            spy.mockRestore()
            ctl.fail = false
        }
    }, SLOW)

    it('a root-level error (outside Layout) renders exactly one h1', async () => {
        ctl.layoutFail = true
        const spy = vi.spyOn(console, 'error').mockImplementation(() => {})
        try {
            renderAt('/order/qualify')
            await waitFor(() => expect(screen.getAllByRole('heading', { level: 1 })).toHaveLength(1), { timeout: SLOW - 2000 })
            // RootErrorPage supplies its own single main landmark since Layout is gone.
            expect(screen.getAllByRole('main')).toHaveLength(1)
        } finally {
            spy.mockRestore()
            ctl.layoutFail = false
        }
    }, SLOW)
})
