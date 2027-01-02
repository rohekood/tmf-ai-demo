import { rowName } from '../rowName';

// Party Types based on TMF632

export type PartyType = 'Individual' | 'Organization';

// The statuses party-management accepts (its domain.CheckStatusTransition): the TMF632 values
// (Initialized, Validated, Deceased for individuals, Closed for organizations) plus the project's
// Active, DeletionPending and Deleted. There is no 'Inactive': party-management answers it with 422.
// Kept in step with party-management by testdata/party-status/statuses.json (both sides test against it).
// The list filter (?status=) also accepts the TMF632 lower-case spelling.
export const PARTY_STATUSES = [
    'Initialized', 'Validated', 'Active', 'Deceased', 'Closed', 'DeletionPending', 'Deleted',
] as const;

export type PartyStatus = typeof PARTY_STATUSES[number];

export interface ContactMedium {
    id: string;
    mediumType: 'email' | 'phone' | 'postal';
    preferred: boolean;
    value?: string;
    // Postal address fields
    street1?: string;
    street2?: string;
    city?: string;
    stateOrProvince?: string;
    postcode?: string;
    country?: string;
}

export interface Identification {
    id: string;
    identificationType: string;
    identificationId: string;
    issuingAuthority?: string;
    issuingDate?: string;
}

export interface RelatedParty {
    id: string;
    relatedPartyId: string;
    relatedPartyName?: string;
    role: string;
    permissions?: string[];
}

export interface Characteristic {
    id: string;
    name: string;
    value: string;
    valueType?: string;
}

export interface ExternalReference {
    id: string;
    partyId: string;
    externalSystemId: string;
    externalReference: string;
}

export interface TaxExemption {
    id: string;
    partyId: string;
    certificateNumber: string;
    issuingJurisdiction: string;
    validFor: {
        startDateTime: string;
        endDateTime?: string;
    };
}

// What the party API accepts for a new attachment: the server fills id, ownerId and, when only
// a url is given, refType/refId. A new attachment must have a url (the server rejects one with
// neither a url nor content).
export type NewAttachment = Pick<Attachment, 'name' | 'mimeType' | 'attachmentType'> & { url: string } & Partial<Pick<Attachment, 'refType' | 'refId'>>;

export interface Attachment {
    id: string;
    ownerId: string;
    mimeType: string;
    name: string;
    attachmentType: string;
    refType: string;
    refId: string;
    // Sent when adding an attachment by URL; party-management never returns it.
    url?: string;
    createdAt?: string;
    updatedAt?: string;
}

// Base Party interface
export interface Party {
    id: string;
    '@type': PartyType;
    status: PartyStatus;
    createdAt?: string;
    updatedAt?: string;
    contactMediums?: ContactMedium[];
    identifications?: Identification[];
    relatedParties?: RelatedParty[];
    characteristics?: Characteristic[];
    externalReferences?: ExternalReference[];
    taxExemptions?: TaxExemption[];
    attachments?: Attachment[];
}

// Individual extends Party
export interface Individual extends Party {
    '@type': 'Individual';
    givenName: string;
    familyName: string;
    middleName?: string;
    birthDate?: string;
    gender?: string;
}

// Organization extends Party
export interface Organization extends Party {
    '@type': 'Organization';
    tradingName: string;
    isLegalEntity: boolean;
    organizationType?: string;
}

// Union type for polymorphic handling
export type PartyUnion = Individual | Organization;

// API Payloads
export interface CreateIndividualPayload {
    '@type': 'Individual';
    givenName: string;
    familyName: string;
    middleName?: string;
    birthDate?: string;
    gender?: string;
    contactMediums?: Omit<ContactMedium, 'id'>[];
    identifications?: Omit<Identification, 'id'>[];
    relatedParties?: Omit<RelatedParty, 'id'>[];
    characteristics?: Omit<Characteristic, 'id'>[];
    externalReferences?: Omit<ExternalReference, 'id' | 'partyId'>[];
    taxExemptions?: Omit<TaxExemption, 'id' | 'partyId'>[];
    attachments?: NewAttachment[];
}

export interface CreateOrganizationPayload {
    '@type': 'Organization';
    tradingName: string;
    isLegalEntity: boolean;
    organizationType?: string;
    contactMediums?: Omit<ContactMedium, 'id'>[];
    identifications?: Omit<Identification, 'id'>[];
    relatedParties?: Omit<RelatedParty, 'id'>[];
    characteristics?: Omit<Characteristic, 'id'>[];
    externalReferences?: Omit<ExternalReference, 'id' | 'partyId'>[];
    taxExemptions?: Omit<TaxExemption, 'id' | 'partyId'>[];
    attachments?: NewAttachment[];
}

export type CreatePartyPayload = CreateIndividualPayload | CreateOrganizationPayload;

// Update payload is similar to Create but with ID and flat structure
export type UpdatePartyPayload = {
    id: string;
    '@type': 'Individual';
    status?: PartyStatus;
    givenName?: string;
    familyName?: string;
    middleName?: string;
    birthDate?: string;
    gender?: string;
    contactMediums?: (Omit<ContactMedium, 'id'> | ContactMedium)[];
    identifications?: (Omit<Identification, 'id'> | Identification)[];
    relatedParties?: (Omit<RelatedParty, 'id'> | RelatedParty)[];
    externalReferences?: (Omit<ExternalReference, 'id' | 'partyId'> | ExternalReference)[];
    taxExemptions?: (Omit<TaxExemption, 'id' | 'partyId'> | TaxExemption)[];
    attachments?: (NewAttachment | Attachment)[];
} | {
    id: string;
    '@type': 'Organization';
    status?: PartyStatus;
    tradingName?: string;
    isLegalEntity?: boolean;
    organizationType?: string;
    contactMediums?: (Omit<ContactMedium, 'id'> | ContactMedium)[];
    identifications?: (Omit<Identification, 'id'> | Identification)[];
    relatedParties?: (Omit<RelatedParty, 'id'> | RelatedParty)[];
    externalReferences?: (Omit<ExternalReference, 'id' | 'partyId'> | ExternalReference)[];
    taxExemptions?: (Omit<TaxExemption, 'id' | 'partyId'> | TaxExemption)[];
    attachments?: (NewAttachment | Attachment)[];
};

export interface SearchPartyParams {
    search?: string;
    name?: string;
    givenName?: string;
    familyName?: string;
    tradingName?: string;
    type?: PartyType;
    status?: string;
}

// Helper to get display name
export function getPartyDisplayName(party: PartyUnion): string {
    const name = party['@type'] === 'Individual'
        ? [party.givenName, party.familyName].map((n) => n?.trim()).filter(Boolean).join(' ')
        : party.tradingName;
    return rowName(name, 'party', party.id);
}

// Type guard
export function isIndividual(party: PartyUnion): party is Individual {
    return party['@type'] === 'Individual';
}

export function isOrganization(party: PartyUnion): party is Organization {
    return party['@type'] === 'Organization';
}
