import { useState, useMemo, useCallback } from 'react';

import { PageHeader } from '../../components/PageHeader/PageHeader';
import {
    createColumnHelper,
    getCoreRowModel,
    getSortedRowModel,
    type SortingState,
} from '@tanstack/react-table';
import { useReactTable } from '../../hooks/useReactTable';
import { useConfirm } from '../../components/dialogs/Confirm';
import { Plus, Eye, Edit, Trash2, ShoppingCart } from 'lucide-react';
import { EmptyState } from '../../components/state/EmptyState';
import { useOfferings, useDeleteOffering } from './api';
import type { ProductOffering } from './types';
import './SpecificationListPage.css'; // Reuse common catalog styles
import { IconButton } from '../../design-system/components/common/IconButton';
import { IconButtonArea } from '../../design-system/components/common/IconButtonArea';
import { StatusBadge } from '../../components/StatusBadge/StatusBadge';
import { SearchBar } from '../../components/list/SearchBar';
import { DataTable } from '../../components/list/DataTable';
import { useListSearch } from '../../hooks/useListSearch';
import { rowName } from '../rowName';
import { ButtonLink } from '../../components/button/Button';

const columnHelper = createColumnHelper<ProductOffering>();

const searchText = (item: ProductOffering) => [item.name, item.description];

export default function OfferingListPage() {
    const [sorting, setSorting] = useState<SortingState>([]);

    const { data: offerings = [], isLoading, error, refetch } = useOfferings();
    const deleteMutation = useDeleteOffering();
    const confirmAction = useConfirm();
    const search = useListSearch({ items: offerings, getSearchText: searchText });

    const handleDelete = useCallback(async (id: string, name: string) => {
        const confirmed = await confirmAction({
            title: 'Delete offering',
            message: `Are you sure you want to delete offering "${name}"?`,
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
                cell: (info) => (
                    <div className="spec-info">
                        <span className="spec-name">{info.getValue()}</span>
                        {info.row.original.isSellable && (
                            <span className="badge badge-success-outline ml-2">Sellable</span>
                        )}
                    </div>
                ),
            }),
            columnHelper.accessor('lifecycleStatus', {
                header: 'Status',
                cell: (info) => (
                    <StatusBadge status={info.getValue()} />
                ),
                size: 120,
            }),
            columnHelper.accessor((row) => row.productOfferingPrice?.length || 0, {
                id: 'prices',
                header: 'Prices',
                cell: (info) => <span className="count-text">{info.getValue()} prices</span>,
                size: 100,
            }),
            columnHelper.display({
                id: 'actions',
                header: '',
                cell: (info) => (
                    <IconButtonArea alignment="end">
                        <IconButton
                            to={`/catalog/offerings/${info.row.original.id}`}
                            icon={<Eye size={16} />}
                            title="View"
                            aria-label={`View ${rowName(info.row.original.name, 'offering', info.row.original.id)}`}
                        />
                        <IconButton
                            to={`/catalog/offerings/${info.row.original.id}/edit`}
                            icon={<Edit size={16} />}
                            title="Edit"
                            aria-label={`Edit ${rowName(info.row.original.name, 'offering', info.row.original.id)}`}
                        />
                        <IconButton
                            variant="danger"
                            title="Delete"
                            aria-label={`Delete ${rowName(info.row.original.name, 'offering', info.row.original.id)}`}
                            onClick={() => handleDelete(info.row.original.id, rowName(info.row.original.name, 'offering', info.row.original.id))}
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
        data: search.filtered,
        columns,
        state: { sorting },
        onSortingChange: setSorting,
        getCoreRowModel: getCoreRowModel(),
        getSortedRowModel: getSortedRowModel(),
    });

    return (
        <div className="specification-list-page">
            <PageHeader
                title="Product Offerings"
                subtitle="Commercial versions of your products available to customers"
                actions={
                    <ButtonLink variant="primary" to="/catalog/offerings/new">
                        <Plus size={18} />
                        <span>New Offering</span>
                    </ButtonLink>
                }
            />

            <SearchBar value={search.term} onChange={search.setTerm} placeholder="Search by name or description..." />

            <DataTable
                table={table}
                isLoading={isLoading}
                error={error}
                onRetry={() => void refetch()}
                subject="offerings"
                empty={
                    <EmptyState
                        icon={<ShoppingCart size={48} />}
                        title={search.term ? 'No offerings match your search.' : 'No product offerings found.'}
                        action={
                            !search.term ? (
                                <ButtonLink variant="primary" to="/catalog/offerings/new">
                                    Create your first offering
                                </ButtonLink>
                            ) : undefined
                }
            />
                }
            />
        </div>
    );
}
