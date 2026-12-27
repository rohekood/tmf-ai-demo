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
import { Plus, Eye, Edit, Trash2, Package } from 'lucide-react';
import { EmptyState } from '../../components/state/EmptyState';
import { useSpecifications, useDeleteSpecification } from './api';
import type { ProductSpecification } from './types';
import './SpecificationListPage.css';
import { IconButton } from '../../design-system/components/common/IconButton';
import { IconButtonArea } from '../../design-system/components/common/IconButtonArea';
import { StatusBadge } from '../../components/StatusBadge/StatusBadge';
import { SearchBar } from '../../components/list/SearchBar';
import { DataTable } from '../../components/list/DataTable';
import { useListSearch } from '../../hooks/useListSearch';
import { rowName } from '../rowName';
import { ButtonLink } from '../../components/button/Button';

const columnHelper = createColumnHelper<ProductSpecification>();

const searchText = (item: ProductSpecification) => [item.name, item.productNumber];

export default function SpecificationListPage() {
    const [sorting, setSorting] = useState<SortingState>([]);

    const { data: specifications = [], isLoading, error, refetch } = useSpecifications();
    const deleteMutation = useDeleteSpecification();
    const confirmAction = useConfirm();
    const search = useListSearch({ items: specifications, getSearchText: searchText });

    const handleDelete = useCallback(async (id: string, name: string) => {
        const confirmed = await confirmAction({
            title: 'Delete specification',
            message: `Are you sure you want to delete specification "${name}"?`,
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
                        {info.row.original.isBundle && (
                            <span className="bundle-badge">Bundle</span>
                        )}
                    </div>
                ),
            }),
            columnHelper.accessor('productNumber', {
                header: 'Product Number',
                cell: (info) => <span className="spec-number">{info.getValue()}</span>,
                size: 150,
            }),
            columnHelper.accessor('lifecycleStatus', {
                header: 'Status',
                cell: (info) => (
                    <StatusBadge status={info.getValue()} />
                ),
                size: 120,
            }),
            columnHelper.accessor((row) => Object.keys(row.characteristics || {}).length, {
                id: 'characteristics',
                header: 'Characteristics',
                cell: (info) => (
                    <span className="count-text">{info.getValue()} items</span>
                ),
                size: 130,
            }),
            columnHelper.display({
                id: 'actions',
                header: '',
                cell: (info) => (
                    <IconButtonArea alignment="end">
                        <IconButton
                            to={`/catalog/specifications/${info.row.original.id}`}
                            icon={<Eye size={16} />}
                            title="View"
                            aria-label={`View ${rowName(info.row.original.name, 'specification', info.row.original.id)}`}
                        />
                        <IconButton
                            to={`/catalog/specifications/${info.row.original.id}/edit`}
                            icon={<Edit size={16} />}
                            title="Edit"
                            aria-label={`Edit ${rowName(info.row.original.name, 'specification', info.row.original.id)}`}
                        />
                        <IconButton
                            variant="danger"
                            title="Delete"
                            aria-label={`Delete ${rowName(info.row.original.name, 'specification', info.row.original.id)}`}
                            onClick={() => handleDelete(info.row.original.id, rowName(info.row.original.name, 'specification', info.row.original.id))}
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
                title="Product Specifications"
                subtitle="Define the technical blueprints for your products"
                actions={
                    <ButtonLink variant="primary" to="/catalog/specifications/new">
                        <Plus size={18} />
                        <span>New Specification</span>
                    </ButtonLink>
                }
            />

            <SearchBar value={search.term} onChange={search.setTerm} placeholder="Search by name or product number..." />

            <DataTable
                table={table}
                isLoading={isLoading}
                error={error}
                onRetry={() => void refetch()}
                subject="specifications"
                empty={
                    <EmptyState
                        icon={<Package size={48} />}
                        title={search.term ? 'No specifications match your search.' : 'No product specifications found.'}
                        action={
                            !search.term ? (
                                <ButtonLink variant="primary" to="/catalog/specifications/new">
                                    Create your first specification
                                </ButtonLink>
                            ) : undefined
                }
            />
                }
            />
        </div>
    );
}
