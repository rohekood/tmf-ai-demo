import type { ReactNode } from 'react';
import { flexRender, type Table } from '@tanstack/react-table';
import { ChevronDown, ChevronUp } from 'lucide-react';
import { LoadingState } from '../state/LoadingState';
import { ErrorState } from '../state/ErrorState';
import './DataTable.css';

export interface DataTableProps<T> {
    /** The TanStack table instance built by the page (see `useReactTable`). */
    table: Table<T>;
    isLoading: boolean;
    error?: { message: string } | null;
    /** Plural noun for the rows, e.g. "parties": used in the loading, error and footer text. */
    subject: string;
    /** Rendered (usually an `EmptyState`) when there are no rows. */
    empty: ReactNode;
}

/**
 * The list-page body: error, loading, empty, then the sortable table card with
 * a row-count footer. The first matching state wins, in that order.
 */
export function DataTable<T>({ table, isLoading, error, subject, empty }: DataTableProps<T>) {
    if (error) return <ErrorState subject={subject} error={error} mapNotFound={false} variant="card" />;
    if (isLoading) return <LoadingState subject={subject} variant="card" />;
    const rows = table.getRowModel().rows;
    if (rows.length === 0) return <>{empty}</>;

    return (
        <div className="card table-card">
            <table className="data-table">
                <thead>
                    {table.getHeaderGroups().map((headerGroup) => (
                        <tr key={headerGroup.id}>
                            {headerGroup.headers.map((header) => (
                                <th
                                    key={header.id}
                                    onClick={header.column.getToggleSortingHandler()}
                                    className={header.column.getCanSort() ? 'sortable' : ''}
                                    style={{ width: header.getSize() }}
                                >
                                    <div className="th-content">
                                        {flexRender(header.column.columnDef.header, header.getContext())}
                                        {header.column.getIsSorted() === 'asc' && <ChevronUp size={14} />}
                                        {header.column.getIsSorted() === 'desc' && <ChevronDown size={14} />}
                                    </div>
                                </th>
                            ))}
                        </tr>
                    ))}
                </thead>
                <tbody>
                    {rows.map((row) => (
                        <tr key={row.id}>
                            {row.getVisibleCells().map((cell) => (
                                <td key={cell.id}>
                                    {flexRender(cell.column.columnDef.cell, cell.getContext())}
                                </td>
                            ))}
                        </tr>
                    ))}
                </tbody>
            </table>
            <div className="table-footer">
                <span className="table-count">{rows.length} {subject}</span>
            </div>
        </div>
    );
}
