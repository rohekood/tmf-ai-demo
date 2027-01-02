import { render, screen } from '@testing-library/react';
import { describe, it, expect } from 'vitest';
import { Sidebar } from './Sidebar';
import { MemoryRouter } from 'react-router-dom';

import { vi } from 'vitest';

// Mock useAuth
vi.mock("../../auth/context", () => ({
    useAuth: () => ({
        isAuthenticated: true,
        user: { name: 'Test User', email: 'test@example.com', picture: 'https://example.com/avatar.jpg' },
        logout: vi.fn(),
        loginWithRedirect: vi.fn(),
        isLoading: false
    })
}));

vi.mock('../../hooks/useApiHealth', () => ({ useApiHealth: () => 'online' }))
vi.mock('../../features/products/api', () => ({ useMyProductsAvailable: () => true }))
vi.mock('../../features/engagement/api', () => ({ useMyNotificationsAvailable: () => true }))
vi.mock('../../features/ordering/CartBadge', () => ({
    CartBadge: () => null,
}));

describe('Sidebar', () => {
    it('renders navigation links', () => {
        const props = {
            collapsed: false,
            mobileOpen: false,
            onToggleCollapse: () => { },
            onClose: () => { },
        };

        render(
            <MemoryRouter>
                <Sidebar {...props} />
            </MemoryRouter>
        );

        expect(screen.getByRole('link', { name: 'Parties' })).toBeInTheDocument();
        expect(screen.getByRole('link', { name: 'Customers' })).toBeInTheDocument();
        expect(screen.getByRole('link', { name: 'Debug Console' })).toBeInTheDocument();
        expect(screen.getByRole('link', { name: 'My products' })).toHaveAttribute('href', '/my-products');
        expect(screen.getByRole('status')).toHaveTextContent('API online');
    });

    it('renders user avatar but hides info when collapsed', () => {
        render(
            <MemoryRouter>
                <Sidebar collapsed={true} mobileOpen={false} onToggleCollapse={() => { }} onClose={() => { }} />
            </MemoryRouter>
        );

        // Avatar should be visible
        expect(screen.getByRole('img', { name: 'Test User' })).toBeInTheDocument();

        // User details group and Logout button should be hidden (removed from DOM)
        expect(screen.queryByRole('group', { name: /user details/i })).not.toBeInTheDocument();
        expect(screen.queryByRole('button', { name: /log out/i })).not.toBeInTheDocument();
    });

    describe('Ordering section', () => {
        it('renders "Ordering" section heading and both nav links', () => {
            render(
                <MemoryRouter>
                    <Sidebar collapsed={false} mobileOpen={false} onToggleCollapse={() => { }} onClose={() => { }} />
                </MemoryRouter>
            );

            expect(screen.getByText('Ordering')).toBeInTheDocument();
            expect(screen.getByRole('link', { name: /Check Availability/i })).toBeInTheDocument();
            expect(screen.getByRole('link', { name: /Shopping Cart/i })).toBeInTheDocument();
        });

        it('renders "Check Availability" link pointing to /order/qualify', () => {
            render(
                <MemoryRouter>
                    <Sidebar collapsed={false} mobileOpen={false} onToggleCollapse={() => { }} onClose={() => { }} />
                </MemoryRouter>
            );

            const link = screen.getByRole('link', { name: /Check Availability/i });
            expect(link).toHaveAttribute('href', '/order/qualify');
        });

        it('renders "Shopping Cart" link pointing to /order/cart', () => {
            render(
                <MemoryRouter>
                    <Sidebar collapsed={false} mobileOpen={false} onToggleCollapse={() => { }} onClose={() => { }} />
                </MemoryRouter>
            );

            const link = screen.getByRole('link', { name: /Shopping Cart/i });
            expect(link).toHaveAttribute('href', '/order/cart');
        });
    });
});

describe('Sidebar section titles', () => {
    it('are not headings (the outline starts at the page h1) and label their nav groups', () => {
        render(
            <MemoryRouter>
                <Sidebar collapsed={false} mobileOpen={false} onToggleCollapse={() => { }} onClose={() => { }} />
            </MemoryRouter>
        );
        expect(screen.queryAllByRole('heading', { level: 3 })).toHaveLength(0);
        expect(screen.getByRole('group', { name: 'Ordering' })).toContainElement(screen.getByRole('link', { name: /Check Availability/i }));
    });

    it('names the groups with aria-label when collapsed (no title is rendered)', () => {
        render(
            <MemoryRouter>
                <Sidebar collapsed mobileOpen={false} onToggleCollapse={() => { }} onClose={() => { }} />
            </MemoryRouter>
        );
        expect(screen.queryByText('Ordering')).not.toBeInTheDocument();
        expect(screen.getByRole('group', { name: 'Ordering' })).toContainElement(screen.getByRole('link', { name: /Check Availability/i }));
    });
});
