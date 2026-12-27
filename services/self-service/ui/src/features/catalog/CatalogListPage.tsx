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
import { Plus, Eye, Edit, Trash2, Book } from 'lucide-react';
import { EmptyState } from '../../components/state/EmptyState';
import { formatDate } from '../../lib/format';
import { useCatalogs, useCatalogDelete } from './api';
import type { Catalog } from './types';
import './SpecificationListPage.css'; // Reuse common catalog styles
import { IconButton } from '../../design-system/components/common/IconButton';
import { IconButtonArea } from '../../design-system/components/common/IconButtonArea';
import { StatusBadge } from '../../components/StatusBadge/StatusBadge';
import { SearchBar } from '../../components/list/SearchBar';
import { DataTable } from '../../components/list/DataTable';
import { useListSearch } from '../../hooks/useListSearch';
import { rowName } from '../rowName';
import { ButtonLink } from '../../components/button/Button';

const columnHelper = createColumnHelper<Catalog>();

const searchText = (item: Catalog) => [item.name, item.description];

export default function CatalogListPage() {
    const [sorting, setSorting] = useState<SortingState>([]);

    const { data: catalogs = [], isLoading, error, refetch } = useCatalogs();
    const deleteMutation = useCatalogDelete();
    const confirmAction = useConfirm();
    const search = useListSearch({ items: catalogs, getSearchText: searchText });

    const handleDelete = useCallback(async (id: string, name: string) => {
        const confirmed = await confirmAction({
            title: 'Delete catalog',
            message: `Are you sure you want to delete catalog "${name}"?`,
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
                cell: (info) => <span className="spec-name">{info.getValue()}</span>,
            }),
            columnHelper.accessor('lifecycleStatus', {
                header: 'Status',
                cell: (info) => (
                    <StatusBadge status={info.getValue()} />
                ),
                size: 120,
            }),
            columnHelper.accessor('lastUpdate', {
                header: 'Last Updated',
                cell: (info) => <span className="count-text">{formatDate(info.getValue())}</span>,
                size: 150,
            }),
            columnHelper.display({
                id: 'actions',
                header: '',
                cell: (info) => (
                    <IconButtonArea alignment="end">
                        <IconButton
                            to={`/catalog/catalogs/${info.row.original.id}`}
                            icon={<Eye size={16} />}
                            title="View"
                            aria-label={`View ${rowName(info.row.original.name, 'catalog', info.row.original.id)}`}
                        />
                        <IconButton
                            to={`/catalog/catalogs/${info.row.original.id}/edit`}
                            icon={<Edit size={16} />}
                            title="Edit"
                            aria-label={`Edit ${rowName(info.row.original.name, 'catalog', info.row.original.id)}`}
                        />
                        <IconButton
                            variant="danger"
                            title="Delete"
                            aria-label={`Delete ${rowName(info.row.original.name, 'catalog', info.row.original.id)}`}
                            onClick={() => handleDelete(info.row.original.id, rowName(info.row.original.name, 'catalog', info.row.original.id))}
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
                title="Product Catalogs"
                subtitle="Organizational collections of product offerings"
                actions={
                    <ButtonLink variant="primary" to="/catalog/catalogs/new">
                        <Plus size={18} />
                        <span>New Catalog</span>
                    </ButtonLink>
                }
            />

            <SearchBar value={search.term} onChange={search.setTerm} placeholder="Search by name or description..." />

            <DataTable
                table={table}
                isLoading={isLoading}
                error={error}
                onRetry={() => void refetch()}
                subject="catalogs"
                empty={
                    <EmptyState
                        icon={<Book size={48} />}
                        title={search.term ? 'No catalogs match your search.' : 'No product catalogs found.'}
                        action={
                            !search.term ? (
                                <ButtonLink variant="primary" to="/catalog/catalogs/new">
                                    Create your first catalog
                                </ButtonLink>
                            ) : undefined
                }
            />
                }
            />
        </div>
    );
}
