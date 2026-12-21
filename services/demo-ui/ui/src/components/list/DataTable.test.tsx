import { fireEvent, render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { createColumnHelper, getCoreRowModel, getSortedRowModel } from '@tanstack/react-table';
import { useReactTable } from '../../hooks/useReactTable';
import { DataTable } from './DataTable';

interface Row { id: string; name: string }
const helper = createColumnHelper<Row>();
const columns = [
    helper.accessor('name', { header: 'Name' }),
    helper.display({ id: 'actions', header: '', cell: () => <button>Open</button>, enableSorting: false }),
];
const rows: Row[] = [{ id: '1', name: 'Bravo' }, { id: '2', name: 'Alpha' }];

function Harness({ data, isLoading = false, error = null }: { data: Row[]; isLoading?: boolean; error?: Error | null }) {
    const table = useReactTable({ data, columns, getCoreRowModel: getCoreRowModel(), getSortedRowModel: getSortedRowModel() });
    return <DataTable table={table} isLoading={isLoading} error={error} subject="things" empty={<p>Nothing here</p>} />;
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

    it('shows the loading state before anything else but the error', () => {
        render(<Harness data={[]} isLoading />);
        expect(screen.getByRole('status')).toHaveTextContent('Loading things...');
        expect(screen.queryByText('Nothing here')).toBeNull();
    });

    it('shows the error state first, even while loading', () => {
        render(<Harness data={rows} isLoading error={new Error('down')} />);
        expect(screen.getByRole('alert')).toHaveTextContent('Failed to load things: down');
        expect(screen.queryByRole('table')).toBeNull();
    });

    it('keeps "Failed to load" as an alert for a 404 on a list endpoint', () => {
        const notFound = Object.assign(new Error('Request failed with status code 404'), { response: { status: 404 } });
        render(<Harness data={rows} error={notFound} />);
        expect(screen.getByRole('alert')).toHaveTextContent('Failed to load things: Request failed with status code 404');
        expect(screen.queryByRole('status')).toBeNull();
    });

    it('shows the empty slot when there are no rows', () => {
        render(<Harness data={[]} />);
        expect(screen.getByText('Nothing here')).toBeInTheDocument();
        expect(screen.queryByRole('table')).toBeNull();
    });
});
