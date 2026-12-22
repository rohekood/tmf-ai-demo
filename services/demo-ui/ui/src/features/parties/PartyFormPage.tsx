import { useState, useEffect } from 'react';
import { useParams, useNavigate } from 'react-router-dom';
import { ErrorState } from '../../components/state/ErrorState';
import { saveErrorMessage } from '../../lib/saveError';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { Save, Plus, Trash2, Loader2 } from 'lucide-react';
import { useParty, useCreateParty, useUpdateParty } from './api';
import type { PartyType, PartyUnion, CreatePartyPayload, UpdatePartyPayload, ContactMedium, Identification, TaxExemption, ExternalReference, Attachment, NewAttachment, RelatedParty } from './types';
import PartyPicker from './components/PartyPicker';
import { getPartyDisplayName } from './types';
import { DateInput } from '../../design-system/components/common/DateInput';
import { LoadingState } from '../../components/state/LoadingState';

interface FormState {
    type: PartyType;
    // Individual fields
    givenName: string;
    familyName: string;
    middleName: string;
    birthDate: string;
    gender: string;
    // Organization fields
    tradingName: string;
    isLegalEntity: boolean;
    organizationType: string;
    // Sub-resources
    // Each row is what the API accepts for it: a new row has every required field (an add*
    // helper that leaves one out does not compile), a stored row (it has an id) is resent as
    // received. Attachments are NewAttachment (a url to add) or Attachment (already stored).
    contactMediums: Omit<ContactMedium, 'id'>[];
    identifications: Omit<Identification, 'id'>[];
    taxExemptions: Omit<TaxExemption, 'id' | 'partyId'>[];
    externalReferences: Omit<ExternalReference, 'id' | 'partyId'>[];
    attachments: FormAttachment[];
    relatedParties: Omit<RelatedParty, 'id'>[];
}

type FormAttachment = NewAttachment | Attachment;

// A stored attachment has the id the server gave it; its reference can no longer change.
function isStoredAttachment(att: FormAttachment): att is Attachment {
    return 'id' in att;
}

const ATTACHMENT_URL_STORED_HINT = 'The link of a saved attachment cannot be changed. Remove the attachment and add a new one to use a different link.';
const ATTACHMENT_URL_REQUIRED = 'Enter a URL for this attachment.';

const initialState: FormState = {
    type: 'Individual',
    givenName: '',
    familyName: '',
    middleName: '',
    birthDate: '',
    gender: '',
    tradingName: '',
    isLegalEntity: true,
    organizationType: '',
    contactMediums: [],
    identifications: [],
    taxExemptions: [],
    externalReferences: [],
    attachments: [],
    relatedParties: [],
};

function formFromParty(party: PartyUnion): FormState {
    const person = party['@type'] === 'Individual' ? party : undefined;
    const org = party['@type'] === 'Organization' ? party : undefined;
    return {
        type: party['@type'],
        givenName: person?.givenName ?? '',
        familyName: person?.familyName ?? '',
        middleName: person?.middleName || '',
        birthDate: person?.birthDate || '',
        gender: person?.gender || '',
        tradingName: org?.tradingName ?? '',
        isLegalEntity: org ? org.isLegalEntity : true,
        organizationType: org?.organizationType || '',
        contactMediums: party.contactMediums || [],
        identifications: party.identifications || [],
        taxExemptions: party.taxExemptions || [],
        externalReferences: party.externalReferences || [],
        attachments: party.attachments || [],
        relatedParties: party.relatedParties || [],
    };
}

// Sub-resources are only sent when the user added some.
function nonEmpty<T>(items: T[]): T[] | undefined {
    return items.length > 0 ? items : undefined;
}

function payloadFromForm(form: FormState) {
    const subResources = {
        contactMediums: nonEmpty(form.contactMediums),
        identifications: nonEmpty(form.identifications),
        taxExemptions: nonEmpty(form.taxExemptions),
        externalReferences: nonEmpty(form.externalReferences),
        attachments: nonEmpty(form.attachments),
        relatedParties: nonEmpty(form.relatedParties),
    };
    if (form.type === 'Individual') {
        return {
            '@type': 'Individual' as const,
            givenName: form.givenName,
            familyName: form.familyName,
            middleName: form.middleName || undefined,
            birthDate: form.birthDate || undefined,
            gender: form.gender || undefined,
            ...subResources,
        };
    }
    return {
        '@type': 'Organization' as const,
        tradingName: form.tradingName,
        isLegalEntity: form.isLegalEntity,
        organizationType: form.organizationType || undefined,
        ...subResources,
    };
}

export default function PartyFormPage() {
    const { id } = useParams<{ id: string }>();
    const navigate = useNavigate();
    const [formError, setFormError] = useState<string | null>(null);
    // Indexes of new attachments submitted without a url.
    const [missingUrls, setMissingUrls] = useState<number[]>([]);
    const isEdit = Boolean(id);

    const { data: existingParty, isLoading: loadingParty } = useParty(id);
    const createMutation = useCreateParty();
    const updateMutation = useUpdateParty();

    const [form, setForm] = useState<FormState>(() => (existingParty ? formFromParty(existingParty) : initialState));

    useEffect(() => {
        if (existingParty) {
            // eslint-disable-next-line react-hooks/set-state-in-effect
            setForm(formFromParty(existingParty));
        }
    }, [existingParty]);

    const handleSubmit = async (e: React.FormEvent) => {
        e.preventDefault();
        setFormError(null);

        const missing = form.attachments.flatMap((att, i) => (!isStoredAttachment(att) && !att.url.trim() ? [i] : []));
        setMissingUrls(missing);
        if (missing.length > 0) {
            document.getElementById(`attachment-url-${missing[0]}`)?.focus();
            return;
        }

        try {
            const payload = payloadFromForm(form);
            if (isEdit && id) {
                await updateMutation.mutateAsync({ id, ...payload } as UpdatePartyPayload);
            } else {
                await createMutation.mutateAsync(payload as CreatePartyPayload);
            }
            navigate('/parties');
        } catch (err) {
            setFormError(saveErrorMessage(err, 'Failed to save party.'));
        }
    };

    const addContactMedium = () => {
        setForm((prev) => ({
            ...prev,
            contactMediums: [...prev.contactMediums, { mediumType: 'email', preferred: false, value: '' }],
        }));
    };

    const removeContactMedium = (index: number) => {
        setForm((prev) => ({
            ...prev,
            contactMediums: prev.contactMediums.filter((_, i) => i !== index),
        }));
    };

    const addIdentification = () => {
        setForm((prev) => ({
            ...prev,
            identifications: [...prev.identifications, { identificationType: '', identificationId: '' }],
        }));
    };

    const removeIdentification = (index: number) => {
        setForm((prev) => ({
            ...prev,
            identifications: prev.identifications.filter((_, i) => i !== index),
        }));
    };

    const addTaxExemption = () => {
        setForm((prev) => ({
            ...prev,
            taxExemptions: [...prev.taxExemptions, {
                certificateNumber: '',
                issuingJurisdiction: '',
                validFor: { startDateTime: new Date().toISOString() }
            }],
        }));
    };

    const removeTaxExemption = (index: number) => {
        setForm((prev) => ({
            ...prev,
            taxExemptions: prev.taxExemptions.filter((_, i) => i !== index),
        }));
    };

    const addExternalReference = () => {
        setForm((prev) => ({
            ...prev,
            externalReferences: [...prev.externalReferences, { externalSystemId: '', externalReference: '' }],
        }));
    };

    const removeExternalReference = (index: number) => {
        setForm((prev) => ({
            ...prev,
            externalReferences: prev.externalReferences.filter((_, i) => i !== index),
        }));
    };

    const addAttachment = () => {
        setForm((prev) => ({
            ...prev,
            attachments: [...prev.attachments, { name: '', mimeType: '', url: '', attachmentType: 'Document' }],
        }));
    };

    const removeAttachment = (index: number) => {
        setForm((prev) => ({
            ...prev,
            attachments: prev.attachments.filter((_, i) => i !== index),
        }));
        setMissingUrls([]);
    };

    const addRelatedParty = () => {
        setForm((prev) => ({
            ...prev,
            relatedParties: [...prev.relatedParties, { role: '', relatedPartyId: '', permissions: [] }],
        }));
    };

    const removeRelatedParty = (index: number) => {
        setForm((prev) => ({
            ...prev,
            relatedParties: prev.relatedParties.filter((_, i) => i !== index),
        }));
    };

    const isPending = createMutation.isPending || updateMutation.isPending;

    if (isEdit && loadingParty) {
        return (
            <div className="party-form-page">
                <LoadingState subject="party" />
            </div>
        );
    }

    return (
        <div className="party-form-page">
            <PageHeader
                title={isEdit ? 'Edit Party' : 'Create Party'}
                subtitle={isEdit ? `Editing party ${id}` : 'Register a new Individual or Organization'}
                backTo={{ to: '/parties', label: 'Back to Parties' }}
                actions={
                    <button
                        type="submit"
                        form="party-form"
                        className="btn btn-primary form-submit"
                        disabled={isPending}
                    >
                        {isPending ? <Loader2 className="spin" size={18} /> : <Save size={18} />}
                        <span>{isEdit ? 'Save Changes' : 'Create Party'}</span>
                    </button>
                }
            />

            {formError && (
                <div style={{ marginBottom: '1rem' }}>
                    <ErrorState message={formError} variant="card" />
                </div>
            )}

            <form id="party-form" className="form-container" onSubmit={handleSubmit}>
                {/* Party Type Selector */}
                <div className="card form-section">
                    <h2>Party Type</h2>
                    <div className="type-selector">
                        <label className={`type-option ${form.type === 'Individual' ? 'active' : ''}`}>
                            <input
                                type="radio"
                                name="type"
                                value="Individual"
                                checked={form.type === 'Individual'}
                                onChange={() => setForm((prev) => ({ ...prev, type: 'Individual' }))}
                            />
                            <span className="type-label">Individual</span>
                            <span className="type-desc">A natural person</span>
                        </label>
                        <label className={`type-option ${form.type === 'Organization' ? 'active' : ''}`}>
                            <input
                                type="radio"
                                name="type"
                                value="Organization"
                                checked={form.type === 'Organization'}
                                onChange={() => setForm((prev) => ({ ...prev, type: 'Organization' }))}
                            />
                            <span className="type-label">Organization</span>
                            <span className="type-desc">A company or group</span>
                        </label>
                    </div>
                </div>

                {/* Basic Info */}
                <div className="card form-section">
                    <h2>{form.type === 'Individual' ? 'Personal Information' : 'Organization Information'}</h2>

                    {form.type === 'Individual' ? (
                        <div className="form-grid">
                            <div className="form-group">
                                <label htmlFor="givenName">Given Name *</label>
                                <input
                                    id="givenName"
                                    type="text"
                                    value={form.givenName}
                                    onChange={(e) => setForm((prev) => ({ ...prev, givenName: e.target.value }))}
                                    required
                                    placeholder="John"
                                />
                            </div>
                            <div className="form-group">
                                <label htmlFor="familyName">Family Name *</label>
                                <input
                                    id="familyName"
                                    type="text"
                                    value={form.familyName}
                                    onChange={(e) => setForm((prev) => ({ ...prev, familyName: e.target.value }))}
                                    required
                                    placeholder="Doe"
                                />
                            </div>
                            <div className="form-group">
                                <label htmlFor="middleName">Middle Name</label>
                                <input
                                    id="middleName"
                                    type="text"
                                    value={form.middleName}
                                    onChange={(e) => setForm((prev) => ({ ...prev, middleName: e.target.value }))}
                                    placeholder="Optional"
                                />
                            </div>
                            <div className="form-group">
                                <label htmlFor="birthDate">Birth Date</label>
                                <DateInput
                                    id="birthDate"
                                    value={form.birthDate}
                                    onChange={(e) => setForm((prev) => ({ ...prev, birthDate: e.target.value }))}
                                />
                            </div>
                            <div className="form-group">
                                <label htmlFor="gender">Gender</label>
                                <select
                                    id="gender"
                                    value={form.gender}
                                    onChange={(e) => setForm((prev) => ({ ...prev, gender: e.target.value }))}
                                >
                                    <option value="">Select...</option>
                                    <option value="male">Male</option>
                                    <option value="female">Female</option>
                                    <option value="other">Other</option>
                                </select>
                            </div>
                        </div>
                    ) : (
                        <div className="form-grid">
                            <div className="form-group form-group--full">
                                <label htmlFor="tradingName">Trading Name *</label>
                                <input
                                    id="tradingName"
                                    type="text"
                                    value={form.tradingName}
                                    onChange={(e) => setForm((prev) => ({ ...prev, tradingName: e.target.value }))}
                                    required
                                    placeholder="Acme Corporation"
                                />
                            </div>
                            <div className="form-group">
                                <label htmlFor="organizationType">Organization Type</label>
                                <input
                                    id="organizationType"
                                    type="text"
                                    value={form.organizationType}
                                    onChange={(e) => setForm((prev) => ({ ...prev, organizationType: e.target.value }))}
                                    placeholder="e.g., LLC, Inc, GmbH"
                                />
                            </div>
                            <div className="form-group">
                                <label className="checkbox-label">
                                    <input
                                        type="checkbox"
                                        checked={form.isLegalEntity}
                                        onChange={(e) => setForm((prev) => ({ ...prev, isLegalEntity: e.target.checked }))}
                                    />
                                    <span>Legal Entity</span>
                                </label>
                            </div>
                        </div>
                    )}
                </div>

                {/* Contact Mediums */}
                <div className="card form-section">
                    <div className="section-header">
                        <h2>Contact Mediums</h2>
                        <button type="button" className="btn btn-secondary btn-sm" onClick={addContactMedium}>
                            <Plus size={16} />
                            <span>Add Contact</span>
                        </button>
                    </div>

                    {form.contactMediums.length === 0 ? (
                        <p className="empty-text">No contact mediums added</p>
                    ) : (
                        <div className="repeatable-list">
                            {form.contactMediums.map((contact, index) => (
                                <div key={index} className="repeatable-item">
                                    <div className="form-grid">
                                        <div className="form-group">
                                            <label htmlFor={`contact-medium-type-${index}`}>Type</label>
                                            <select
                                                id={`contact-medium-type-${index}`}
                                                value={contact.mediumType || 'email'}
                                                onChange={(e) => {
                                                    const newContacts = [...form.contactMediums];
                                                    newContacts[index] = { ...newContacts[index], mediumType: e.target.value as 'email' | 'phone' | 'postal' };
                                                    setForm((prev) => ({ ...prev, contactMediums: newContacts }));
                                                }}
                                            >
                                                <option value="email">Email</option>
                                                <option value="phone">Phone</option>
                                                <option value="postal">Postal</option>
                                            </select>
                                        </div>
                                        <div className="form-group">
                                            <label htmlFor={`contact-medium-value-${index}`}>Value</label>
                                            <input
                                                id={`contact-medium-value-${index}`}
                                                type="text"
                                                value={contact.value || ''}
                                                onChange={(e) => {
                                                    const newContacts = [...form.contactMediums];
                                                    newContacts[index] = { ...newContacts[index], value: e.target.value };
                                                    setForm((prev) => ({ ...prev, contactMediums: newContacts }));
                                                }}
                                                placeholder={contact.mediumType === 'email' ? 'email@example.com' : '+1234567890'}
                                            />
                                        </div>
                                        <div className="form-group form-group--action">
                                            <button
                                                type="button"
                                                className="btn-icon btn-icon--danger"
                                                onClick={() => removeContactMedium(index)}
                                                aria-label={`Remove contact medium ${index + 1}`}
                                            >
                                                <Trash2 size={16} />
                                            </button>
                                        </div>
                                    </div>
                                </div>
                            ))}
                        </div>
                    )}
                </div>

                {/* Identifications */}
                <div className="card form-section">
                    <div className="section-header">
                        <h2>Identifications</h2>
                        <button type="button" className="btn btn-secondary btn-sm" onClick={addIdentification}>
                            <Plus size={16} />
                            <span>Add ID</span>
                        </button>
                    </div>

                    {form.identifications.length === 0 ? (
                        <p className="empty-text">No identifications added</p>
                    ) : (
                        <div className="repeatable-list">
                            {form.identifications.map((ident, index) => (
                                <div key={index} className="repeatable-item">
                                    <div className="form-grid">
                                        <div className="form-group">
                                            <label htmlFor={`identification-type-${index}`}>ID Type</label>
                                            <input
                                                id={`identification-type-${index}`}
                                                type="text"
                                                value={ident.identificationType || ''}
                                                onChange={(e) => {
                                                    const newIdents = [...form.identifications];
                                                    newIdents[index] = { ...newIdents[index], identificationType: e.target.value };
                                                    setForm((prev) => ({ ...prev, identifications: newIdents }));
                                                }}
                                                placeholder="e.g., Passport, SSN"
                                            />
                                        </div>
                                        <div className="form-group">
                                            <label htmlFor={`identification-number-${index}`}>ID Number</label>
                                            <input
                                                id={`identification-number-${index}`}
                                                type="text"
                                                value={ident.identificationId || ''}
                                                onChange={(e) => {
                                                    const newIdents = [...form.identifications];
                                                    newIdents[index] = { ...newIdents[index], identificationId: e.target.value };
                                                    setForm((prev) => ({ ...prev, identifications: newIdents }));
                                                }}
                                                placeholder="ID number"
                                            />
                                        </div>
                                        <div className="form-group form-group--action">
                                            <button
                                                type="button"
                                                className="btn-icon btn-icon--danger"
                                                onClick={() => removeIdentification(index)}
                                                aria-label={`Remove identification ${index + 1}`}
                                            >
                                                <Trash2 size={16} />
                                            </button>
                                        </div>
                                    </div>
                                </div>
                            ))}
                        </div>
                    )}
                </div>

                {/* Tax Exemptions */}
                <div className="card form-section">
                    <div className="section-header">
                        <h2>Tax Exemptions</h2>
                        <button type="button" className="btn btn-secondary btn-sm" onClick={addTaxExemption}>
                            <Plus size={16} />
                            <span>Add Exemption</span>
                        </button>
                    </div>

                    {form.taxExemptions.length === 0 ? (
                        <p className="empty-text">No tax exemptions added</p>
                    ) : (
                        <div className="repeatable-list">
                            {form.taxExemptions.map((ex, index) => (
                                <div key={index} className="repeatable-item">
                                    <div className="form-grid">
                                        <div className="form-group">
                                            <label htmlFor={`tax-exemption-certificate-${index}`}>Certificate Number</label>
                                            <input
                                                id={`tax-exemption-certificate-${index}`}
                                                type="text"
                                                value={ex.certificateNumber || ''}
                                                onChange={(e) => {
                                                    const newExemptions = [...form.taxExemptions];
                                                    newExemptions[index] = { ...newExemptions[index], certificateNumber: e.target.value };
                                                    setForm((prev) => ({ ...prev, taxExemptions: newExemptions }));
                                                }}
                                                placeholder="Certificate #"
                                            />
                                        </div>
                                        <div className="form-group">
                                            <label htmlFor={`tax-exemption-jurisdiction-${index}`}>Jurisdiction</label>
                                            <input
                                                id={`tax-exemption-jurisdiction-${index}`}
                                                type="text"
                                                value={ex.issuingJurisdiction || ''}
                                                onChange={(e) => {
                                                    const newExemptions = [...form.taxExemptions];
                                                    newExemptions[index] = { ...newExemptions[index], issuingJurisdiction: e.target.value };
                                                    setForm((prev) => ({ ...prev, taxExemptions: newExemptions }));
                                                }}
                                                placeholder="Issuing Jurisdiction"
                                            />
                                        </div>
                                        <div className="form-group">
                                            <label htmlFor={`tax-exemption-start-${index}`}>Start Date</label>
                                            <DateInput
                                                id={`tax-exemption-start-${index}`}
                                                value={ex.validFor?.startDateTime ? new Date(ex.validFor.startDateTime).toISOString().split('T')[0] : ''}
                                                onChange={(e) => {
                                                    const newExemptions = [...form.taxExemptions];
                                                    const currentValidFor = newExemptions[index].validFor || {};
                                                    newExemptions[index] = {
                                                        ...newExemptions[index],
                                                        validFor: { ...currentValidFor, startDateTime: new Date(e.target.value).toISOString() }
                                                    };
                                                    setForm((prev) => ({ ...prev, taxExemptions: newExemptions }));
                                                }}
                                            />
                                        </div>
                                        <div className="form-group form-group--action">
                                            <button
                                                type="button"
                                                className="btn-icon btn-icon--danger"
                                                onClick={() => removeTaxExemption(index)}
                                                aria-label={`Remove tax exemption ${index + 1}`}
                                            >
                                                <Trash2 size={16} />
                                            </button>
                                        </div>
                                    </div>
                                </div>
                            ))}
                        </div>
                    )}
                </div>

                {/* External References */}
                <div className="card form-section">
                    <div className="section-header">
                        <h2>External References</h2>
                        <button type="button" className="btn btn-secondary btn-sm" onClick={addExternalReference}>
                            <Plus size={16} />
                            <span>Add Reference</span>
                        </button>
                    </div>

                    {form.externalReferences.length === 0 ? (
                        <p className="empty-text">No external references added</p>
                    ) : (
                        <div className="repeatable-list">
                            {form.externalReferences.map((ref, index) => (
                                <div key={index} className="repeatable-item">
                                    <div className="form-grid">
                                        <div className="form-group">
                                            <label htmlFor={`external-reference-system-${index}`}>System ID</label>
                                            <input
                                                id={`external-reference-system-${index}`}
                                                type="text"
                                                value={ref.externalSystemId || ''}
                                                onChange={(e) => {
                                                    const newRefs = [...form.externalReferences];
                                                    newRefs[index] = { ...newRefs[index], externalSystemId: e.target.value };
                                                    setForm((prev) => ({ ...prev, externalReferences: newRefs }));
                                                }}
                                                placeholder="e.g. LegacyCRM"
                                            />
                                        </div>
                                        <div className="form-group">
                                            <label htmlFor={`external-reference-id-${index}`}>Reference ID</label>
                                            <input
                                                id={`external-reference-id-${index}`}
                                                type="text"
                                                value={ref.externalReference || ''}
                                                onChange={(e) => {
                                                    const newRefs = [...form.externalReferences];
                                                    newRefs[index] = { ...newRefs[index], externalReference: e.target.value };
                                                    setForm((prev) => ({ ...prev, externalReferences: newRefs }));
                                                }}
                                                placeholder="e.g. CUST-123"
                                            />
                                        </div>
                                        <div className="form-group form-group--action">
                                            <button
                                                type="button"
                                                className="btn-icon btn-icon--danger"
                                                onClick={() => removeExternalReference(index)}
                                                aria-label={`Remove external reference ${index + 1}`}
                                            >
                                                <Trash2 size={16} />
                                            </button>
                                        </div>
                                    </div>
                                </div>
                            ))}
                        </div>
                    )}
                </div>

                {/* Attachments */}
                <div className="card form-section">
                    <div className="section-header">
                        <h2>Attachments</h2>
                        <button type="button" className="btn btn-secondary btn-sm" onClick={addAttachment}>
                            <Plus size={16} />
                            <span>Add Attachment</span>
                        </button>
                    </div>

                    {form.attachments.length === 0 ? (
                        <p className="empty-text">No attachments added</p>
                    ) : (
                        <div className="repeatable-list">
                            {form.attachments.map((att, index) => {
                                const stored = isStoredAttachment(att);
                                const urlMissing = missingUrls.includes(index);
                                return (
                                <div key={index} className="repeatable-item">
                                    <div className="form-grid">
                                        <div className="form-group">
                                            <label htmlFor={`attachment-name-${index}`}>Name</label>
                                            <input
                                                id={`attachment-name-${index}`}
                                                type="text"
                                                value={att.name || ''}
                                                onChange={(e) => {
                                                    const newAtts = [...form.attachments];
                                                    newAtts[index] = { ...newAtts[index], name: e.target.value };
                                                    setForm((prev) => ({ ...prev, attachments: newAtts }));
                                                }}
                                                placeholder="Document Name"
                                            />
                                        </div>
                                        <div className="form-group">
                                            <label htmlFor={`attachment-url-${index}`}>{stored ? 'URL' : 'URL *'}</label>
                                            <input
                                                id={`attachment-url-${index}`}
                                                type="text"
                                                // A stored attachment's reference is fixed: the server rejects a url
                                                // for it, so it shows the stored reference and cannot be edited.
                                                value={stored ? att.refId : att.url}
                                                readOnly={stored}
                                                aria-required={!stored}
                                                aria-invalid={urlMissing}
                                                aria-describedby={
                                                    [urlMissing && `attachment-url-error-${index}`, stored && `attachment-url-hint-${index}`].filter(Boolean).join(' ') || undefined
                                                }
                                                onChange={(e) => {
                                                    const newAtts = [...form.attachments];
                                                    newAtts[index] = { ...att, url: e.target.value };
                                                    setForm((prev) => ({ ...prev, attachments: newAtts }));
                                                    setMissingUrls((prev) => prev.filter((i) => i !== index));
                                                }}
                                                placeholder="https://..."
                                            />
                                            {stored && (
                                                <span id={`attachment-url-hint-${index}`} className="field-hint">
                                                    {ATTACHMENT_URL_STORED_HINT}
                                                </span>
                                            )}
                                            {urlMissing && (
                                                <span id={`attachment-url-error-${index}`} className="field-error" role="alert">
                                                    {ATTACHMENT_URL_REQUIRED}
                                                </span>
                                            )}
                                        </div>
                                        <div className="form-group">
                                            <label htmlFor={`attachment-type-${index}`}>Attachment Type</label>
                                            <input
                                                id={`attachment-type-${index}`}
                                                type="text"
                                                value={att.attachmentType || ''}
                                                onChange={(e) => {
                                                    const newAtts = [...form.attachments];
                                                    newAtts[index] = { ...newAtts[index], attachmentType: e.target.value };
                                                    setForm((prev) => ({ ...prev, attachments: newAtts }));
                                                }}
                                                placeholder="Document"
                                            />
                                        </div>
                                        <div className="form-group">
                                            <label htmlFor={`attachment-mime-${index}`}>Mime Type</label>
                                            <input
                                                id={`attachment-mime-${index}`}
                                                type="text"
                                                value={att.mimeType || ''}
                                                onChange={(e) => {
                                                    const newAtts = [...form.attachments];
                                                    newAtts[index] = { ...newAtts[index], mimeType: e.target.value };
                                                    setForm((prev) => ({ ...prev, attachments: newAtts }));
                                                }}
                                                placeholder="application/pdf"
                                            />
                                        </div>
                                        <div className="form-group form-group--action">
                                            <button
                                                type="button"
                                                className="btn-icon btn-icon--danger"
                                                onClick={() => removeAttachment(index)}
                                                aria-label={`Remove attachment ${index + 1}`}
                                            >
                                                <Trash2 size={16} />
                                            </button>
                                        </div>
                                    </div>
                                </div>
                                );
                            })}
                        </div>
                    )}
                </div>

                {/* Related Parties */}
                <div className="card form-section">
                    <div className="section-header">
                        <h2>Related Parties</h2>
                        <button type="button" className="btn btn-secondary btn-sm" onClick={addRelatedParty}>
                            <Plus size={16} />
                            <span>Add Relationship</span>
                        </button>
                    </div>

                    {form.relatedParties.length === 0 ? (
                        <p className="empty-text">No related parties added</p>
                    ) : (
                        <div className="repeatable-list">
                            {form.relatedParties.map((rel, index) => (
                                <div key={index} className="repeatable-item">
                                    <div className="form-grid">
                                        <div className="form-group form-group--full">
                                            <label id={`related-party-label-${index}`}>Party</label>
                                            <div role="group" aria-labelledby={`related-party-label-${index}`}>
                                                <PartyPicker
                                                    value={rel.relatedPartyId ? {
                                                        id: rel.relatedPartyId,
                                                        name: rel.relatedPartyName
                                                    } : null}
                                                    onChange={(party) => {
                                                        const newRels = [...form.relatedParties];
                                                        if (party) {
                                                            newRels[index] = {
                                                                ...newRels[index],
                                                                relatedPartyId: party.id,
                                                                relatedPartyName: getPartyDisplayName(party)
                                                            };
                                                        } else {
                                                            newRels[index] = {
                                                                ...newRels[index],
                                                                relatedPartyId: '',
                                                                relatedPartyName: ''
                                                            };
                                                        }
                                                        setForm((prev) => ({ ...prev, relatedParties: newRels }));
                                                    }}
                                                    placeholder="Select related party..."
                                                />
                                            </div>
                                        </div>
                                        <div className="form-group">
                                            <label htmlFor={`related-party-role-${index}`}>Role</label>
                                            <input
                                                id={`related-party-role-${index}`}
                                                type="text"
                                                value={rel.role || ''}
                                                onChange={(e) => {
                                                    const newRels = [...form.relatedParties];
                                                    newRels[index] = { ...newRels[index], role: e.target.value };
                                                    setForm((prev) => ({ ...prev, relatedParties: newRels }));
                                                }}
                                                placeholder="e.g. Employee, Next of Kin"
                                            />
                                        </div>
                                        <div className="form-group">
                                            <label htmlFor={`related-party-permissions-${index}`}>Permissions (comma separated)</label>
                                            <input
                                                id={`related-party-permissions-${index}`}
                                                type="text"
                                                value={rel.permissions?.join(', ') || ''}
                                                onChange={(e) => {
                                                    const newRels = [...form.relatedParties];
                                                    const perms = e.target.value.split(',').map(s => s.trim()).filter(Boolean);
                                                    newRels[index] = { ...newRels[index], permissions: perms };
                                                    setForm((prev) => ({ ...prev, relatedParties: newRels }));
                                                }}
                                                placeholder="read, write"
                                            />
                                        </div>
                                        <div className="form-group form-group--action">
                                            <button
                                                type="button"
                                                className="btn-icon btn-icon--danger"
                                                onClick={() => removeRelatedParty(index)}
                                                aria-label={`Remove related party ${index + 1}`}
                                            >
                                                <Trash2 size={16} />
                                            </button>
                                        </div>
                                    </div>
                                </div>
                            ))}
                        </div>
                    )}
                </div>
            </form>
        </div>
    );
}
