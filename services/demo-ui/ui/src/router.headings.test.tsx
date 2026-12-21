import { render, screen, waitFor } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import { createMemoryRouter, RouterProvider } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'

// Every route renders through the real router, the real Layout and the real page; only the
// network and the auth/provisioning state are stubbed. WCAG 2.4.6 / axe page-has-heading-one:
// each page must expose exactly one h1 (the 404 and the error page included).
const { ctl } = vi.hoisted(() => ({ ctl: { fail: false, layoutFail: false } }))

// Minimal realistic API fixtures, keyed by URL, so every page renders its own content rather
// than falling into the route error boundary. Lists return one item, details a complete-enough
// object, anything unknown an empty list (list pages) or object.
const { fixtures } = vi.hoisted(() => {
    const validFor = { startDateTime: '2025-01-01T00:00:00Z' }
    const common = { id: '1', name: 'Fixture', description: 'Fixture description', lifecycleStatus: 'Active', validFor, lastUpdate: '2025-01-01T00:00:00Z' }
    const party = {
        id: '1', '@type': 'Individual', givenName: 'Jane', familyName: 'Doe', status: 'Active',
        contactMediums: [{ id: 'cm1', mediumType: 'email', value: 'jane@example.com', preferred: true }],
        identifications: [], relatedParties: [],
    }
    const customer = {
        id: '1', name: 'Jane Doe', status: 'active', partyId: 'party-0001', partyName: 'Jane Doe',
        accounts: [], creditProfiles: [], customerInteractions: [], marketSegments: [],
        paymentMethods: [], privacyConsents: [], relatedParties: [],
    }
    const offering = {
        ...common, isBundle: false, isSellable: true, categories: [], attachments: [],
        productOfferingPrice: [], productSpecification: { id: '1', name: 'Fixture' },
    }
    const spec = { ...common, productNumber: 'P-1', isBundle: false, characteristics: [] }
    const category = { ...common, isRoot: true }
    const byUrl: Array<[RegExp, unknown]> = [
        [/^\/api\/parties\/[^/?]+/, party],
        [/^\/api\/parties/, [party]],
        [/^\/api\/customers\/[^/?]+/, customer],
        [/^\/api\/customers/, [customer]],
        [/^\/api\/catalogs\/[^/?]+/, common],
        [/^\/api\/catalogs/, [common]],
        [/^\/api\/categories\/[^/?]+/, category],
        [/^\/api\/categories/, [category]],
        [/^\/api\/specifications\/[^/?]+/, spec],
        [/^\/api\/specifications/, [spec]],
        [/^\/api\/offerings\/[^/?]+/, offering],
        [/^\/api\/offerings/, [offering]],
    ]
    return { fixtures: (url: string) => byUrl.find(([re]) => re.test(url))?.[1] ?? [] }
})

vi.mock('./api/client', () => ({
    apiClient: {
        get: vi.fn((url: string) => Promise.resolve({ data: fixtures(url) })),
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
                <RouterProvider router={memory} />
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
