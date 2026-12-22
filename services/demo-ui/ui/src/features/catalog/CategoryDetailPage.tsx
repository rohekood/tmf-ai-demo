import { useParams } from 'react-router-dom';
import { Edit, Clock, CheckCircle, XCircle, AlertCircle, FolderTree } from 'lucide-react';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { useCategory, useCategories } from './api';
import { formatDate, formatDateTime } from '../../lib/date';
import './CatalogDetail.css';
import { StatusBadge } from '../../components/StatusBadge/StatusBadge';
import { LoadingState } from '../../components/state/LoadingState';
import { ErrorState } from '../../components/state/ErrorState';
import { ButtonLink } from '../../components/button/Button';

function getStatusIcon(status: string) {
    switch (status) {
        case 'Active': return <CheckCircle size={16} className="text-success" />;
        case 'Retired': return <XCircle size={16} className="text-danger" />;
        case 'Draft': return <Clock size={16} className="text-muted" />;
        default: return <AlertCircle size={16} />;
    }
}

export default function CategoryDetailPage() {
    const { id } = useParams<{ id: string }>();
    const { data: category, isLoading, error } = useCategory(id);
    const { data: allCategories = [] } = useCategories();

    if (isLoading) {
        return (
            <div className="specification-detail-page">
                <LoadingState subject="category" />
            </div>
        );
    }

    if (error || !category) {
        return (
            <div className="specification-detail-page">
                <ErrorState subject="category" error={error}>
                    <ButtonLink variant="primary" to="/catalog/categories">
                        Back to Categories
                    </ButtonLink>
                </ErrorState>
            </div>
        );
    }

    const parent = category.parentId
        ? allCategories.find(c => c.id === category.parentId)
        : undefined;

    return (
        <div className="specification-detail-page">
            <PageHeader
                title={category.name}
                badges={category.isRoot && <StatusBadge status="Root" tone="info" />}
                backTo={{ to: '/catalog/categories', label: 'Back to Categories' }}
                actions={
                    <ButtonLink variant="secondary" to={`/catalog/categories/${id}/edit`}>
                        <Edit size={18} />
                        <span>Edit Category</span>
                    </ButtonLink>
                }
            />

            <div className="detail-grid mt-4">
                <div className="main-content">
                    <div className="card detail-section">
                        <h3>Overview</h3>
                        <div className="overview-content">
                            <p className="description-text">
                                {category.description || <span className="text-muted">No description provided.</span>}
                            </p>
                            <div className="metadata-grid mt-4">
                                <div className="metadata-item">
                                    <span className="label">Lifecycle Status</span>
                                    <div className="value-with-icon">
                                        {getStatusIcon(category.lifecycleStatus)}
                                        <StatusBadge status={category.lifecycleStatus} />
                                    </div>
                                </div>
                                <div className="metadata-item">
                                    <span className="label">Last Updated</span>
                                    <span className="value">{formatDateTime(category.lastUpdate)}</span>
                                </div>
                                {category.validFor && (
                                    <div className="metadata-item">
                                        <span className="label">Validity Period</span>
                                        <span className="value">
                                            {formatDate(category.validFor.startDateTime, 'Start')}
                                            {' - '}
                                            {formatDate(category.validFor.endDateTime, 'End')}
                                        </span>
                                    </div>
                                )}
                            </div>
                        </div>
                    </div>
                </div>

                <div className="sidebar-content">
                    <div className="card info-card">
                        <h3>Quick Stats</h3>
                        <div className="stats-list">
                            <div className="stat-item">
                                <span className="stat-label">Root Category</span>
                                <span className="stat-value">{category.isRoot ? 'Yes' : 'No'}</span>
                            </div>
                            <div className="stat-item">
                                <span className="stat-label">Status</span>
                                <span className="stat-value">{category.lifecycleStatus}</span>
                            </div>
                        </div>
                    </div>

                    {!category.isRoot && parent && (
                        <div className="card info-card">
                            <h3>Parent Category</h3>
                            <div className="stats-list">
                                <div className="stat-item">
                                    <span className="stat-label">
                                        <FolderTree size={14} /> {parent.name}
                                    </span>
                                </div>
                            </div>
                            <ButtonLink
                                variant="secondary"
                                className="mt-3"
                                to={`/catalog/categories/${parent.id}`}
                            >
                                View Parent
                            </ButtonLink>
                        </div>
                    )}
                </div>
            </div>
        </div>
    );
}
