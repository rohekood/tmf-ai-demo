import { useState, useMemo, useCallback } from 'react';
import { useConfirm } from '../../components/dialogs/Confirm';
import { Link } from 'react-router-dom';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import {
    createColumnHelper,
    getCoreRowModel,
    getFilteredRowModel,
    getSortedRowModel,
    type SortingState,
} from '@tanstack/react-table';
import { useReactTable } from '../../hooks/useReactTable';
import { Plus, User, Building2, Eye, Edit, Trash2, Loader2 } from 'lucide-react';
import { EmptyState } from '../../components/state/EmptyState';
import { useParties, useDeleteParty, usePurgeParty } from './api';
import { type PartyUnion, getPartyDisplayName, isIndividual } from './types';
import { useNotification } from '../../design-system/components/common/Toast';
import { IconButton } from '../../design-system/components/common/IconButton';
import { IconButtonArea } from '../../design-system/components/common/IconButtonArea';
import { useQueryClient } from '@tanstack/react-query';
import { saveErrorMessage } from '../../lib/saveError';
import './PartyListPage.css';
import { StatusBadge } from '../../components/StatusBadge/StatusBadge';
import { SearchBar } from '../../components/list/SearchBar';
import { DataTable } from '../../components/list/DataTable';
import { useListSearch } from '../../hooks/useListSearch';

const columnHelper = createColumnHelper<PartyUnion>();

export default function PartyListPage() {
    const search = useListSearch({ urlParam: 'q' });
    const [sorting, setSorting] = useState<SortingState>([]);
    const [showDeleted, setShowDeleted] = useState(false);
    const queryClient = useQueryClient();
    const confirmAction = useConfirm();

    const queryParams = {
        ...(search.query ? { search: search.query } : {}),
        ...(!showDeleted ? { status: 'Active' } : {}),
    };

    const { data: parties = [], isLoading, error } = useParties(
        Object.keys(queryParams).length > 0 ? queryParams : undefined
    );

    const deleteMutation = useDeleteParty();
    const purgeMutation = usePurgeParty();

    const { showToast } = useNotification();
    const [deletingId, setDeletingId] = useState<string | null>(null);

    const checkDeletionStatus = useCallback(async function checkDeletionStatus(id: string, attempts = 0) {
        if (attempts > 10) {
            setDeletingId(null);
            showToast('Deletion operation timed out. Please check status manually.', 'info');
            return;
        }

        try {
            // Fetch fresh party data via apiClient (has correct BFF URL)
            const { apiClient } = await import('../../api/client');
            const response = await apiClient.get(`/api/parties/${id}`);
            const party = response.data;

            if (party.status === 'Deleted') {
                setDeletingId(null);
                showToast('Party deleted successfully', 'success');
                queryClient.invalidateQueries({ queryKey: ['parties'] });
            } else if (party.status === 'Active') {
                setDeletingId(null);
                showToast('Deletion failed: Party has active linked customers.', 'error');
                queryClient.invalidateQueries({ queryKey: ['parties'] });
            } else if (party.status === 'DeletionPending') {
                setTimeout(() => checkDeletionStatus(id, attempts + 1), 1000);
            } else {
                setDeletingId(null);
                showToast(`Deletion ended with status: ${party.status}`, 'info');
                queryClient.invalidateQueries({ queryKey: ['parties'] });
            }

        } catch (err: unknown) {
            // 404 means party was deleted
            if (err && typeof err === 'object' && 'response' in err) {
                const axiosErr = err as { response?: { status?: number } };
                if (axiosErr.response?.status === 404) {
                    setDeletingId(null);
                    showToast('Party deleted successfully', 'success');
                    queryClient.invalidateQueries({ queryKey: ['parties'] });
                    return;
                }
            }
            console.error("Error checking status", err);
            setDeletingId(null);
            showToast('Error checking deletion status', 'error');
        }
    }, [showToast, queryClient]);

    const handleDelete = useCallback(async (id: string, name: string) => {
        const confirmed = await confirmAction({
            title: 'Delete party',
            message: `Are you sure you want to delete "${name}"?`,
            confirmLabel: 'Delete',
            tone: 'danger',
        });
        if (confirmed) {
            deleteMutation.mutate(id, {
                onSuccess: () => {
                    showToast('Deletion initiated...', 'info');
                    setDeletingId(id);
                    checkDeletionStatus(id);
                },
                onError: (err: unknown) => {
                    const axiosErr = err as { response?: { status?: number } };
                    if (axiosErr.response?.status === 409) {
                        showToast(saveErrorMessage(err, 'Cannot delete: party has linked customers.'), 'error');
                    } else {
                        showToast(`Failed to initiate deletion: ${(err as Error).message}`, 'error');
                    }
                }
            });
        }
    }, [deleteMutation, showToast, checkDeletionStatus, confirmAction]);

    const handlePurge = useCallback(async (id: string, name: string) => {
        const confirmed = await confirmAction({
            title: 'Permanently delete party',
            message: `Permanently delete "${name}"? This cannot be undone.`,
            confirmLabel: 'Delete permanently',
            tone: 'danger',
        });
        if (confirmed) {
            purgeMutation.mutate(id, {
                onSuccess: () => {
                    showToast('Party permanently deleted', 'success');
                    queryClient.invalidateQueries({ queryKey: ['parties'] });
                },
                onError: (err) => {
                    showToast(`Failed to permanently delete: ${err.message}`, 'error');
                }
            });
        }
    }, [purgeMutation, showToast, queryClient, confirmAction]);

    const columns = useMemo(
        () => [
            columnHelper.accessor((row) => row['@type'], {
                id: 'type',
                header: 'Type',
                cell: (info) => {
                    const value = info.getValue();
                    return (
                        <StatusBadge status={value || 'unknown'}>
                            {value === 'Individual' ? <User size={14} /> : <Building2 size={14} />}
                            {value}
                        </StatusBadge>
                    );
                },
                size: 140,
            }),
            columnHelper.accessor((row) => getPartyDisplayName(row), {
                id: 'name',
                header: 'Name',
                cell: (info) => <span className="party-name">{info.getValue()}</span>,
            }),
            columnHelper.accessor('status', {
                header: 'Status',
                cell: (info) => (
                    <StatusBadge status={info.getValue()} />
                ),
                size: 100,
            }),
            columnHelper.accessor((row) => (isIndividual(row) ? row.givenName : row.tradingName), {
                id: 'identifier',
                header: 'Identifier',
                cell: (info) => {
                    const party = info.row.original;
                    const identifications = party.identifications || [];
                    if (identifications.length > 0) {
                        return (
                            <span className="identifier-text">
                                {identifications[0].identificationType}: {identifications[0].identificationId}
                            </span>
                        );
                    }
                    return <span className="text-muted">No ID</span>;
                },
                size: 180,
            }),
            columnHelper.display({
                id: 'actions',
                header: '',
                cell: (info) => {
                    const party = info.row.original;
                    const isDeleted = party.status === 'Deleted';
                    return (
                        <IconButtonArea alignment="end">
                            <IconButton
                                to={`/parties/${party.id}`}
                                icon={<Eye size={16} />}
                                title="View"
                                aria-label={`View ${getPartyDisplayName(party)}`}
                            />
                            {!isDeleted && (
                                <IconButton
                                    to={`/parties/${party.id}/edit`}
                                    icon={<Edit size={16} />}
                                    title="Edit"
                                    aria-label={`Edit ${getPartyDisplayName(party)}`}
                                />
                            )}
                            {isDeleted ? (
                                <IconButton
                                    variant="danger"
                                    title="Permanently Delete"
                                    aria-label={`Permanently Delete ${getPartyDisplayName(party)}`}
                                    onClick={() => handlePurge(party.id, getPartyDisplayName(party))}
                                    disabled={purgeMutation.isPending}
                                    icon={<Trash2 size={16} />}
                                />
                            ) : (
                                <IconButton
                                    variant="danger"
                                    title="Delete"
                                    aria-label={`Delete ${getPartyDisplayName(party)}`}
                                    onClick={() => handleDelete(party.id, getPartyDisplayName(party))}
                                    disabled={deleteMutation.isPending || deletingId === party.id}
                                    icon={deletingId === party.id ? <Loader2 size={16} className="spin" /> : <Trash2 size={16} />}
                                />
                            )}
                        </IconButtonArea>
                    );
                },
                size: 140,
            }),
        ],
        [deleteMutation.isPending, purgeMutation.isPending, handleDelete, handlePurge, deletingId]
    );

    const table = useReactTable({
        data: parties,
        columns,
        state: { sorting },
        onSortingChange: setSorting,
        getCoreRowModel: getCoreRowModel(),
        getSortedRowModel: getSortedRowModel(),
        getFilteredRowModel: getFilteredRowModel(),
    });

    return (
        <div className="party-list-page">
            <PageHeader
                title="Parties"
                subtitle="Manage Individuals and Organizations"
                actions={
                    <Link to="/parties/new" className="btn btn-primary">
                        <Plus size={18} />
                        <span>Add Party</span>
                    </Link>
                }
            />

            <SearchBar
                value={search.term}
                onChange={search.setTerm}
                onSubmit={search.onSubmit}
                placeholder="Search by name, ID, or identification..."
            >
                <label className="show-deleted">
                    <input
                        type="checkbox"
                        checked={showDeleted}
                        onChange={(e) => setShowDeleted(e.target.checked)}
                    />
                    Show deleted
                </label>
            </SearchBar>

            <DataTable
                table={table}
                isLoading={isLoading}
                error={error}
                subject="parties"
                empty={
                    <EmptyState
                        icon={<User size={48} />}
                        title="No parties found."
                        description="Create an individual or organization to get started."
                        action={
                            <Link to="/parties/new" className="btn btn-primary">
                                Create your first party
                            </Link>
                        }
                    />
                }
            />
        </div>
    );
}
