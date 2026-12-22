import { useParams } from 'react-router-dom';
import { Edit, Tag, Clock, CheckCircle, XCircle, AlertCircle } from 'lucide-react';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { useSpecification } from './api';
import { formatDate, formatDateTime } from '../../lib/format';
import './SpecificationListPage.css';
import './CatalogDetail.css';
import { StatusBadge } from '../../components/StatusBadge/StatusBadge';
import { LoadingState } from '../../components/state/LoadingState';
import { ErrorState } from '../../components/state/ErrorState';
import { ButtonLink } from '../../components/button/Button';
import { DetailSection } from '../../components/DetailSection/DetailSection';

export default function SpecificationDetailPage() {
    const { id } = useParams<{ id: string }>();
    const { data: spec, isLoading, error } = useSpecification(id);

    if (isLoading) {
        return (
            <div className="specification-detail-page">
                <LoadingState subject="specification" />
            </div>
        );
    }

    if (error || !spec) {
        return (
            <div className="specification-detail-page">
                <ErrorState subject="specification" error={error}>
                    <ButtonLink variant="primary" to="/catalog/specifications">
                        Back to Specifications
                    </ButtonLink>
                </ErrorState>
            </div>
        );
    }

    const getStatusIcon = (status: string) => {
        switch (status) {
            case 'Active': return <CheckCircle size={16} className="text-success" />;
            case 'Retired': return <XCircle size={16} className="text-danger" />;
            case 'Draft': return <Clock size={16} className="text-muted" />;
            default: return <AlertCircle size={16} />;
        }
    };

    const characteristicEntries = Object.entries(spec.characteristics || {});

    return (
        <div className="specification-detail-page">
            <PageHeader
                title={spec.name}
                subtitle={spec.productNumber}
                badges={spec.isBundle && <StatusBadge status="Bundle" tone="info" />}
                backTo={{ to: '/catalog/specifications', label: 'Back to Specifications' }}
                actions={
                    <ButtonLink variant="secondary" to={`/catalog/specifications/${id}/edit`}>
                        <Edit size={18} />
                        <span>Edit Specification</span>
                    </ButtonLink>
                }
            />

            <div className="detail-grid mt-4">
                <div className="main-content">
                    <DetailSection title="Overview">
                        <div className="overview-content">
                            <p className="description-text">
                                {spec.description || <span className="text-muted">No description provided.</span>}
                            </p>
                            <div className="metadata-grid mt-4">
                                <div className="metadata-item">
                                    <span className="label">Lifecycle Status</span>
                                    <div className="value-with-icon">
                                        {getStatusIcon(spec.lifecycleStatus)}
                                        <StatusBadge status={spec.lifecycleStatus} />
                                    </div>
                                </div>
                                <div className="metadata-item">
                                    <span className="label">Last Updated</span>
                                    <span className="value">{formatDateTime(spec.lastUpdate)}</span>
                                </div>
                                {spec.validFor && (
                                    <div className="metadata-item">
                                        <span className="label">Validity Period</span>
                                        <span className="value">
                                            {formatDate(spec.validFor.startDateTime, 'Start')}
                                            {' - '}
                                            {formatDate(spec.validFor.endDateTime, 'End')}
                                        </span>
                                    </div>
                                )}
                            </div>
                        </div>
                    </DetailSection>

                    <DetailSection title="Characteristics" count={characteristicEntries.length} countLabel="Items" emptyText="No characteristics defined for this specification." className="mt-4">
                        <div className="characteristics-list">
                            {characteristicEntries.map(([name, char]) => (
                                <div key={name} className="char-item card">
                                    <div className="char-header">
                                        <div className="char-title">
                                            <Tag size={16} />
                                            <strong>{char.name}</strong>
                                            <span className="char-type-badge">{char.valueType}</span>
                                        </div>
                                        {char.configurable && <span className="badge badge-info-outline">Configurable</span>}
                                    </div>
                                    {char.description && (
                                        <p className="char-desc text-muted mt-2">{char.description}</p>
                                    )}
                                    {char.validValues && char.validValues.length > 0 && (
                                        <div className="char-values mt-2">
                                            <span className="label">Valid Values:</span>
                                            <div className="values-cloud">
                                                {char.validValues.map(v => <span key={v} className="value-tag">{v}</span>)}
                                            </div>
                                        </div>
                                    )}
                                </div>
                            ))}
                        </div>
                    </DetailSection>
                </div>

                <div className="sidebar-content">
                    <DetailSection title="Quick Stats">
                        <div className="stats-list">
                            <div className="stat-item">
                                <span className="stat-label">Product SKU</span>
                                <span className="stat-value">{spec.productNumber}</span>
                            </div>
                            <div className="stat-item">
                                <span className="stat-label">Bundle</span>
                                <span className="stat-value">{spec.isBundle ? 'Yes' : 'No'}</span>
                            </div>
                        </div>
                    </DetailSection>
                </div>
            </div>
        </div>
    );
}
