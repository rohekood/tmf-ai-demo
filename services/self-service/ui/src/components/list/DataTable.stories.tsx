import type { Meta, StoryObj } from '@storybook/react-vite';

import { Eye, Package } from 'lucide-react';
import { createColumnHelper, getCoreRowModel, getSortedRowModel, type SortingState } from '@tanstack/react-table';
import { useReactTable } from '../../hooks/useReactTable';
import { EmptyState } from '../state/EmptyState';
import { StatusBadge } from '../StatusBadge/StatusBadge';
import { DataTable } from './DataTable';
import type { LoadError } from '../state/variants';
import { ButtonLink } from '../button/Button';

interface Spec { id: string; name: string; status: string }
const helper = createColumnHelper<Spec>();
const columns = [
    helper.accessor('name', { header: 'Name' }),
    helper.accessor('status', { header: 'Status', cell: (info) => <StatusBadge status={info.getValue()} />, size: 120 }),
    helper.display({ id: 'actions', header: '', size: 80, cell: () => <Eye size={16} /> }),
];
const rows: Spec[] = [
    { id: '1', name: 'Fibre 1G access', status: 'Active' },
    { id: '2', name: 'Business voice bundle', status: 'Draft' },
    { id: '3', name: 'Legacy ADSL', status: 'Retired' },
];

interface Props { data: Spec[]; isLoading?: boolean; error?: LoadError | null; searched?: boolean; sorting?: SortingState }

function Demo({ data, isLoading = false, error = null, searched = false, sorting = [] }: Props) {
    const table = useReactTable({
        data, columns, getCoreRowModel: getCoreRowModel(), getSortedRowModel: getSortedRowModel(),
        initialState: { sorting },
    });
    return (
        <DataTable
            table={table}
            isLoading={isLoading}
            error={error}
            onRetry={() => undefined}
            subject="specifications"
            empty={
                <EmptyState
                    icon={<Package size={48} />}
                    title={searched ? 'No specifications match your search.' : 'No product specifications found.'}
                    action={searched ? undefined : <ButtonLink variant="primary" to="/catalog/specifications/new">Create your first specification</ButtonLink>}
                />
            }
        />
    );
}

const meta = {
    title: 'Components/List/DataTable',
    component: Demo,
    tags: ['autodocs'],
    decorators: [(Story) => <div style={{ maxWidth: 720 }}><Story /></div>],
} satisfies Meta<typeof Demo>;

export default meta;
type Story = StoryObj<typeof meta>;

/** Unsorted: click a header, or focus it with Tab and press Enter or Space, to sort. */
export const Loaded: Story = { args: { data: rows } };
/** Sorted ascending on Name: the header reports `aria-sort="ascending"`. */
export const SortedAscending: Story = { args: { data: rows, sorting: [{ id: 'name', desc: false }] } };
export const SortedDescending: Story = { args: { data: rows, sorting: [{ id: 'name', desc: true }] } };
/** A 320px container: the table scrolls horizontally inside the card (the region is keyboard-focusable). */
export const Narrow: Story = {
    args: { data: rows },
    decorators: [(Story) => <div style={{ width: 320 }}><Story /></div>],
};
export const Loading: Story = { args: { data: [], isLoading: true } };
/** A failed load: friendly text (no raw Axios message) and a Retry button that refetches the list. */
export const ErrorState: Story = {
    args: { data: [], error: Object.assign(new Error('Request failed with status code 500'), { response: { status: 500 } }) },
};
export const OfflineErrorState: Story = { args: { data: [], error: Object.assign(new Error('Network Error'), { code: 'ERR_NETWORK' }) } };
/**
 * A 401 with auth disabled (as in Storybook): no Sign in button, and the text does not ask the user to
 * sign in. With auth enabled the 401 state shows a "Sign in" button that calls `loginWithRedirect`
 * directly. That is intentional: it bypasses the API client's 30s automatic-redirect cooldown, which
 * only guards against automatic redirect loops, because the click is user-initiated.
 */
export const UnauthorizedAuthDisabled: Story = {
    args: { data: [], error: Object.assign(new Error('Request failed with status code 401'), { response: { status: 401 } }) },
};
export const Empty: Story = { args: { data: [] } };
export const SearchedEmpty: Story = { args: { data: [], searched: true } };
