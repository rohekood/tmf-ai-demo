import { useParams } from 'react-router-dom';
import { Edit, Clock, CheckCircle, XCircle, AlertCircle } from 'lucide-react';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { useCatalog } from './api';
import { formatDate, formatDateTime } from '../../lib/format';
import './CatalogDetail.css';
import { StatusBadge } from '../../components/StatusBadge/StatusBadge';
import { LoadingState } from '../../components/state/LoadingState';
import { ErrorState } from '../../components/state/ErrorState';
import { ButtonLink } from '../../components/button/Button';
import { DetailSection } from '../../components/DetailSection/DetailSection';

function getStatusIcon(status: string) {
    switch (status) {
        case 'Active': return <CheckCircle size={16} className="text-success" />;
        case 'Retired': return <XCircle size={16} className="text-danger" />;
        case 'Draft': return <Clock size={16} className="text-muted" />;
        default: return <AlertCircle size={16} />;
    }
}

export default function CatalogDetailPage() {
    const { id } = useParams<{ id: string }>();
    const { data: catalog, isLoading, error } = useCatalog(id);

    if (isLoading) {
        return (
            <div className="specification-detail-page">
                <LoadingState subject="catalog" />
            </div>
        );
    }

    if (error || !catalog) {
        return (
            <div className="specification-detail-page">
                <ErrorState subject="catalog" error={error}>
                    <ButtonLink variant="primary" to="/catalog/catalogs">
                        Back to Catalogs
                    </ButtonLink>
                </ErrorState>
            </div>
        );
    }

    return (
        <div className="specification-detail-page">
            <PageHeader
                title={catalog.name}
                backTo={{ to: '/catalog/catalogs', label: 'Back to Catalogs' }}
                actions={
                    <ButtonLink variant="secondary" to={`/catalog/catalogs/${id}/edit`}>
                        <Edit size={18} />
                        <span>Edit Catalog</span>
                    </ButtonLink>
                }
            />

            <div className="detail-grid mt-4">
                <div className="main-content">
                    <DetailSection title="Overview">
                        <div className="overview-content">
                            <p className="description-text">
                                {catalog.description || <span className="text-muted">No description provided.</span>}
                            </p>
                            <div className="metadata-grid mt-4">
                                <div className="metadata-item">
                                    <span className="label">Lifecycle Status</span>
                                    <div className="value-with-icon">
                                        {getStatusIcon(catalog.lifecycleStatus)}
                                        <StatusBadge status={catalog.lifecycleStatus} />
                                    </div>
                                </div>
                                <div className="metadata-item">
                                    <span className="label">Last Updated</span>
                                    <span className="value">{formatDateTime(catalog.lastUpdate)}</span>
                                </div>
                                {catalog.validFor && (
                                    <div className="metadata-item">
                                        <span className="label">Validity Period</span>
                                        <span className="value">
                                            {formatDate(catalog.validFor.startDateTime, 'Start')}
                                            {' - '}
                                            {formatDate(catalog.validFor.endDateTime, 'End')}
                                        </span>
                                    </div>
                                )}
                            </div>
                        </div>
                    </DetailSection>
                </div>

                <div className="sidebar-content">
                    <DetailSection title="Quick Stats">
                        <div className="stats-list">
                            <div className="stat-item">
                                <span className="stat-label">Status</span>
                                <span className="stat-value">{catalog.lifecycleStatus}</span>
                            </div>
                            <div className="stat-item">
                                <span className="stat-label">Last Updated</span>
                                <span className="stat-value">{formatDate(catalog.lastUpdate)}</span>
                            </div>
                        </div>
                    </DetailSection>
                </div>
            </div>
        </div>
    );
}
