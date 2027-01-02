import { createBrowserRouter } from 'react-router-dom';
import { Layout } from './components/layout/Layout';
import { RequireAuth } from './components/auth/RequireAuth';
import { ProvisioningGate } from './components/auth/ProvisioningGate';
import { IndexRedirect } from './components/auth/IndexRedirect';
import { lazy } from 'react';
import { LazyRoute } from './components/LazyRoute/LazyRoute';
import { RouteErrorBoundary } from './features/errors/RouteErrorBoundary';
import { RootErrorPage } from './features/errors/RootErrorPage';
import NotFoundPage from './features/errors/NotFoundPage';

// Lazy load pages for code splitting
const PartyListPage = lazy(() => import('./features/parties/PartyListPage'));
const PartyDetailPage = lazy(() => import('./features/parties/PartyDetailPage'));
const PartyFormPage = lazy(() => import('./features/parties/PartyFormPage'));

const CustomerListPage = lazy(() => import('./features/customers/CustomerListPage'));
const CustomerDetailPage = lazy(() => import('./features/customers/CustomerDetailPage'));
const CustomerEditPage = lazy(() => import('./features/customers/CustomerEditPage'));
const CustomerOnboardPage = lazy(() => import('./features/customers/CustomerOnboardPage'));

const SpecificationListPage = lazy(() => import('./features/catalog/SpecificationListPage'));
const SpecificationDetailPage = lazy(() => import('./features/catalog/SpecificationDetailPage'));
const SpecificationEditPage = lazy(() => import('./features/catalog/SpecificationEditPage'));

const CatalogListPage = lazy(() => import('./features/catalog/CatalogListPage'));
const CatalogDetailPage = lazy(() => import('./features/catalog/CatalogDetailPage'));
const CatalogEditPage = lazy(() => import('./features/catalog/CatalogEditPage'));

const CategoryListPage = lazy(() => import('./features/catalog/CategoryListPage'));
const CategoryDetailPage = lazy(() => import('./features/catalog/CategoryDetailPage'));
const CategoryEditPage = lazy(() => import('./features/catalog/CategoryEditPage'));

const OfferingListPage = lazy(() => import('./features/catalog/OfferingListPage'));
const OfferingDetailPage = lazy(() => import('./features/catalog/OfferingDetailPage'));
const OfferingEditPage = lazy(() => import('./features/catalog/OfferingEditPage'));

const QualifyPage = lazy(() => import('./features/ordering/QualifyPage'));
const CartPage = lazy(() => import('./features/ordering/CartPage'));
const CheckoutPage = lazy(() => import('./features/ordering/CheckoutPage'));
const OrderStatusPage = lazy(() => import('./features/ordering/OrderStatusPage'));
const OrderConfirmationPage = lazy(() => import('./features/ordering/OrderConfirmationPage'));

const MyProductsPage = lazy(() => import('./features/products/MyProductsPage'));
const MyNotificationsPage = lazy(() => import('./features/engagement/MyNotificationsPage'));

const DebugConsolePage = lazy(() => import('./features/debug/DebugConsolePage'));

const CompleteProfilePage = lazy(() => import('./features/provisioning/CompleteProfilePage'));

export const router = createBrowserRouter([
    {
        path: '/',
        element: <Layout />,
        // Catches errors thrown by Layout itself (page errors are caught by the wrapper route below).
        errorElement: <RootErrorPage />,
        children: [
            // Pathless wrapper: errors in any page below render inside the shell (Layout's <main>)
            // instead of React Router's developer error page.
            {
                errorElement: <RouteErrorBoundary />,
                children: [
                    // Landing redirect: authenticated -> dashboard, anonymous -> Check Availability
                    {
                        index: true,
                        element: <IndexRedirect />,
                    },
                    // --- Public (anonymous-accessible): Check Availability only ---
                    {
                        path: 'order/qualify',
                        element: (
                            <LazyRoute>
                                <QualifyPage />
                            </LazyRoute>
                        ),
                    },
                    // --- Protected: everything else requires authentication ---
                    {
                        element: <RequireAuth />,
                        children: [
                            // Provisioning form: authenticated but NOT behind the
                            // provisioning gate (otherwise it would redirect to itself).
                            {
                                path: 'complete-profile',
                                element: (
                                    <LazyRoute>
                                        <CompleteProfilePage />
                                    </LazyRoute>
                                ),
                            },
                            // Everything else also requires a provisioned customer.
                            {
                                element: <ProvisioningGate />,
                                children: [
                                    // Party routes
                                    {
                                        path: 'parties',
                                        children: [
                                            {
                                                index: true,
                                                element: (
                                                    <LazyRoute>
                                                        <PartyListPage />
                                                    </LazyRoute>
                                                ),
                                            },
                                            {
                                                path: 'new',
                                                element: (
                                                    <LazyRoute>
                                                        <PartyFormPage />
                                                    </LazyRoute>
                                                ),
                                            },
                                            {
                                                path: ':id',
                                                element: (
                                                    <LazyRoute>
                                                        <PartyDetailPage />
                                                    </LazyRoute>
                                                ),
                                            },
                                            {
                                                path: ':id/edit',
                                                element: (
                                                    <LazyRoute>
                                                        <PartyFormPage />
                                                    </LazyRoute>
                                                ),
                                            },
                                        ],
                                    },
                                    // Customer routes
                                    {
                                        path: 'customers',
                                        children: [
                                            {
                                                index: true,
                                                element: (
                                                    <LazyRoute>
                                                        <CustomerListPage />
                                                    </LazyRoute>
                                                ),
                                            },
                                            {
                                                path: 'new',
                                                element: (
                                                    <LazyRoute>
                                                        <CustomerOnboardPage />
                                                    </LazyRoute>
                                                ),
                                            },
                                            {
                                                path: ':id',
                                                element: (
                                                    <LazyRoute>
                                                        <CustomerDetailPage />
                                                    </LazyRoute>
                                                ),
                                            },
                                            {
                                                path: ':id/edit',
                                                element: (
                                                    <LazyRoute>
                                                        <CustomerEditPage />
                                                    </LazyRoute>
                                                ),
                                            },
                                        ],
                                    },
                                    // Catalog routes
                                    {
                                        path: 'catalog',
                                        children: [
                                            {
                                                path: 'catalogs',
                                                children: [
                                                    {
                                                        index: true,
                                                        element: (
                                                            <LazyRoute>
                                                                <CatalogListPage />
                                                            </LazyRoute>
                                                        ),
                                                    },
                                                    {
                                                        path: 'new',
                                                        element: (
                                                            <LazyRoute>
                                                                <CatalogEditPage />
                                                            </LazyRoute>
                                                        ),
                                                    },
                                                    {
                                                        path: ':id',
                                                        element: (
                                                            <LazyRoute>
                                                                <CatalogDetailPage />
                                                            </LazyRoute>
                                                        ),
                                                    },
                                                    {
                                                        path: ':id/edit',
                                                        element: (
                                                            <LazyRoute>
                                                                <CatalogEditPage />
                                                            </LazyRoute>
                                                        ),
                                                    },
                                                ]
                                            },
                                            {
                                                path: 'categories',
                                                children: [
                                                    {
                                                        index: true,
                                                        element: (
                                                            <LazyRoute>
                                                                <CategoryListPage />
                                                            </LazyRoute>
                                                        ),
                                                    },
                                                    {
                                                        path: 'new',
                                                        element: (
                                                            <LazyRoute>
                                                                <CategoryEditPage />
                                                            </LazyRoute>
                                                        ),
                                                    },
                                                    {
                                                        path: ':id',
                                                        element: (
                                                            <LazyRoute>
                                                                <CategoryDetailPage />
                                                            </LazyRoute>
                                                        ),
                                                    },
                                                    {
                                                        path: ':id/edit',
                                                        element: (
                                                            <LazyRoute>
                                                                <CategoryEditPage />
                                                            </LazyRoute>
                                                        ),
                                                    },
                                                ],
                                            },
                                            {
                                                path: 'specifications',
                                                children: [
                                                    {
                                                        index: true,
                                                        element: (
                                                            <LazyRoute>
                                                                <SpecificationListPage />
                                                            </LazyRoute>
                                                        ),
                                                    },
                                                    {
                                                        path: 'new',
                                                        element: (
                                                            <LazyRoute>
                                                                <SpecificationEditPage />
                                                            </LazyRoute>
                                                        ),
                                                    },
                                                    {
                                                        path: ':id',
                                                        element: (
                                                            <LazyRoute>
                                                                <SpecificationDetailPage />
                                                            </LazyRoute>
                                                        ),
                                                    },
                                                    {
                                                        path: ':id/edit',
                                                        element: (
                                                            <LazyRoute>
                                                                <SpecificationEditPage />
                                                            </LazyRoute>
                                                        ),
                                                    },
                                                ],
                                            },
                                            {
                                                path: 'offerings',
                                                children: [
                                                    {
                                                        index: true,
                                                        element: (
                                                            <LazyRoute>
                                                                <OfferingListPage />
                                                            </LazyRoute>
                                                        ),
                                                    },
                                                    {
                                                        path: 'new',
                                                        element: (
                                                            <LazyRoute>
                                                                <OfferingEditPage />
                                                            </LazyRoute>
                                                        ),
                                                    },
                                                    {
                                                        path: ':id',
                                                        element: (
                                                            <LazyRoute>
                                                                <OfferingDetailPage />
                                                            </LazyRoute>
                                                        ),
                                                    },
                                                    {
                                                        path: ':id/edit',
                                                        element: (
                                                            <LazyRoute>
                                                                <OfferingEditPage />
                                                            </LazyRoute>
                                                        ),
                                                    },
                                                ],
                                            },
                                        ],
                                    },
                                    // Protected ordering routes (cart, checkout, status, confirmation)
                                    {
                                        path: 'order',
                                        children: [
                                            {
                                                path: 'cart',
                                                element: (
                                                    <LazyRoute>
                                                        <CartPage />
                                                    </LazyRoute>
                                                ),
                                            },
                                            {
                                                path: 'checkout',
                                                element: (
                                                    <LazyRoute>
                                                        <CheckoutPage />
                                                    </LazyRoute>
                                                ),
                                            },
                                            {
                                                path: 'status/:sagaId',
                                                element: (
                                                    <LazyRoute>
                                                        <OrderStatusPage />
                                                    </LazyRoute>
                                                ),
                                            },
                                            {
                                                path: 'confirmation/:orderId',
                                                element: (
                                                    <LazyRoute>
                                                        <OrderConfirmationPage />
                                                    </LazyRoute>
                                                ),
                                            },
                                        ],
                                    },
                                    // The signed-in customer's own products
                                    {
                                        path: 'my-products',
                                        element: (
                                            <LazyRoute>
                                                <MyProductsPage />
                                            </LazyRoute>
                                        ),
                                    },
                                    // The signed-in customer's own notifications and points balance
                                    {
                                        path: 'my-notifications',
                                        element: (
                                            <LazyRoute>
                                                <MyNotificationsPage />
                                            </LazyRoute>
                                        ),
                                    },
                                    // Debug route
                                    {
                                        path: 'debug',
                                        element: (
                                            <LazyRoute>
                                                <DebugConsolePage />
                                            </LazyRoute>
                                        ),
                                    },
                                ],
                            },
                        ],
                    },
                    // Unknown URL: public, so anonymous visitors see the 404 rather than a login redirect.
                    { path: '*', element: <NotFoundPage /> },
                ],
            },
        ],
    },
]);
