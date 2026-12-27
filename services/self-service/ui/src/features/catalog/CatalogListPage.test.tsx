import { render, screen, fireEvent } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach } from 'vitest';
import { BrowserRouter } from 'react-router-dom';
import CatalogListPage from './CatalogListPage';
import * as api from './api';
import type { Catalog } from './types';
import { ConfirmProvider } from '../../components/dialogs/ConfirmProvider'
import { acceptConfirm, cancelConfirm, findConfirmDialog } from '../../test/confirmDialog'

vi.mock('./api', async () => {
    const actual = await vi.importActual('./api');
    return { ...actual, useCatalogs: vi.fn(), useCatalogDelete: vi.fn() };
});

const catalogs: Catalog[] = [
    { id: 'c1', name: 'Consumer', description: 'home', validFor: {}, lastUpdate: new Date(2026, 5, 14).toISOString(), lifecycleStatus: 'Active' },
    { id: 'c2', name: 'Business', description: 'biz', validFor: {}, lastUpdate: new Date(2026, 0, 2).toISOString(), lifecycleStatus: 'Draft' },
];

const refetch = vi.fn();

function setup(data: Catalog[] | undefined, opts: { isLoading?: boolean; error?: Error | null; mutate?: ReturnType<typeof vi.fn>; isPending?: boolean } = {}) {
    vi.mocked(api.useCatalogs).mockReturnValue({ data, isLoading: opts.isLoading ?? false, error: opts.error ?? null, refetch } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
    vi.mocked(api.useCatalogDelete).mockReturnValue({ mutate: opts.mutate ?? vi.fn(), isPending: opts.isPending ?? false } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
}

const renderPage = () => render(<BrowserRouter><ConfirmProvider><CatalogListPage /></ConfirmProvider></BrowserRouter>);

beforeEach(() => vi.clearAllMocks());

describe('CatalogListPage', () => {
    it('shows a loading state', () => {
        setup(undefined, { isLoading: true });
        renderPage();
        expect(screen.getByText('Loading catalogs...')).toBeInTheDocument();
    });

    it('shows a friendly error state, not the raw message', () => {
        setup(undefined, { error: new Error('down') });
        renderPage();
        const alert = screen.getByRole('alert');
        expect(alert).toHaveTextContent('Could not load catalogs');
        expect(alert).not.toHaveTextContent('down');
    });

    it('retries through refetch, then shows the data once it loads', () => {
        setup(undefined, { error: new Error('down') });
        const { rerender } = renderPage();
        fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
        expect(refetch).toHaveBeenCalledTimes(1);
        setup([{ id: 'c1', name: 'Main catalog', lifecycleStatus: 'Active' } as Catalog]);
        rerender(<BrowserRouter><ConfirmProvider><CatalogListPage /></ConfirmProvider></BrowserRouter>);
        expect(screen.queryByRole('alert')).toBeNull();
        expect(screen.getByText('Main catalog')).toBeInTheDocument();
    });

    it('shows an empty state with a create CTA', () => {
        setup([]);
        renderPage();
        expect(screen.getByText('No product catalogs found.')).toBeInTheDocument();
        expect(screen.getByRole('link', { name: /create your first catalog/i })).toBeInTheDocument();
    });

    it('renders rows with en-IE formatted dates and View/Edit links', () => {
        setup(catalogs);
        renderPage();
        expect(screen.getByText('Consumer')).toBeInTheDocument();
        expect(screen.getByText('14 Jun 2026')).toBeInTheDocument();
        expect(screen.getAllByTitle('View')[0]).toHaveAttribute('href', '/catalog/catalogs/c1');
        expect(screen.getAllByTitle('Edit')[0]).toHaveAttribute('href', '/catalog/catalogs/c1/edit');
        expect(screen.getByRole('link', { name: 'View Business' })).toBeInTheDocument();
        expect(screen.getByRole('link', { name: 'Edit Consumer' })).toHaveAttribute('href', '/catalog/catalogs/c1/edit');
        expect(screen.getByRole('button', { name: 'Delete Consumer' })).toBeInTheDocument();
    });

    it('filters by search term and shows a no-match empty state', () => {
        setup(catalogs);
        renderPage();
        fireEvent.change(screen.getByPlaceholderText('Search by name or description...'), { target: { value: 'business' } });
        expect(screen.getByText('Business')).toBeInTheDocument();
        expect(screen.queryByText('Consumer')).not.toBeInTheDocument();

        fireEvent.change(screen.getByPlaceholderText('Search by name or description...'), { target: { value: 'zzz' } });
        expect(screen.getByText('No catalogs match your search.')).toBeInTheDocument();
    });

    it('sorts when a column header is clicked', () => {
        setup(catalogs);
        renderPage();
        fireEvent.click(screen.getByText('Name'));
        expect(screen.getByText('Consumer')).toBeInTheDocument();
    });

    it('toggles to descending on a second header click', () => {
        setup(catalogs);
        const { container } = renderPage();
        fireEvent.click(screen.getByText('Name'));
        fireEvent.click(screen.getByText('Name'));
        expect(container.querySelectorAll('th svg').length).toBeGreaterThan(0);
        expect(screen.getAllByRole('row')[1]).toHaveTextContent('Consumer');
    });

    it('deletes a catalog after confirmation', async () => {
        const mutate = vi.fn();
        setup(catalogs, { mutate });
        renderPage();
        fireEvent.click(screen.getAllByTitle('Delete')[0]);
        expect(await findConfirmDialog()).toHaveTextContent('delete catalog');
        expect(mutate).not.toHaveBeenCalled();
        await acceptConfirm();
        expect(mutate).toHaveBeenCalledWith('c1');
    });

    it('does not delete when confirmation is cancelled', async () => {
        const mutate = vi.fn();
        setup(catalogs, { mutate });
        renderPage();
        fireEvent.click(screen.getAllByTitle('Delete')[0]);
        await cancelConfirm();
        expect(mutate).not.toHaveBeenCalled();
    });
});
