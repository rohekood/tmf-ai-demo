import { render, screen, waitFor } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import { createMemoryRouter, RouterProvider } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'

// Every route renders through the real router, the real Layout and the real page; only the
// network and the auth/provisioning state are stubbed. WCAG 2.4.6 / axe page-has-heading-one:
// each page must expose exactly one h1 (the 404 and the error page included).
const { ctl } = vi.hoisted(() => ({ ctl: { fail: false, layoutFail: false } }))

// Realistic API fixtures live in ./test/fixtures/api (loaded lazily: vi.mock is hoisted).
vi.mock('./api/client', async () => {
    const { apiFixture } = await import('./test/fixtures/api')
    return {
        apiClient: {
            get: vi.fn((url: string) => Promise.resolve({ data: apiFixture(url) })),
            post: vi.fn(() => Promise.resolve({ data: {} })),
            put: vi.fn(() => Promise.resolve({ data: {} })),
            patch: vi.fn(() => Promise.resolve({ data: {} })),
            delete: vi.fn(() => Promise.resolve({ data: {} })),
        },
        setAuthToken: vi.fn(),
    }
})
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
vi.mock('./features/debug/useDebugWebSocket', async (importOriginal) => ({
    ...(await importOriginal<typeof import('./features/debug/useDebugWebSocket')>()),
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

import { ConfirmProvider } from './components/dialogs/ConfirmProvider'
import { NotificationProvider } from './design-system/components/common/ToastProvider'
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

const expectedH1: Record<string, string> = {
    '/order/qualify': 'Service Qualification',
    '/complete-profile': 'Complete your profile',
    '/parties': 'Parties',
    '/parties/1': 'Jane Doe',
    '/customers': 'Customers',
    '/customers/1': 'Jane Doe',
    '/catalog/catalogs': 'Product Catalogs',
    '/catalog/catalogs/1': 'Fixture',
    '/catalog/categories/1': 'Fixture',
    '/catalog/specifications/1': 'Fixture',
    '/catalog/offerings/1': 'Fixture',
    '/no/such/page': 'Page not found',
}

const renderAt = (path: string) => {
    const memory = createMemoryRouter(router.routes, { initialEntries: [path] })
    render(
        <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
            <NotificationProvider>
                <ConfirmProvider><RouterProvider router={memory} /></ConfirmProvider>
            </NotificationProvider>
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
        const h1 = screen.getByRole('heading', { level: 1 })
        // The one h1 must be the page's own, not the error boundary's or the 404's (the stub
        // data has to be realistic enough for every page to render).
        if (path !== '/no/such/page') expect(h1.textContent).not.toMatch(/Something went wrong|Page not found/)
        // Key routes prove their own page heading (a route-error h1 would also be "one h1").
        if (path in expectedH1) expect(h1).toHaveTextContent(expectedH1[path])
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

// axe `heading-order` (UI-023): the whole outline of a detail page is the h1 followed by its
// section titles (h2, DetailSection); a level may only go one deeper than the previous heading.
describe('detail pages keep a sequential heading outline', () => {
    const detailRoutes: Record<string, string[]> = {
        '/parties/1': ['Basic Information', 'Contact Mediums', 'Identifications', 'Related Parties', 'External References', 'Tax Exemptions', 'Attachments'],
        '/customers/1': ['Basic Information', 'Credit Profile', 'Customer Accounts', 'Privacy Consents', 'Related Parties', 'Payment Methods', 'Market Segments', 'Interactions'],
        '/catalog/catalogs/1': ['Overview', 'Quick Stats'],
        '/catalog/categories/1': ['Overview', 'Quick Stats'],
        '/catalog/specifications/1': ['Overview', 'Characteristics', 'Quick Stats'],
        '/catalog/offerings/1': ['Overview', 'Pricing', 'Quick Stats'],
    }

    it.each(Object.entries(detailRoutes))('%s: h1, then only h2 sections, no skipped level', async (path, expectedSections) => {
        renderAt(path)
        await waitFor(() => expect(screen.getAllByRole('heading', { level: 1 })).toHaveLength(1), { timeout: SLOW - 2000 })
        // Wait for the first section: the page rendered, not just its loading state.
        await screen.findByRole('heading', { level: 2, name: expectedSections[0] })
        // Only the page content (inside <main>) is checked: the app chrome has its own landmarks.
        const main = screen.getByRole('main')
        const own = Array.from(main.querySelectorAll('h1,h2,h3,h4,h5,h6'))
        const ownLevels = own.map((h) => Number(h.tagName.slice(1)))
        expect(ownLevels[0]).toBe(1)
        ownLevels.slice(1).forEach((level, i) => expect(level, `heading ${i + 1} follows level ${ownLevels[i]}`).toBeLessThanOrEqual(ownLevels[i] + 1))
        expect(ownLevels).not.toContain(3)
        const sections = own.filter((h) => h.tagName === 'H2').map((h) => h.textContent)
        expect(sections).toEqual(expect.arrayContaining(expectedSections))
    }, SLOW)
})
