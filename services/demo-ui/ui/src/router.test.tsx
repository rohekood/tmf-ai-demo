import { render, screen } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import { createMemoryRouter, RouterProvider } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'

const { stub } = vi.hoisted(() => ({
    stub: (name: string) => () => <div data-testid="page">{name}</div>,
}))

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
vi.mock('./features/ordering/CartPage', () => ({ default: stub('CartPage') }))
vi.mock('./features/ordering/CheckoutPage', () => ({ default: stub('CheckoutPage') }))
vi.mock('./features/ordering/OrderStatusPage', () => ({ default: stub('OrderStatusPage') }))
vi.mock('./features/ordering/OrderConfirmationPage', () => ({ default: stub('OrderConfirmationPage') }))
vi.mock('./features/debug/DebugConsolePage', () => ({ default: stub('DebugConsolePage') }))
vi.mock('./features/provisioning/CompleteProfilePage', () => ({ default: stub('CompleteProfilePage') }))

vi.mock('./auth/context', () => ({
    useAuth: () => ({
        enabled: true, isAuthenticated: true, isLoading: false, user: { name: 'T' },
        loginWithRedirect: vi.fn(), logout: vi.fn(),
    }),
}))
vi.mock('./features/provisioning/useProvisioning', () => ({
    useProvisioning: () => ({ isLoading: false, isError: false, status: 'ready' }),
}))
vi.mock('./features/ordering/CartBadge', () => ({ CartBadge: () => null }))

import { router } from './router'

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
    ['/debug', 'DebugConsolePage'],
]

describe('router', () => {
    it.each(cases)('routes %s to %s', async (path, page) => {
        const memory = createMemoryRouter(router.routes, { initialEntries: [path] })
        render(
            <QueryClientProvider client={new QueryClient()}>
                <RouterProvider router={memory} />
            </QueryClientProvider>,
        )
        expect(await screen.findByTestId('page')).toHaveTextContent(page)
    })

    it('redirects the index route for an authenticated user to /parties', async () => {
        const memory = createMemoryRouter(router.routes, { initialEntries: ['/'] })
        render(
            <QueryClientProvider client={new QueryClient()}>
                <RouterProvider router={memory} />
            </QueryClientProvider>,
        )
        expect(await screen.findByTestId('page')).toHaveTextContent('PartyListPage')
        expect(memory.state.location.pathname).toBe('/parties')
    })
})
