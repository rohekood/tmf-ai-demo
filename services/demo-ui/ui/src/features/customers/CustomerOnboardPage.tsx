import { useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { ErrorState } from '../../components/state/ErrorState';
import { saveErrorMessage } from '../../lib/saveError';
import { useNotification } from '../../design-system/components/common/Toast';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { UserPlus, Loader2 } from 'lucide-react';
import { useOnboardCustomer } from './api';
import PartyPicker from '../parties/components/PartyPicker';
import { getPartyDisplayName } from '../parties/types';
import type { PartyUnion } from '../parties/types';
import type {
    OnboardCustomerPayload,
    PrivacyConsent,
    CreditProfile,
    CustomerAccount,
    RelatedParty,
    PaymentMethod,
    MarketSegment,
} from './types';
import RelatedPartiesForm from './components/RelatedPartiesForm';
import PaymentMethodsForm from './components/PaymentMethodsForm';
import MarketSegmentsForm from './components/MarketSegmentsForm';
import { FormField } from '../../components/form/FormField';
import { Button } from '../../components/button/Button';

export default function CustomerOnboardPage() {
    const navigate = useNavigate();
    const [formError, setFormError] = useState<string | null>(null);
    const onboardMutation = useOnboardCustomer();
    const { showToast } = useNotification();

    const [selectedParty, setSelectedParty] = useState<PartyUnion | null>(null);
    const [customerName, setCustomerName] = useState('');
    const [privacyConsents, setPrivacyConsents] = useState<Omit<PrivacyConsent, 'id'>[]>([]);
    const [creditProfile, setCreditProfile] = useState<Omit<CreditProfile, 'id'> | null>(null);
    const [accounts, setAccounts] = useState<Omit<CustomerAccount, 'id'>[]>([]);
    // New state for TMF629 features
    const [relatedParties, setRelatedParties] = useState<Partial<RelatedParty>[]>([]);
    const [paymentMethods, setPaymentMethods] = useState<Omit<PaymentMethod, 'id'>[]>([]);
    const [marketSegments, setMarketSegments] = useState<Omit<MarketSegment, 'id'>[]>([]);




    const handleSubmit = async (e: React.FormEvent) => {
        e.preventDefault();
        setFormError(null);

        // Defensive, unreachable through the UI: the submit button is disabled until a party and a name are set, and
        // implicit (Enter) submission is blocked. Kept so a future change to the button cannot post an empty payload.
        if (!selectedParty || !customerName) {
            showToast('Please select a party and enter a customer name', 'error');
            return;
        }

        const payload: OnboardCustomerPayload = {
            name: customerName,
            partyId: selectedParty.id,
            privacyConsents: privacyConsents,
            creditProfiles: creditProfile ? [{
                creditRiskScore: creditProfile.creditRiskScore,
                creditScore: creditProfile.creditScore,
                validForStart: creditProfile.validForStart
            }] : [],
            accounts: accounts,
            relatedParties: relatedParties as Omit<RelatedParty, 'id'>[],
            paymentMethods: paymentMethods,
            marketSegments: marketSegments,

        };

        try {
            await onboardMutation.mutateAsync(payload);
            navigate('/customers');
        } catch (err) {
            setFormError(saveErrorMessage(err, 'Failed to onboard customer.'));
        }
    };

    const addPrivacyConsent = () => {
        setPrivacyConsents((prev) => [
            ...prev,
            { consentType: '', status: 'pending' },
        ]);
    };

    const removePrivacyConsent = (index: number) => {
        setPrivacyConsents((prev) => prev.filter((_, i) => i !== index));
    };

    // Credit Profile Handlers
    const toggleCreditProfile = () => {
        if (creditProfile) {
            setCreditProfile(null);
        } else {
            setCreditProfile({ creditRiskScore: 0, creditScore: 0 });
        }
    };

    // Account Handlers
    const addAccount = () => {
        setAccounts(prev => [...prev, { name: '', accountType: '', accountStatus: 'active', billFormat: 'PDF', billingCycle: 'Monthly' }]);
    };
    const removeAccount = (index: number) => {
        setAccounts(prev => prev.filter((_, i) => i !== index));
    };



    return (
        <div className="form-page">
            <PageHeader
                title="Onboard Customer"
                subtitle="Create a new customer linked to an existing party"
                backTo={{ to: '/customers', label: 'Back to Customers' }}
                actions={
                    <Button
                        variant="primary"
                        type="submit"
                        form="onboard-form"
                        disabled={onboardMutation.isPending || !selectedParty || !customerName}
                    >
                        {onboardMutation.isPending ? <Loader2 className="spin" size={18} /> : <UserPlus size={18} />}
                        <span>Onboard Customer</span>
                    </Button>
                }
            />

            {formError && (
                <div style={{ marginBottom: '1rem' }}>
                    <ErrorState message={formError} variant="card" />
                </div>
            )}

            <form id="onboard-form" className="form-container" onSubmit={handleSubmit}>
                {/* Party Selection */}
                <div className="card form-section">
                    <h3>Select Party</h3>
                    <p className="section-description">
                        Search and select an existing Individual or Organization to link to this customer.
                    </p>

                    <PartyPicker
                        value={selectedParty}
                        onChange={(party) => {
                            setSelectedParty(party);
                            // Prefill name if empty or if needed (here we force prefill on selection)
                            if (party && !customerName) {
                                setCustomerName(getPartyDisplayName(party));
                            }
                        }}
                        placeholder="Search for a party to link..."
                    />
                </div>

                {/* Customer Details */}
                <div className="card form-section">
                    <h3>Customer Details</h3>
                    <FormField label="Customer Name" htmlFor="customerName">
                        <input
                            id="customerName"
                            type="text"
                            value={customerName}
                            onChange={(e) => setCustomerName(e.target.value)}
                            placeholder="e.g. John Doe or Acme Corp"
                            required
                        />
                    </FormField>
                </div>

                {/* Privacy Consents */}
                <div className="card form-section">
                    <div className="section-header">
                        <h3>Privacy Consents</h3>
                        <Button variant="secondary" size="sm" onClick={addPrivacyConsent}>
                            Add Consent
                        </Button>
                    </div>
                    {privacyConsents.length > 0 ? (
                        <div className="items-list">
                            {privacyConsents.map((consent, index) => (
                                <div key={index} className="item-row">
                                    <div className="form-field">
                                        <input
                                            type="text"
                                            value={consent.consentType}
                                            onChange={(e) => {
                                                const updated = [...privacyConsents];
                                                updated[index].consentType = e.target.value;
                                                setPrivacyConsents(updated);
                                            }}
                                            placeholder="Consent Type"
                                            aria-label={`Consent type ${index + 1}`}
                                        />
                                    </div>
                                    <Button
                                        variant="icon-danger"
                                        onClick={() => removePrivacyConsent(index)}
                                        aria-label={`Remove privacy consent ${index + 1}`}
                                    >
                                        <span aria-hidden="true">&times;</span>
                                    </Button>
                                </div>
                            ))}
                        </div>
                    ) : (
                        <p className="empty-text">No privacy consents added</p>
                    )}
                </div>

                {/* Credit Profile */}
                <div className="card form-section">
                    <div className="section-header">
                        <h3>Credit Profile</h3>
                        <div className="form-check">
                            <input
                                type="checkbox"
                                id="hasCreditProfile"
                                checked={!!creditProfile}
                                onChange={toggleCreditProfile}
                            />
                            <label htmlFor="hasCreditProfile">Add Credit Profile</label>
                        </div>
                    </div>

                    {creditProfile && (
                        <div className="form-grid">
                            <FormField label="Credit Score" htmlFor="creditScore">
                                <input
                                    id="creditScore"
                                    type="number"
                                    value={creditProfile.creditScore || ''}
                                    onChange={(e) => setCreditProfile({ ...creditProfile, creditScore: parseInt(e.target.value) || 0 })}
                                />
                            </FormField>
                            <FormField label="Risk Score" htmlFor="riskScore">
                                <input
                                    id="riskScore"
                                    type="number"
                                    value={creditProfile.creditRiskScore || ''}
                                    onChange={(e) => setCreditProfile({ ...creditProfile, creditRiskScore: parseInt(e.target.value) || 0 })}
                                />
                            </FormField>
                        </div>
                    )}
                </div>

                {/* Customer Accounts */}
                <div className="card form-section">
                    <div className="section-header">
                        <h3>Customer Accounts</h3>
                        <Button variant="secondary" size="sm" onClick={addAccount}>
                            Add Account
                        </Button>
                    </div>
                    {accounts.length > 0 ? (
                        <div className="items-list">
                            {accounts.map((account, index) => (
                                <div key={index} className="item-row">
                                    <div className="form-field">
                                        <input
                                            type="text"
                                            value={account.name}
                                            onChange={(e) => {
                                                const updated = [...accounts];
                                                updated[index].name = e.target.value;
                                                setAccounts(updated);
                                            }}
                                            placeholder="Account Name"
                                            aria-label={`Account name ${index + 1}`}
                                        />
                                    </div>
                                    <div className="form-field">
                                        <input
                                            type="text"
                                            value={account.accountType}
                                            onChange={(e) => {
                                                const updated = [...accounts];
                                                updated[index].accountType = e.target.value;
                                                setAccounts(updated);
                                            }}
                                            placeholder="Type"
                                            aria-label={`Account type ${index + 1}`}
                                        />
                                    </div>
                                    <div className="form-field">
                                        <input
                                            type="text"
                                            value={account.billFormat}
                                            onChange={(e) => {
                                                const updated = [...accounts];
                                                updated[index].billFormat = e.target.value;
                                                setAccounts(updated);
                                            }}
                                            placeholder="Bill Format"
                                            aria-label={`Bill format ${index + 1}`}
                                        />
                                    </div>
                                    <div className="form-field">
                                        <input
                                            type="text"
                                            value={account.billingCycle}
                                            onChange={(e) => {
                                                const updated = [...accounts];
                                                updated[index].billingCycle = e.target.value;
                                                setAccounts(updated);
                                            }}
                                            placeholder="Cycle"
                                            aria-label={`Billing cycle ${index + 1}`}
                                        />
                                    </div>
                                    <Button
                                        variant="icon-danger"
                                        onClick={() => removeAccount(index)}
                                        aria-label={`Remove account ${index + 1}`}
                                    >
                                        <span aria-hidden="true">&times;</span>
                                    </Button>
                                </div>
                            ))}
                        </div>
                    ) : (
                        <p className="empty-text">No accounts added</p>
                    )}
                </div>

                {/* Related Parties - New Component */}
                <RelatedPartiesForm items={relatedParties} onChange={setRelatedParties} />

                {/* Payment Methods - New Component */}
                <PaymentMethodsForm items={paymentMethods} onChange={setPaymentMethods} />

                {/* Market Segments - New Component */}
                <MarketSegmentsForm items={marketSegments} onChange={setMarketSegments} />



            </form>
        </div>
    );
}
