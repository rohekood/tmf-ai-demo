import { useState, useMemo, useCallback } from 'react';
import { useConfirm } from '../../components/dialogs/Confirm';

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
import { useDeletionPolling } from './useDeletionPolling';
import { type PartyUnion, getPartyDisplayName, isIndividual } from './types';
import { useNotification } from '../../design-system/components/common/Toast';
import { IconButton } from '../../design-system/components/common/IconButton';
import { IconButtonArea } from '../../design-system/components/common/IconButtonArea';
import { useQueryClient } from '@tanstack/react-query';
import { saveErrorMessage } from '../../lib/saveError';
import { actionErrorMessage, type LoadError } from '../../components/state/variants';
import './PartyListPage.css';
import { StatusBadge } from '../../components/StatusBadge/StatusBadge';
import { SearchBar } from '../../components/list/SearchBar';
import { DataTable } from '../../components/list/DataTable';
import { useListSearch } from '../../hooks/useListSearch';
import { ButtonLink } from '../../components/button/Button';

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

    const { data: parties = [], isLoading, error, refetch } = useParties(
        Object.keys(queryParams).length > 0 ? queryParams : undefined
    );

    const deleteMutation = useDeleteParty();
    const purgeMutation = usePurgeParty();

    const { showToast } = useNotification();
    const { start: startDeletionPolling, deletingId } = useDeletionPolling({
        maxAttempts: 11,
        onOutcome: (outcome) => {
            // A timeout or a failed status check leaves the list as it was.
            if (outcome.kind !== 'timeout' && outcome.kind !== 'error') {
                queryClient.invalidateQueries({ queryKey: ['parties'] });
            }
        },
    });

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
                    startDeletionPolling(id);
                },
                onError: (err: unknown) => {
                    const axiosErr = err as { response?: { status?: number } };
                    if (axiosErr.response?.status === 409) {
                        showToast(saveErrorMessage(err, 'Cannot delete: party has linked customers.'), 'error');
                    } else {
                        showToast(saveErrorMessage(err, actionErrorMessage('delete the party', err as LoadError)), 'error');
                    }
                }
            });
        }
    }, [deleteMutation, showToast, startDeletionPolling, confirmAction]);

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
                    showToast(saveErrorMessage(err, actionErrorMessage('permanently delete the party', err)), 'error');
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
                    <ButtonLink variant="primary" to="/parties/new">
                        <Plus size={18} />
                        <span>Add Party</span>
                    </ButtonLink>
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
                onRetry={() => void refetch()}
                subject="parties"
                empty={
                    <EmptyState
                        icon={<User size={48} />}
                        title="No parties found."
                        description="Create an individual or organization to get started."
                        action={
                            <ButtonLink variant="primary" to="/parties/new">
                                Create your first party
                            </ButtonLink>
                        }
                    />
                }
            />
        </div>
    );
}
