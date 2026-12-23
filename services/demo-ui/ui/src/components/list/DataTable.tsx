import { useEffect, useRef, type ReactNode } from 'react';
import { flexRender, type Table } from '@tanstack/react-table';
import { ChevronDown, ChevronUp } from 'lucide-react';
import { LoadingState } from '../state/LoadingState';
import { ErrorState } from '../state/ErrorState';
import type { LoadError, SignInUnavailableReason } from '../state/variants';
import { useAuth } from '../../auth/context';
import './DataTable.css';

const ARIA_SORT = { none: 'none', asc: 'ascending', desc: 'descending' } as const;

export interface DataTableProps<T> {
    /** The TanStack table instance built by the page (see `useReactTable`). */
    table: Table<T>;
    isLoading: boolean;
    error?: LoadError | null;
    /** Plural noun for the rows, e.g. "parties": used in the loading, error and footer text. */
    subject: string;
    /** Refetches the list: wired to the "Retry" button of the error state. */
    onRetry: () => void;
    /** Rendered (usually an `EmptyState`) when there are no rows. */
    empty: ReactNode;
}

/**
 * The list-page body: error, loading, empty, then the sortable table card with
 * a row-count footer. The first matching state wins, in that order.
 */
export function DataTable<T>({ table, isLoading, error, subject, onRetry, empty }: DataTableProps<T>) {
    // The Retry button unmounts while the list reloads, which would drop keyboard focus to <body>.
    // This plain wrapper stays mounted across error, loading and data: Retry moves focus onto it
    // for the loading phase, and once the list errors again focus moves on to the new Retry button.
    const anchor = useRef<HTMLDivElement>(null);
    const retried = useRef(false);
    useEffect(() => {
        if (error && retried.current) {
            retried.current = false;
            anchor.current?.querySelector<HTMLButtonElement>('.state-error button')?.focus();
        } else if (!error && !isLoading) {
            retried.current = false;
        }
    }, [error, isLoading]);
    // A 401 reaching the UI may mean the client's refresh and one-time login redirect did not help, or
    // that the request was anonymous (no Authorization header), which the client rethrows as a plain 401.
    const { enabled, disabledReason, loginWithRedirect } = useAuth();
    // Sign in is user-initiated, so it calls loginWithRedirect directly and deliberately bypasses the
    // client's 30s automatic-redirect cooldown (which only guards against automatic redirect loops).
    // With auth disabled no button is offered and ErrorState words the 401 without "sign in".
    const signIn = enabled
        ? () => {
            const { pathname, search, hash } = window.location;
            loginWithRedirect({ appState: { returnTo: pathname + search + hash } }).catch((err: unknown) => {
                console.error('Error starting sign in', err);
            });
        }
        : undefined;
    const retry = () => {
        retried.current = true;
        anchor.current?.focus();
        onRetry();
    };
    return (
        // While loading, the wrapper is a named, busy group: focusing it after Retry announces
        // "<subject> list, group, busy" instead of nothing (LoadingState's status region is freshly
        // mounted on reload, which screen readers do not reliably announce by itself). Once data is
        // shown it is a plain div again, so it does not duplicate the "<subject> table" region.
        <div
            ref={anchor}
            tabIndex={-1}
            data-list-anchor=""
            {...(isLoading && !error ? { role: 'group', 'aria-label': `${subject} list`, 'aria-busy': true } : {})}
        >
            <DataTableBody table={table} isLoading={isLoading} error={error} subject={subject} onRetry={retry} onSignIn={signIn} signInUnavailableReason={disabledReason} empty={empty} />
        </div>
    );
}

function DataTableBody<T>({ table, isLoading, error, subject, onRetry, onSignIn, signInUnavailableReason, empty }: DataTableProps<T> & { onSignIn?: () => void; signInUnavailableReason?: SignInUnavailableReason }) {
    if (error) return <ErrorState subject={subject} error={error} mapNotFound={false} variant="card" onRetry={onRetry} onSignIn={onSignIn} signInUnavailableReason={signInUnavailableReason} />;
    if (isLoading) return <LoadingState subject={subject} variant="card" />;
    const rows = table.getRowModel().rows;
    if (rows.length === 0) return <>{empty}</>;

    return (
        <div className="card table-card">
            <div className="table-scroll" role="region" aria-label={`${subject} table`} tabIndex={0}>
                <table className="data-table">
                    <thead>
                        {table.getHeaderGroups().map((headerGroup) => (
                            <tr key={headerGroup.id}>
                                {headerGroup.headers.map((header) => {
                                    const canSort = header.column.getCanSort();
                                    const sorted = header.column.getIsSorted();
                                    const label = header.column.columnDef.header === ''
                                        ? <span className="sr-only">Actions</span>
                                        : flexRender(header.column.columnDef.header, header.getContext());
                                    const content = (
                                        <>
                                            {label}
                                            {sorted === 'asc' && <ChevronUp size={14} aria-hidden="true" />}
                                            {sorted === 'desc' && <ChevronDown size={14} aria-hidden="true" />}
                                        </>
                                    );
                                    return (
                                        <th
                                            key={header.id}
                                            scope="col"
                                            aria-sort={canSort ? ARIA_SORT[sorted === false ? 'none' : sorted] : undefined}
                                            className={canSort ? 'sortable' : ''}
                                            style={{ width: header.getSize() }}
                                        >
                                            {canSort ? (
                                                <button
                                                    type="button"
                                                    className="th-content th-sort"
                                                    onClick={header.column.getToggleSortingHandler()}
                                                >
                                                    {content}
                                                </button>
                                            ) : (
                                                <div className="th-content">{content}</div>
                                            )}
                                        </th>
                                    );
                                })}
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
            </div>
            <div className="table-footer">
                <span className="table-count">{rows.length} {subject}</span>
            </div>
        </div>
    );
}
