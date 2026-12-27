import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import { QueryClient, QueryClientProvider, useQuery } from '@tanstack/react-query';
import { createColumnHelper, getCoreRowModel, getSortedRowModel } from '@tanstack/react-table';
import { useReactTable } from '../../hooks/useReactTable';
import { DataTable } from './DataTable';
import { AuthContext, fallbackAuthClient } from '../../auth/context';
import type { LoadError } from '../state/variants';

interface Row { id: string; name: string }
const helper = createColumnHelper<Row>();
const columns = [
    helper.accessor('name', { header: 'Name' }),
    helper.display({ id: 'actions', header: '', cell: () => <button>Open</button>, enableSorting: false }),
];
const rows: Row[] = [{ id: '1', name: 'Bravo' }, { id: '2', name: 'Alpha' }];

function Harness({ data, isLoading = false, error = null, onRetry = () => undefined }: { data: Row[]; isLoading?: boolean; error?: Error | null; onRetry?: () => void }) {
    const table = useReactTable({ data, columns, getCoreRowModel: getCoreRowModel(), getSortedRowModel: getSortedRowModel() });
    return <DataTable table={table} isLoading={isLoading} error={error} subject="things" onRetry={onRetry} empty={<p>Nothing here</p>} />;
}

const names = () => screen.getAllByRole('row').slice(1).map((r) => r.firstElementChild?.textContent);

describe('DataTable', () => {
    it('renders headers, rows and a count footer', () => {
        const { container } = render(<Harness data={rows} />);
        expect(screen.getByRole('columnheader', { name: 'Name' })).toHaveClass('sortable');
        expect(container.querySelector('.card.table-card table.data-table')).not.toBeNull();
        expect(names()).toEqual(['Bravo', 'Alpha']);
        expect(container.querySelector('.table-count')).toHaveTextContent('2 things');
    });

    it('sorts ascending then descending on header clicks and marks the sorted column', () => {
        const { container } = render(<Harness data={rows} />);
        fireEvent.click(screen.getByText('Name'));
        expect(names()).toEqual(['Alpha', 'Bravo']);
        expect(container.querySelectorAll('th svg')).toHaveLength(1);
        fireEvent.click(screen.getByText('Name'));
        expect(names()).toEqual(['Bravo', 'Alpha']);
        expect(container.querySelectorAll('th svg')).toHaveLength(1);
    });

    it('does not mark non-sortable headers', () => {
        render(<Harness data={rows} />);
        expect(screen.getAllByRole('columnheader')[1]).not.toHaveClass('sortable');
    });

    it('renders a focusable sort button inside each sortable header and none for others', () => {
        render(<Harness data={rows} />);
        const [name, actions] = screen.getAllByRole('columnheader');
        expect(name).toHaveAttribute('scope', 'col');
        expect(actions).toHaveAttribute('scope', 'col');
        expect(within(name).getByRole('button', { name: 'Name' })).toBeInTheDocument();
        expect(within(actions).queryByRole('button')).toBeNull();
    });

    it('sorts from the keyboard with Enter and Space and reports aria-sort', async () => {
        const user = userEvent.setup();
        render(<Harness data={rows} />);
        const th = screen.getByRole('columnheader', { name: 'Name' });
        expect(th).toHaveAttribute('aria-sort', 'none');
        await user.tab();
        expect(screen.getByRole('region', { name: 'things table' })).toHaveFocus();
        await user.tab();
        expect(screen.getByRole('button', { name: 'Name' })).toHaveFocus();
        await user.keyboard('{Enter}');
        expect(names()).toEqual(['Alpha', 'Bravo']);
        expect(th).toHaveAttribute('aria-sort', 'ascending');
        await user.keyboard(' ');
        expect(names()).toEqual(['Bravo', 'Alpha']);
        expect(th).toHaveAttribute('aria-sort', 'descending');
    });

    it('does not set aria-sort on non-sortable headers', () => {
        render(<Harness data={rows} />);
        expect(screen.getAllByRole('columnheader')[1]).not.toHaveAttribute('aria-sort');
    });

    it('gives an empty header a visually hidden name', () => {
        render(<Harness data={rows} />);
        const actions = screen.getAllByRole('columnheader')[1];
        expect(actions).toHaveTextContent('Actions');
        expect(actions.querySelector('.sr-only')).not.toBeNull();
    });

    it('wraps the table in a focusable, labelled horizontal scroll region', () => {
        render(<Harness data={rows} />);
        const region = screen.getByRole('region', { name: 'things table' });
        expect(region).toHaveAttribute('tabindex', '0');
        expect(region).toHaveClass('table-scroll');
        expect(within(region).getByRole('table')).toBeInTheDocument();
    });

    it('shows the loading state before anything else but the error', () => {
        render(<Harness data={[]} isLoading />);
        expect(screen.getByRole('status')).toHaveTextContent('Loading things...');
        expect(screen.queryByText('Nothing here')).toBeNull();
    });

    it('shows the error state first, even while loading', () => {
        render(<Harness data={rows} isLoading error={new Error('down')} />);
        expect(screen.getByRole('alert')).toHaveTextContent('Could not load things');
        expect(screen.queryByRole('table')).toBeNull();
    });

    it('keeps a load failure as an alert for a 404 on a list endpoint', () => {
        const notFound = Object.assign(new Error('Request failed with status code 404'), { response: { status: 404 } });
        render(<Harness data={rows} error={notFound} />);
        expect(screen.getByRole('alert')).toHaveTextContent('Could not load things');
        expect(screen.queryByRole('status')).toBeNull();
    });

    it('offers Retry on the error state', async () => {
        const onRetry = vi.fn();
        render(<Harness data={rows} error={new Error('down')} onRetry={onRetry} />);
        await userEvent.click(screen.getByRole('button', { name: 'Retry' }));
        expect(onRetry).toHaveBeenCalledTimes(1);
    });

    it('refetches on Retry and shows the data once the query succeeds', async () => {
        const fetcher = vi.fn().mockRejectedValueOnce(new Error('down')).mockResolvedValue(rows);
        const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
        function QueryHarness() {
            const { data = [], isLoading, error, refetch } = useQuery({ queryKey: ['things'], queryFn: fetcher });
            const table = useReactTable({ data, columns, getCoreRowModel: getCoreRowModel() });
            return <DataTable table={table} isLoading={isLoading} error={error} subject="things" onRetry={() => void refetch()} empty={<p>Nothing here</p>} />;
        }
        render(<QueryClientProvider client={client}><QueryHarness /></QueryClientProvider>);
        await userEvent.click(await screen.findByRole('button', { name: 'Retry' }));
        expect(await screen.findByText('Bravo')).toBeInTheDocument();
        expect(fetcher).toHaveBeenCalledTimes(2);
        expect(screen.queryByRole('alert')).toBeNull();
    });

    it('keeps focus on the wrapper while loading, then moves it to the new Retry button when the list errors again', async () => {
        const rejects: Array<(e: Error) => void> = [];
        const fetcher = vi.fn()
            .mockRejectedValueOnce(new Error('down'))
            .mockImplementation(() => new Promise((_, reject) => { rejects.push(reject); }));
        const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
        function QueryHarness() {
            const { data = [], isLoading, error, refetch } = useQuery({ queryKey: ['things'], queryFn: fetcher });
            const table = useReactTable({ data, columns, getCoreRowModel: getCoreRowModel() });
            return <DataTable table={table} isLoading={isLoading} error={error} subject="things" onRetry={() => void refetch()} empty={<p>Nothing here</p>} />;
        }
        render(<QueryClientProvider client={client}><QueryHarness /></QueryClientProvider>);
        await userEvent.click(await screen.findByRole('button', { name: 'Retry' }));
        expect(await screen.findByRole('status')).toHaveTextContent('Loading things...');
        expect(document.activeElement).toHaveAttribute('data-list-anchor');
        rejects[0]?.(new Error('still down'));
        const retry = await screen.findByRole('button', { name: 'Retry' });
        await waitFor(() => expect(retry).toHaveFocus());
    });

    it('exposes the table as the only named landmark: no near-duplicate "list" group', () => {
        render(<Harness data={rows} />);
        expect(screen.queryByRole('group')).toBeNull();
        expect(screen.getByRole('region', { name: 'things table' })).toBeInTheDocument();
        expect(screen.getAllByRole('region')).toHaveLength(1);
    });

    it('does not steal focus for a later error after a Retry that succeeded', async () => {
        let fail = false;
        const fetcher = vi.fn().mockImplementation(async () => { if (fail) throw new Error('later'); return rows; });
        const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
        function QueryHarness() {
            const { data = [], isLoading, error, refetch } = useQuery({ queryKey: ['things'], queryFn: fetcher });
            const table = useReactTable({ data, columns, getCoreRowModel: getCoreRowModel() });
            return <DataTable table={table} isLoading={isLoading} error={error} subject="things" onRetry={() => void refetch()} empty={<p>Nothing here</p>} />;
        }
        fetcher.mockRejectedValueOnce(new Error('down'));
        render(<QueryClientProvider client={client}><QueryHarness /></QueryClientProvider>);
        await userEvent.click(await screen.findByRole('button', { name: 'Retry' }));
        expect(await screen.findByText('Bravo')).toBeInTheDocument();
        fail = true;
        await client.refetchQueries({ queryKey: ['things'] });
        expect(await screen.findByRole('button', { name: 'Retry' })).not.toHaveFocus();
    });

    describe('a 401 load error', () => {
        const unauthorized = { message: 'Request failed with status code 401', response: { status: 401 } };
        const renderWith = (auth: Partial<typeof fallbackAuthClient>, error: LoadError = unauthorized) => {
            function H() {
                const table = useReactTable({ data: [] as Row[], columns, getCoreRowModel: getCoreRowModel() });
                return <DataTable table={table} isLoading={false} error={error} subject="things" onRetry={() => {}} empty={null} />;
            }
            return render(<AuthContext.Provider value={{ ...fallbackAuthClient, ...auth }}><H /></AuthContext.Provider>);
        };

        it('offers Sign in, which restarts login and returns to the current page', async () => {
            const loginWithRedirect = vi.fn().mockResolvedValue(undefined);
            window.history.pushState({}, '', '/things?x=1#h');
            renderWith({ enabled: true, loginWithRedirect });
            await userEvent.click(screen.getByRole('button', { name: 'Sign in' }));
            expect(loginWithRedirect).toHaveBeenCalledWith({ appState: { returnTo: '/things?x=1#h' } });
        });

        it('logs, rather than throws, when sign-in cannot start', async () => {
            const spy = vi.spyOn(console, 'error').mockImplementation(() => {});
            renderWith({ enabled: true, loginWithRedirect: vi.fn().mockRejectedValue(new Error('nope')) });
            await userEvent.click(screen.getByRole('button', { name: 'Sign in' }));
            expect(spy).toHaveBeenCalledWith('Error starting sign in', expect.any(Error));
            spy.mockRestore();
        });

        it('offers no Sign in when auth is unavailable, and words the 401 by reason', () => {
            const a = renderWith({ enabled: false, disabledReason: 'not-configured' });
            expect(screen.queryByRole('button', { name: 'Sign in' })).toBeNull();
            expect(screen.getByRole('alert')).toHaveTextContent('You are not signed in, so things could not be loaded. Sign-in is not available on this page; contact an administrator.');
            expect(screen.getByRole('alert')).not.toHaveTextContent(/session|expired|reload/i);
            a.unmount();
            const b = renderWith({ enabled: false, disabledReason: 'insecure-origin' });
            expect(screen.queryByRole('button', { name: 'Sign in' })).toBeNull();
            expect(screen.getByRole('alert')).toHaveTextContent('Sign-in needs a secure (HTTPS) address');
            b.unmount();
        });

        it('offers no Sign in for a 403', () => {
            renderWith({ enabled: true, loginWithRedirect: vi.fn() }, { message: 'x', response: { status: 403 } });
            expect(screen.queryByRole('button', { name: 'Sign in' })).toBeNull();
            expect(screen.getByRole('alert')).toHaveTextContent('You are not allowed to view things.');
        });
    });

    it('names the focusable wrapper as a busy group only while loading', () => {
        const { rerender } = render(<Harness data={rows} isLoading />);
        // Focusing the wrapper while loading must announce a name and the busy state; the status
        // region inside carries the "Loading things..." text.
        const group = screen.getByRole('group', { name: 'things list' });
        expect(group).toHaveAttribute('tabindex', '-1');
        expect(group).toHaveAttribute('aria-busy', 'true');
        expect(within(group).getByRole('status')).toHaveTextContent('Loading things...');
        group.focus();
        expect(group).toHaveFocus();
        rerender(<Harness data={rows} />);
        expect(screen.queryByRole('group')).toBeNull();
        expect(group).toHaveFocus();
        expect(group).not.toHaveAttribute('aria-busy');
        rerender(<Harness data={rows} error={new Error('down')} isLoading />);
        expect(screen.queryByRole('group')).toBeNull();
    });

    it('shows the empty slot when there are no rows', () => {
        render(<Harness data={[]} />);
        expect(screen.getByText('Nothing here')).toBeInTheDocument();
        expect(screen.queryByRole('table')).toBeNull();
    });
});
