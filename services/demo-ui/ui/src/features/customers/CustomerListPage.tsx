import { useState, useMemo, useCallback } from 'react';
import { Link } from 'react-router-dom';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import {
    createColumnHelper,
    getCoreRowModel,
    getSortedRowModel,
    type SortingState,
} from '@tanstack/react-table';
import { useReactTable } from '../../hooks/useReactTable';
import { useConfirm } from '../../components/dialogs/Confirm';
import { Plus, Eye, Edit, Trash2, ExternalLink, UserPlus } from 'lucide-react';
import { EmptyState } from '../../components/state/EmptyState';
import { useCustomers, useDeleteCustomer } from './api';
import type { Customer } from './types';
import './CustomerListPage.css';
import { IconButton } from '../../design-system/components/common/IconButton';
import { IconButtonArea } from '../../design-system/components/common/IconButtonArea';
import { StatusBadge } from '../../components/StatusBadge/StatusBadge';
import { SearchBar } from '../../components/list/SearchBar';
import { DataTable } from '../../components/list/DataTable';
import { useListSearch } from '../../hooks/useListSearch';
import { rowName } from '../rowName';
import { ButtonLink } from '../../components/button/Button';

const columnHelper = createColumnHelper<Customer>();

export default function CustomerListPage() {
    const [sorting, setSorting] = useState<SortingState>([]);

    const search = useListSearch({ urlParam: 'q' });

    const { data: customers = [], isLoading, error, refetch } = useCustomers(
        search.query ? { search: search.query } : undefined
    );

    const deleteMutation = useDeleteCustomer();
    const confirmAction = useConfirm();

    const handleDelete = useCallback(async (id: string, name: string) => {
        const confirmed = await confirmAction({
            title: 'Delete customer',
            message: `Are you sure you want to delete customer "${name}"?`,
            confirmLabel: 'Delete',
            tone: 'danger',
        });
        if (confirmed) {
            deleteMutation.mutate(id);
        }
    }, [deleteMutation, confirmAction]);

    const columns = useMemo(
        () => [
            columnHelper.accessor('name', {
                header: 'Name',
                cell: (info) => <span className="customer-name">{info.getValue()}</span>,
            }),
            columnHelper.accessor('status', {
                header: 'Status',
                cell: (info) => (
                    <StatusBadge status={info.getValue()} />
                ),
                size: 120,
            }),
            columnHelper.accessor('partyId', {
                header: 'Party Reference',
                cell: (info) => (
                    <Link to={`/parties/${info.getValue()}`} className="party-link">
                        {info.row.original.partyName || info.getValue().slice(0, 8) + '...'}
                        <ExternalLink size={12} />
                    </Link>
                ),
                size: 180,
            }),
            columnHelper.accessor((row) => row.accounts?.length || 0, {
                id: 'accounts',
                header: 'Accounts',
                cell: (info) => (
                    <span className="count-text">{info.getValue()} accounts</span>
                ),
                size: 100,
            }),
            columnHelper.display({
                id: 'actions',
                header: '',
                cell: (info) => (
                    <IconButtonArea alignment="end">
                        <IconButton
                            to={`/customers/${info.row.original.id}`}
                            icon={<Eye size={16} />}
                            title="View"
                            aria-label={`View ${rowName(info.row.original.name, 'customer', info.row.original.id)}`}
                        />
                        <IconButton
                            to={`/customers/${info.row.original.id}/edit`}
                            icon={<Edit size={16} />}
                            title="Edit"
                            aria-label={`Edit ${rowName(info.row.original.name, 'customer', info.row.original.id)}`}
                        />
                        <IconButton
                            variant="danger"
                            title="Delete"
                            aria-label={`Delete ${rowName(info.row.original.name, 'customer', info.row.original.id)}`}
                            onClick={() => handleDelete(info.row.original.id, rowName(info.row.original.name, 'customer', info.row.original.id))}
                            disabled={deleteMutation.isPending}
                            icon={<Trash2 size={16} />}
                        />
                    </IconButtonArea>
                ),
                size: 120,
            }),
        ],
        [deleteMutation.isPending, handleDelete]
    );

    const table = useReactTable({
        data: customers,
        columns,
        state: { sorting },
        onSortingChange: setSorting,
        getCoreRowModel: getCoreRowModel(),
        getSortedRowModel: getSortedRowModel(),
    });

    return (
        <div className="customer-list-page">
            <PageHeader
                title="Customers"
                subtitle="Manage customer relationships"
                actions={
                    <ButtonLink variant="primary" to="/customers/new">
                        <Plus size={18} />
                        <span>Onboard Customer</span>
                    </ButtonLink>
                }
            />

            <SearchBar
                value={search.term}
                onChange={search.setTerm}
                onSubmit={search.onSubmit}
                placeholder="Search by name, status, or party reference..."
            />

            <DataTable
                table={table}
                isLoading={isLoading}
                error={error}
                onRetry={() => void refetch()}
                subject="customers"
                empty={
                    <EmptyState
                        icon={<UserPlus size={48} />}
                        title="No customers found."
                        description="Onboard a customer to manage their relationships."
                        action={
                            <ButtonLink variant="primary" to="/customers/new">
                                Onboard your first customer
                            </ButtonLink>
                        }
                    />
                }
            />
        </div>
    );
}
