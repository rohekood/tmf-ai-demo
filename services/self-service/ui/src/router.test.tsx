import { render, screen, within } from '@testing-library/react'
import { describe, it, expect, vi, afterEach, beforeAll } from 'vitest'
import { createMemoryRouter, RouterProvider } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { readFileSync } from 'node:fs'
import { join } from 'node:path'

const { stub, ctl } = vi.hoisted(() => ({
    ctl: { fail: false, layoutFail: false, authenticated: true },
    stub: (name: string) => () => <div data-testid="page">{name}</div>,
}))

// GUARD: every lazy() page in router.tsx MUST be vi.mock'ed below (enforced by the 'mocks every lazy
// page' test at the end of this file). A lazy page resolving after a pending test's vi.resetModules()
// imports its dependencies from a fresh module registry, so an un-mocked page would mix graphs
// (e.g. a NotificationProvider context that does not match the one the router graph uses).
vi.mock('./features/parties/PartyListPage', () => ({ default: stub('PartyListPage') }))
vi.mock('./features/parties/PartyDetailPage', () => ({ default: stub('PartyDetailPage') }))
vi.mock('./features/parties/PartyFormPage', () => ({ default: stub('PartyFormPage') }))
vi.mock('./features/customers/CustomerListPage', () => ({ default: stub('CustomerListPage') }))
vi.mock('./features/customers/CustomerDetailPage', () => ({ default: stub('CustomerDetailPage') }))
vi.mock('./features/customers/CustomerEditPage', () => ({ default: stub('CustomerEditPage') }))
vi.mock('./features/customers/CustomerOnboardPage', () => ({ default: stub('CustomerOnboardPage') }))
vi.mock('./features/catalog/SpecificationListPage', () => ({ default: stub('SpecificationListPage') }))
vi.mock('./features/catalog/SpecificationDetailPage', () => ({ default: stub('SpecificationDetailPage') }))
vi.mock('./features/catalog/SpecificationEditPage', () => ({ default: stub('SpecificationEditPage') }))
vi.mock('./features/catalog/CatalogListPage', () => ({ default: stub('CatalogListPage') }))
vi.mock('./features/catalog/CatalogDetailPage', () => ({ default: stub('CatalogDetailPage') }))
vi.mock('./features/catalog/CatalogEditPage', () => ({ default: stub('CatalogEditPage') }))
vi.mock('./features/catalog/CategoryListPage', () => ({ default: stub('CategoryListPage') }))
vi.mock('./features/catalog/CategoryDetailPage', () => ({ default: stub('CategoryDetailPage') }))
vi.mock('./features/catalog/CategoryEditPage', () => ({ default: stub('CategoryEditPage') }))
vi.mock('./features/catalog/OfferingListPage', () => ({ default: stub('OfferingListPage') }))
vi.mock('./features/catalog/OfferingDetailPage', () => ({ default: stub('OfferingDetailPage') }))
vi.mock('./features/catalog/OfferingEditPage', () => ({ default: stub('OfferingEditPage') }))
vi.mock('./features/ordering/QualifyPage', () => ({ default: stub('QualifyPage') }))
vi.mock('./features/ordering/CartPage', () => ({
    default: () => {
        if (ctl.fail) throw new Error('cart exploded')
        return <div data-testid="page">CartPage</div>
    },
}))
vi.mock('./features/ordering/CheckoutPage', () => ({ default: stub('CheckoutPage') }))
vi.mock('./features/ordering/OrderStatusPage', () => ({ default: stub('OrderStatusPage') }))
vi.mock('./features/ordering/OrderConfirmationPage', () => ({ default: stub('OrderConfirmationPage') }))
vi.mock('./features/products/MyProductsPage', () => ({ default: stub('MyProductsPage') }))
vi.mock('./features/engagement/MyNotificationsPage', () => ({ default: stub('MyNotificationsPage') }))
vi.mock('./features/debug/DebugConsolePage', () => ({ default: stub('DebugConsolePage') }))
vi.mock('./features/provisioning/CompleteProfilePage', () => ({ default: stub('CompleteProfilePage') }))

vi.mock('./auth/context', () => ({
    useAuth: () => {
        if (ctl.layoutFail) throw new Error('layout exploded')
        return {
            enabled: true, isAuthenticated: ctl.authenticated, isLoading: false, user: { name: 'T' },
            loginWithRedirect: vi.fn(), logout: vi.fn(),
        }
    },
}))
vi.mock('./features/provisioning/useProvisioning', () => ({
    useProvisioning: () => ({ isLoading: false, isError: false, status: 'ready' }),
}))
vi.mock('./features/ordering/CartBadge', () => ({ CartBadge: () => null }))

// Every page is lazy() at module level in router.tsx and a lazy component stays resolved once its
// chunk has loaded. Only the PageLoader-pending tests observe that state, so only they evaluate a
// fresh router graph (loadFreshGraph: vi.resetModules + dynamic import); resetting before every test
// roughly doubled the file's run time. All other tests share one graph loaded in beforeAll and only
// assert on resolved pages, so they are order independent whichever pages were loaded before.
// Dependencies in node_modules are externalised and keep their single React instance.
// NotificationProvider comes from the same graph as the router: its context must match the one the
// pages read.
const loadFreshGraph = async () => {
    vi.resetModules()
    const { router } = await import('./router')
    const { NotificationProvider } = await import('./design-system/components/common/ToastProvider')
    return { router, NotificationProvider }
}
let router: typeof import('./router').router
let NotificationProvider: typeof import('./design-system/components/common/ToastProvider').NotificationProvider
beforeAll(async () => {
    ;({ router, NotificationProvider } = await loadFreshGraph())
})

const cases: Array<[string, string]> = [
    ['/order/qualify', 'QualifyPage'],
    ['/complete-profile', 'CompleteProfilePage'],
    ['/parties', 'PartyListPage'],
    ['/parties/new', 'PartyFormPage'],
    ['/parties/1', 'PartyDetailPage'],
    ['/parties/1/edit', 'PartyFormPage'],
    ['/customers', 'CustomerListPage'],
    ['/customers/new', 'CustomerOnboardPage'],
    ['/customers/1', 'CustomerDetailPage'],
    ['/customers/1/edit', 'CustomerEditPage'],
    ['/catalog/catalogs', 'CatalogListPage'],
    ['/catalog/catalogs/new', 'CatalogEditPage'],
    ['/catalog/catalogs/1', 'CatalogDetailPage'],
    ['/catalog/catalogs/1/edit', 'CatalogEditPage'],
    ['/catalog/categories', 'CategoryListPage'],
    ['/catalog/categories/new', 'CategoryEditPage'],
    ['/catalog/categories/1', 'CategoryDetailPage'],
    ['/catalog/categories/1/edit', 'CategoryEditPage'],
    ['/catalog/specifications', 'SpecificationListPage'],
    ['/catalog/specifications/new', 'SpecificationEditPage'],
    ['/catalog/specifications/1', 'SpecificationDetailPage'],
    ['/catalog/specifications/1/edit', 'SpecificationEditPage'],
    ['/catalog/offerings', 'OfferingListPage'],
    ['/catalog/offerings/new', 'OfferingEditPage'],
    ['/catalog/offerings/1', 'OfferingDetailPage'],
    ['/catalog/offerings/1/edit', 'OfferingEditPage'],
    ['/order/cart', 'CartPage'],
    ['/order/checkout', 'CheckoutPage'],
    ['/order/status/s1', 'OrderStatusPage'],
    ['/order/confirmation/o1', 'OrderConfirmationPage'],
    ['/my-products', 'MyProductsPage'],
    ['/my-notifications', 'MyNotificationsPage'],
    ['/debug', 'DebugConsolePage'],
]

const firstPathPerPage = cases.filter(([, page], i) => cases.findIndex(([, p]) => p === page) === i)

describe('router', () => {
    // Every page is lazy(): until its chunk has loaded the route must show the PageLoader (LazyRoute),
    // not a blank shell. The first assertion runs right after render, before the import() resolves.
    // Each of these tests evaluates its own router graph (loadFreshGraph), so the lazy() components
    // start unresolved whatever order the tests run in.
    it.each(firstPathPerPage)('shows the PageLoader inside the shell while the chunk of %s is pending', async (path, page) => {
        const fresh = await loadFreshGraph()
        const memory = createMemoryRouter(fresh.router.routes, { initialEntries: [path] })
        render(
            <QueryClientProvider client={new QueryClient()}>
                <fresh.NotificationProvider><RouterProvider router={memory} /></fresh.NotificationProvider>
            </QueryClientProvider>,
        )
        const main = screen.getByRole('main')
        expect(main.querySelector('.page-loader')).not.toBeNull()
        expect(within(main).getByRole('status')).toHaveTextContent('Loading...')
        expect(screen.queryByTestId('page')).not.toBeInTheDocument()
        expect(await screen.findByTestId('page')).toHaveTextContent(page)
        expect(main.querySelector('.page-loader')).toBeNull()
    })

    it.each(cases)('routes %s to %s', async (path, page) => {
        const memory = createMemoryRouter(router.routes, { initialEntries: [path] })
        render(
            <QueryClientProvider client={new QueryClient()}>
                <NotificationProvider><RouterProvider router={memory} /></NotificationProvider>
            </QueryClientProvider>,
        )
        expect(await screen.findByTestId('page')).toHaveTextContent(page)
    })

    it('redirects the index route for an authenticated user to /parties', async () => {
        const memory = createMemoryRouter(router.routes, { initialEntries: ['/'] })
        render(
            <QueryClientProvider client={new QueryClient()}>
                <NotificationProvider><RouterProvider router={memory} /></NotificationProvider>
            </QueryClientProvider>,
        )
        expect(await screen.findByTestId('page')).toHaveTextContent('PartyListPage')
        expect(memory.state.location.pathname).toBe('/parties')
    })

    describe('not found and route errors', () => {
        const renderAt = (path: string) => {
            const memory = createMemoryRouter(router.routes, { initialEntries: [path] })
            render(
                <QueryClientProvider client={new QueryClient()}>
                    <NotificationProvider><RouterProvider router={memory} /></NotificationProvider>
                </QueryClientProvider>,
            )
            return memory
        }

        afterEach(() => {
            ctl.fail = false
            ctl.layoutFail = false
            ctl.authenticated = true
            vi.unstubAllEnvs()
            vi.restoreAllMocks()
        })

        it('renders the 404 page inside the shell for an unknown URL', async () => {
            renderAt('/no/such/page')
            expect(await screen.findByRole('heading', { level: 1, name: /page not found/i })).toBeInTheDocument()
            expect(screen.queryByText(/hey developer/i)).not.toBeInTheDocument()
            expect(screen.getByRole('main')).toContainElement(screen.getByRole('heading', { level: 1 }))
            const main = within(screen.getByRole('main'))
            expect(main.getByRole('link', { name: /check availability/i })).toHaveAttribute('href', '/order/qualify')
            expect(main.getByRole('link', { name: /start page/i })).toHaveAttribute('href', '/')
            // Neutral empty state, not the red error alert; the links sit side by side in one group.
            expect(main.queryByRole('alert')).not.toBeInTheDocument()
            expect(main.getByRole('status')).toBeInTheDocument()
            const actions = main.getByRole('link', { name: /start page/i }).parentElement!
            expect(actions).toContainElement(main.getByRole('link', { name: /check availability/i }))
            expect(actions).toHaveClass('not-found-actions')
        })

        it('shows the same 404 to an anonymous visitor instead of the login redirect', async () => {
            ctl.authenticated = false
            const memory = renderAt('/no/such/page')
            expect(await screen.findByRole('heading', { level: 1, name: /page not found/i })).toBeInTheDocument()
            expect(memory.state.location.pathname).toBe('/no/such/page')
        })

        it('shows a friendly error with a reload action and dev details when a route throws', async () => {
            vi.spyOn(console, 'error').mockImplementation(() => {})
            ctl.fail = true
            renderAt('/order/cart')
            expect(await screen.findByRole('heading', { level: 1, name: /something went wrong/i })).toBeInTheDocument()
            expect(screen.getByRole('main')).toContainElement(screen.getByRole('button', { name: /reload/i }))
            expect(screen.getByText(/cart exploded/)).toBeInTheDocument()
            expect(screen.queryByText(/hey developer/i)).not.toBeInTheDocument()
        })

        it('catches an error thrown by Layout itself with a shell-less error page', async () => {
            vi.spyOn(console, 'error').mockImplementation(() => {})
            ctl.layoutFail = true
            renderAt('/order/qualify')
            expect(await screen.findByRole('heading', { level: 1, name: /something went wrong/i })).toBeInTheDocument()
            expect(screen.getByRole('main')).toContainElement(screen.getByRole('button', { name: /reload/i }))
            expect(screen.queryByRole('navigation')).not.toBeInTheDocument()
            expect(screen.queryByText(/TMF Self-Service/)).not.toBeInTheDocument()
            expect(screen.queryByText(/hey developer/i)).not.toBeInTheDocument()
            expect(screen.getByText(/layout exploded/)).toBeInTheDocument()
        })

        it('hides error details outside development', async () => {
            vi.spyOn(console, 'error').mockImplementation(() => {})
            vi.stubEnv('DEV', false)
            ctl.fail = true
            renderAt('/order/cart')
            expect(await screen.findByRole('heading', { level: 1, name: /something went wrong/i })).toBeInTheDocument()
            expect(screen.queryByText(/cart exploded/)).not.toBeInTheDocument()
        })
    })
})

describe('router page mocks', () => {
    it('mocks every lazy page in router.tsx so shared and fresh module graphs never mix', () => {
        const srcDir = __dirname
        // Read from disk: this file's own vi.mock calls are hoisted but remain in the source text.
        const routerSrc = readFileSync(join(srcDir, 'router.tsx'), 'utf8')
        const testSrc = readFileSync(join(srcDir, 'router.test.tsx'), 'utf8')
        // Tolerant of whitespace/newlines, single or double quotes, async arrows and trailing commas.
        const lazyImport = /\blazy\(\s*(?:async\s*)?\(\s*\)\s*=>\s*import\(\s*(['"])([^'"]+)\1\s*,?\s*\)\s*,?\s*\)/g
        const lazyPaths = [...routerSrc.matchAll(lazyImport)].map((m) => m[2])
        const mocked = new Set([...testSrc.matchAll(/^vi\.mock\(\s*(['"])([^'"]+)\1/gm)].map((m) => m[2]))
        // Any lazy( form the parser cannot read (e.g. lazy(loadPage)) must fail loudly, not drop out.
        const lazyCalls = routerSrc.match(/\blazy\(/g) ?? []
        // The import statement itself ('import { lazy } from') has no call paren, so it is not counted.
        expect(lazyPaths).toHaveLength(lazyCalls.length)
        expect(lazyPaths.length).toBeGreaterThan(20)
        expect(lazyPaths.filter((p) => !mocked.has(p))).toEqual([])
    })
})
