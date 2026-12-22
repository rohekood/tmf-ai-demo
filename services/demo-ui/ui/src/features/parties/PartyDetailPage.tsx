import { useConfirm } from '../../components/dialogs/Confirm';
import { useParams, useNavigate } from 'react-router-dom';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { Edit, Trash2, Mail, Phone, MapPin, CreditCard, Users } from 'lucide-react';
import { useParty, useDeleteParty } from './api';
import { useDeletionPolling } from './useDeletionPolling';
import { getPartyDisplayName, isIndividual } from './types';
import { useNotification } from '../../design-system/components/common/Toast';
import { ExternalReferencesSection } from './components/ExternalReferencesSection';
import { TaxExemptionsSection } from './components/TaxExemptionsSection';
import { AttachmentsSection } from './components/AttachmentsSection';
import { formatDate } from '../../lib/date';
import { saveErrorMessage } from '../../lib/saveError';
import './PartyDetailPage.css';
import { StatusBadge } from '../../components/StatusBadge/StatusBadge';
import { LoadingState } from '../../components/state/LoadingState';
import { ErrorState } from '../../components/state/ErrorState';
import { Button, ButtonLink } from '../../components/button/Button';

export default function PartyDetailPage() {
    const { id } = useParams<{ id: string }>();
    const navigate = useNavigate();
    const { data: party, isLoading, error } = useParty(id);
    const deleteMutation = useDeleteParty();
    const { showToast } = useNotification();
    const confirmAction = useConfirm();
    const { start: startDeletionPolling, isPolling } = useDeletionPolling({
        maxAttempts: 16,
        // Let the saga start processing before the first check.
        initialDelayMs: 500,
        onSettled: (outcome) => {
            // Stay on the page when the deletion failed or its status could not be checked.
            if (outcome.kind !== 'active' && outcome.kind !== 'error') navigate('/parties');
        },
    });

    const handleDelete = async () => {
        if (party && await confirmAction({
            title: 'Delete party',
            message: `Are you sure you want to delete "${getPartyDisplayName(party)}"?`,
            confirmLabel: 'Delete',
            tone: 'danger',
        })) {
            deleteMutation.mutate(party.id, {
                onSuccess: () => {
                    showToast('Deletion initiated...', 'info');
                    startDeletionPolling(party.id);
                },
                onError: (err: unknown) => {
                    const status = (err as { response?: { status?: number } }).response?.status;
                    const fallback = status === 409
                        ? 'Cannot delete: party has linked customers.'
                        : `Failed to delete: ${(err as Error).message}`;
                    showToast(saveErrorMessage(err, fallback), 'error');
                },
            });
        }
    };

    if (isLoading) {
        return (
            <div className="party-detail-page">
                <LoadingState subject="party details" />
            </div>
        );
    }

    if (error || !party) {
        return (
            <div className="party-detail-page">
                <ErrorState subject="party" error={error}>
                    <ButtonLink variant="secondary" to="/parties">
                        Back to Parties
                    </ButtonLink>
                </ErrorState>
            </div>
        );
    }

    return (
        <div className="party-detail-page">
            <PageHeader
                title={getPartyDisplayName(party)}
                badges={
                    <>
                        <StatusBadge status={party['@type']} />
                        <StatusBadge status={party.status} />
                    </>
                }
                backTo={{ to: '/parties', label: 'Back to Parties' }}
                actions={
                    <>
                        <ButtonLink variant="secondary" to={`/parties/${id}/edit`}>
                            <Edit size={18} />
                            <span>Edit</span>
                        </ButtonLink>
                        <Button
                            variant="danger"
                            onClick={handleDelete}
                            disabled={deleteMutation.isPending || (id !== undefined && isPolling(id))}
                        >
                            <Trash2 size={18} />
                            <span>Delete</span>
                        </Button>
                    </>
                }
            />

            <div className="detail-grid">
                {/* Basic Info Card */}
                <div className="card detail-card">
                    <h3>Basic Information</h3>
                    <dl className="detail-list">
                        <div className="detail-item">
                            <dt>ID</dt>
                            <dd className="mono">{party.id}</dd>
                        </div>
                        <div className="detail-item">
                            <dt>Type</dt>
                            <dd>{party['@type']}</dd>
                        </div>
                        {isIndividual(party) ? (
                            <>
                                <div className="detail-item">
                                    <dt>Given Name</dt>
                                    <dd>{party.givenName}</dd>
                                </div>
                                <div className="detail-item">
                                    <dt>Family Name</dt>
                                    <dd>{party.familyName}</dd>
                                </div>
                                {party.birthDate && (
                                    <div className="detail-item">
                                        <dt>Birth Date</dt>
                                        <dd>{formatDate(party.birthDate)}</dd>
                                    </div>
                                )}
                                {party.gender && (
                                    <div className="detail-item">
                                        <dt>Gender</dt>
                                        <dd>{party.gender}</dd>
                                    </div>
                                )}
                            </>
                        ) : (
                            <>
                                <div className="detail-item">
                                    <dt>Trading Name</dt>
                                    <dd>{party.tradingName}</dd>
                                </div>
                                <div className="detail-item">
                                    <dt>Legal Entity</dt>
                                    <dd>{party.isLegalEntity ? 'Yes' : 'No'}</dd>
                                </div>
                                {party.organizationType && (
                                    <div className="detail-item">
                                        <dt>Organization Type</dt>
                                        <dd>{party.organizationType}</dd>
                                    </div>
                                )}
                            </>
                        )}
                    </dl>
                </div>

                {/* Contact Mediums Card */}
                <div className="card detail-card">
                    <h3>
                        <span>Contact Mediums</span>
                        <span className="count-badge">{party.contactMediums?.length || 0}</span>
                    </h3>
                    {party.contactMediums && party.contactMediums.length > 0 ? (
                        <ul className="contact-list">
                            {party.contactMediums.map((contact) => (
                                <li key={contact.id} className="contact-item">
                                    <div className="contact-icon">
                                        {contact.mediumType === 'email' && <Mail size={18} />}
                                        {contact.mediumType === 'phone' && <Phone size={18} />}
                                        {contact.mediumType === 'postal' && <MapPin size={18} />}
                                    </div>
                                    <div className="contact-content">
                                        <span className="contact-type">{contact.mediumType}</span>
                                        {contact.value && <span className="contact-value">{contact.value}</span>}
                                        {contact.mediumType === 'postal' && (
                                            <span className="contact-address">
                                                {[contact.street1, contact.city, contact.country].filter(Boolean).join(', ')}
                                            </span>
                                        )}
                                    </div>
                                    {contact.preferred && <span className="preferred-badge">Preferred</span>}
                                </li>
                            ))}
                        </ul>
                    ) : (
                        <p className="empty-text">No contact mediums</p>
                    )}
                </div>

                {/* Identifications Card */}
                <div className="card detail-card">
                    <h3>
                        <span>Identifications</span>
                        <span className="count-badge">{party.identifications?.length || 0}</span>
                    </h3>
                    {party.identifications && party.identifications.length > 0 ? (
                        <ul className="id-list">
                            {party.identifications.map((ident) => (
                                <li key={ident.id} className="id-item">
                                    <CreditCard size={18} className="id-icon" />
                                    <div className="id-content">
                                        <span className="id-type">{ident.identificationType}</span>
                                        <span className="id-value">{ident.identificationId}</span>
                                        {ident.issuingAuthority && (
                                            <span className="id-issuer">Issued by: {ident.issuingAuthority}</span>
                                        )}
                                    </div>
                                </li>
                            ))}
                        </ul>
                    ) : (
                        <p className="empty-text">No identifications</p>
                    )}
                </div>

                {/* Related Parties Card */}
                <div className="card detail-card">
                    <h3>
                        <span>Related Parties</span>
                        <span className="count-badge">{party.relatedParties?.length || 0}</span>
                    </h3>
                    {party.relatedParties && party.relatedParties.length > 0 ? (
                        <ul className="related-list">
                            {party.relatedParties.map((related) => (
                                <li key={related.id} className="related-item">
                                    <Users size={18} className="related-icon" />
                                    <div className="related-content">
                                        <span className="related-name">{related.relatedPartyName || related.relatedPartyId}</span>
                                        <span className="related-role">
                                            {related.role}
                                            {related.permissions && related.permissions.length > 0 && (
                                                <span className="related-permissions"> • {related.permissions.join(', ')}</span>
                                            )}
                                        </span>
                                    </div>
                                    <ButtonLink variant="link" to={`/parties/${related.relatedPartyId}`}>
                                        View
                                    </ButtonLink>
                                </li>
                            ))}
                        </ul>
                    ) : (
                        <p className="empty-text">No related parties</p>
                    )}
                </div>

                {/* New Sections */}
                <ExternalReferencesSection references={party.externalReferences} />
                <TaxExemptionsSection exemptions={party.taxExemptions} />
                <AttachmentsSection attachments={party.attachments} />
            </div>
        </div>
    );
}
