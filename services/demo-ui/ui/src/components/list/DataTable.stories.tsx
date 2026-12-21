import type { Meta, StoryObj } from '@storybook/react-vite';
import { Link } from 'react-router-dom';
import { Eye, Package } from 'lucide-react';
import { createColumnHelper, getCoreRowModel, getSortedRowModel } from '@tanstack/react-table';
import { useReactTable } from '../../hooks/useReactTable';
import { EmptyState } from '../state/EmptyState';
import { StatusBadge } from '../StatusBadge/StatusBadge';
import { DataTable } from './DataTable';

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

interface Props { data: Spec[]; isLoading?: boolean; error?: Error | null; searched?: boolean }

function Demo({ data, isLoading = false, error = null, searched = false }: Props) {
    const table = useReactTable({ data, columns, getCoreRowModel: getCoreRowModel(), getSortedRowModel: getSortedRowModel() });
    return (
        <DataTable
            table={table}
            isLoading={isLoading}
            error={error}
            subject="specifications"
            empty={
                <EmptyState
                    icon={<Package size={48} />}
                    title={searched ? 'No specifications match your search.' : 'No product specifications found.'}
                    action={searched ? undefined : <Link to="/catalog/specifications/new" className="btn btn-primary">Create your first specification</Link>}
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

/** Click a header to sort. */
export const Loaded: Story = { args: { data: rows } };
export const Loading: Story = { args: { data: [], isLoading: true } };
export const ErrorState: Story = { args: { data: [], error: new Error('Request failed with status code 500') } };
export const Empty: Story = { args: { data: [] } };
export const SearchedEmpty: Story = { args: { data: [], searched: true } };
