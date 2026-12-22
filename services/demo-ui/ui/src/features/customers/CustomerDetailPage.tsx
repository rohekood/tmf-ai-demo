
import { useState } from 'react';
import { useConfirm } from '../../components/dialogs/Confirm';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { useParams, Link, useNavigate } from 'react-router-dom';
import { Edit, Trash2, CreditCard, Shield, ExternalLink, MessageSquarePlus } from 'lucide-react';
import LogInteractionModal from './components/LogInteractionModal';
import RelatedPartiesList from './components/RelatedPartiesList';
import PaymentMethodsList from './components/PaymentMethodsList';
import MarketSegmentsList from './components/MarketSegmentsList';

import InteractionsList from './components/InteractionsList';
import { useCustomer, useDeleteCustomer } from './api';
import '../parties/PartyDetailPage.css';
import './CustomerDetailPage.css';
import { StatusBadge } from '../../components/StatusBadge/StatusBadge';
import { LoadingState } from '../../components/state/LoadingState';
import { ErrorState } from '../../components/state/ErrorState';
import { Button, ButtonLink } from '../../components/button/Button';
import { DetailSection } from '../../components/DetailSection/DetailSection';

export default function CustomerDetailPage() {
    const { id } = useParams<{ id: string }>();
    const navigate = useNavigate();
    const { data: customer, isLoading, error } = useCustomer(id);
    const deleteMutation = useDeleteCustomer();
    const [showLogInteraction, setShowLogInteraction] = useState(false);
    const confirmAction = useConfirm();

    if (isLoading) {
        return (
            <div className="customer-detail-page">
                <LoadingState subject="customer details" />
            </div>
        );
    }

    if (error || !customer) {
        return (
            <div className="customer-detail-page">
                <ErrorState subject="customer" error={error}>
                    <ButtonLink variant="secondary" to="/customers">
                        Back to Customers
                    </ButtonLink>
                </ErrorState>
            </div>
        );
    }

    const handleDelete = async () => {
        const confirmed = await confirmAction({
            title: 'Delete customer',
            message: `Are you sure you want to delete customer "${customer.name}"?`,
            confirmLabel: 'Delete',
            tone: 'danger',
        });
        if (confirmed) {
            deleteMutation.mutate(customer.id, {
                onSuccess: () => navigate('/customers'),
            });
        }
    };

    const creditProfile = customer.creditProfiles?.[0];
    const accounts = customer.accounts ?? [];
    const privacyConsents = customer.privacyConsents ?? [];

    return (
        <div className="customer-detail-page">
            <PageHeader
                title={customer.name}
                subtitle={
                    <Link to={`/parties/${customer.partyId}`} className="party-ref">
                        Party: {customer.partyName || customer.partyId.slice(0, 8)}
                        <ExternalLink size={14} />
                    </Link>
                }
                badges={<StatusBadge status={customer.status} />}
                backTo={{ to: '/customers', label: 'Back to Customers' }}
                actions={
                    <>
                        <ButtonLink variant="secondary" to={`/customers/${id}/edit`} >
                            <Edit size={18} />
                            <span>Edit</span>
                        </ButtonLink>
                        <Button
                            variant="danger"
                            onClick={handleDelete}
                            disabled={deleteMutation.isPending}
                        >
                            <Trash2 size={18} />
                            <span>Delete</span>
                        </Button>
                    </>
                }
            />

            <div className="detail-grid">
                {/* Basic Info */}
                <DetailSection title="Basic Information">
                    <dl className="detail-list">
                        <div className="detail-item">
                            <dt>Customer ID</dt>
                            <dd className="mono">{customer.id}</dd>
                        </div>
                        <div className="detail-item">
                            <dt>Name</dt>
                            <dd>{customer.name}</dd>
                        </div>
                        <div className="detail-item">
                            <dt>Status</dt>
                            <dd>
                                <StatusBadge status={customer.status} />
                            </dd>
                        </div>
                        <div className="detail-item">
                            <dt>Party Reference</dt>
                            <dd>
                                <Link to={`/parties/${customer.partyId}`} className="party-link">
                                    {customer.partyId}
                                    <ExternalLink size={12} />
                                </Link>
                            </dd>
                        </div>
                    </dl>
                </DetailSection>

                {/* Credit Profile */}
                <DetailSection
                    title="Credit Profile"
                    icon={<CreditCard size={18} aria-hidden="true" />}
                    isEmpty={!creditProfile}
                    emptyText="No credit profile"
                >
                    <dl className="detail-list">
                        <div className="detail-item">
                            <dt>Credit Score</dt>
                            <dd className="score-value">{creditProfile?.creditScore}</dd>
                        </div>
                        <div className="detail-item">
                            <dt>Risk Score</dt>
                            <dd className="score-value">{creditProfile?.creditRiskScore}</dd>
                        </div>
                    </dl>
                </DetailSection>

                {/* Customer Accounts */}
                <DetailSection title="Customer Accounts" count={accounts.length} emptyText="No customer accounts">
                    <ul className="account-list">
                        {accounts.map((account) => (
                            <li key={account.id} className="account-item">
                                <div className="account-content">
                                    <span className="account-name">{account.name}</span>
                                    <span className="account-type">{account.accountType}</span>
                                </div>
                                <StatusBadge status={account.accountStatus} />
                            </li>
                        ))}
                    </ul>
                </DetailSection>

                {/* Privacy Consents */}
                <DetailSection title="Privacy Consents" icon={<Shield size={18} aria-hidden="true" />} count={privacyConsents.length} emptyText="No privacy consents">
                    <ul className="consent-list">
                        {privacyConsents.map((consent) => (
                            <li key={consent.id} className="consent-item">
                                <div className="consent-content">
                                    <span className="consent-type">{consent.consentType}</span>
                                </div>
                                <span className={`consent-status consent-status--${consent.status}`}>
                                    {consent.status}
                                </span>
                            </li>
                        ))}
                    </ul>
                </DetailSection>



                {/* Related Parties */}
                <DetailSection title="Related Parties">
                    <RelatedPartiesList items={customer.relatedParties || []} />
                </DetailSection>

                {/* Payment Methods */}
                <DetailSection title="Payment Methods">
                    <PaymentMethodsList items={customer.paymentMethods || []} />
                </DetailSection>

                {/* Market Segments */}
                <DetailSection title="Market Segments">
                    <MarketSegmentsList items={customer.marketSegments || []} />
                </DetailSection>



                {/* Interactions */}
                <DetailSection
                    title="Interactions"
                    actions={
                        <Button variant="secondary" size="sm" onClick={() => setShowLogInteraction(true)}>
                            <MessageSquarePlus size={16} aria-hidden="true" />
                            <span>Log Interaction</span>
                        </Button>
                    }
                >
                    <InteractionsList items={customer.customerInteractions || []} />
                </DetailSection>
            </div>

            {
                showLogInteraction && (
                    <LogInteractionModal
                        customerId={customer.id}
                        onClose={() => setShowLogInteraction(false)}
                    />
                )
            }
        </div >
    );
}
