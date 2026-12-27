import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import PartyFormPage from './PartyFormPage';
import * as api from './api';
import type { Individual, Organization } from './types';

// Pins the exact payload shape produced by payloadFromForm() for create and edit.
// toEqual ignores keys whose value is undefined, which is how optional fields are omitted.

const mockNavigate = vi.fn();
vi.mock('react-router-dom', async () => {
    const actual = await vi.importActual<typeof import('react-router-dom')>('react-router-dom');
    return { ...actual, useNavigate: () => mockNavigate };
});

vi.mock('./components/PartyPicker', () => ({
    default: ({ onChange }: { onChange: (p: unknown) => void }) => (
        <button type="button" onClick={() => onChange({ id: 'rel-1', '@type': 'Organization', tradingName: 'RelOrg' })}>rp-pick</button>
    ),
}));

vi.mock('./api', async () => {
    const actual = await vi.importActual('./api');
    return { ...actual, useParty: vi.fn(), useCreateParty: vi.fn(), useUpdateParty: vi.fn() };
});

let createMock: ReturnType<typeof vi.fn>;
let updateMock: ReturnType<typeof vi.fn>;

function setup(party?: Individual | Organization) {
    vi.mocked(api.useParty).mockReturnValue({ data: party, isLoading: false } as unknown as ReturnType<typeof api.useParty>);
    vi.mocked(api.useCreateParty).mockReturnValue({ mutateAsync: createMock, isPending: false } as unknown as ReturnType<typeof api.useCreateParty>);
    vi.mocked(api.useUpdateParty).mockReturnValue({ mutateAsync: updateMock, isPending: false } as unknown as ReturnType<typeof api.useUpdateParty>);
}

const renderNew = () =>
    render(
        <MemoryRouter initialEntries={['/parties/new']}>
            <Routes><Route path="/parties/new" element={<PartyFormPage />} /></Routes>
        </MemoryRouter>
    );

const renderEdit = (id: string) =>
    render(
        <MemoryRouter initialEntries={[`/parties/${id}/edit`]}>
            <Routes><Route path="/parties/:id/edit" element={<PartyFormPage />} /></Routes>
        </MemoryRouter>
    );

const submit = () => fireEvent.submit(document.getElementById('party-form')!);
const type = (el: HTMLElement, value: string) => fireEvent.change(el, { target: { value } });

const subResources: Pick<Individual, 'contactMediums' | 'identifications' | 'taxExemptions' | 'externalReferences' | 'attachments' | 'relatedParties'> = {
    contactMediums: [{ id: 'c1', mediumType: 'email', preferred: true, value: 'a@b.c' }],
    identifications: [{ id: 'i1', identificationType: 'Passport', identificationId: 'X1' }],
    taxExemptions: [{ id: 't1', partyId: 'p', certificateNumber: 'C1', issuingJurisdiction: 'EE', validFor: { startDateTime: '2026-01-01T00:00:00.000Z' } }],
    externalReferences: [{ id: 'e1', partyId: 'p', externalSystemId: 'CRM', externalReference: 'C-1' }],
    attachments: [{ id: 'a1', ownerId: 'p', mimeType: 'application/pdf', name: 'Doc', attachmentType: 'doc', refType: 'S3', refId: 'https://example.com/d.pdf' }],
    relatedParties: [{ id: 'r1', relatedPartyId: 'rel-1', role: 'Employee', permissions: ['read'] }],
};

beforeEach(() => {
    mockNavigate.mockClear();
    createMock = vi.fn().mockResolvedValue({});
    updateMock = vi.fn().mockResolvedValue({});
    vi.useFakeTimers({ toFake: ['Date'], now: new Date('2026-03-04T05:06:07.000Z') });
});
afterEach(() => vi.useRealTimers());

describe('PartyFormPage exact payloads', () => {
    it('create Individual without sub-resources', async () => {
        setup();
        renderNew();
        type(screen.getByLabelText('Given Name *'), 'John');
        type(screen.getByLabelText('Family Name *'), 'Doe');
        submit();
        await waitFor(() => expect(createMock).toHaveBeenCalled());
        expect(createMock.mock.calls[0][0]).toEqual({ '@type': 'Individual', givenName: 'John', familyName: 'Doe' });
    });

    it('create Individual with every sub-resource', async () => {
        setup();
        renderNew();
        type(screen.getByLabelText('Given Name *'), 'John');
        type(screen.getByLabelText('Family Name *'), 'Doe');
        type(screen.getByLabelText('Middle Name'), 'M');
        type(screen.getByLabelText('Gender'), 'male');

        fireEvent.click(screen.getByRole('button', { name: /add contact/i }));
        type(screen.getByDisplayValue('Email'), 'phone');
        type(screen.getByPlaceholderText('+1234567890'), '+372 1234');
        fireEvent.click(screen.getByRole('button', { name: /add id/i }));
        type(screen.getByPlaceholderText('e.g., Passport, SSN'), 'Passport');
        type(screen.getByPlaceholderText('ID number'), 'X123');
        fireEvent.click(screen.getByRole('button', { name: /add exemption/i }));
        type(screen.getByPlaceholderText('Certificate #'), 'CERT-1');
        type(screen.getByPlaceholderText('Issuing Jurisdiction'), 'Estonia');
        fireEvent.click(screen.getByRole('button', { name: /add reference/i }));
        type(screen.getByPlaceholderText('e.g. LegacyCRM'), 'CRM');
        type(screen.getByPlaceholderText('e.g. CUST-123'), 'C-1');
        fireEvent.click(screen.getByRole('button', { name: /add attachment/i }));
        type(screen.getByPlaceholderText('Document Name'), 'Doc');
        type(screen.getByPlaceholderText('https://...'), 'https://example.com/d.pdf');
        type(screen.getByPlaceholderText('application/pdf'), 'application/pdf');
        type(screen.getByPlaceholderText('Document'), 'Contract');
        fireEvent.click(screen.getByRole('button', { name: /add relationship/i }));
        fireEvent.click(screen.getByText('rp-pick'));
        type(screen.getByPlaceholderText('e.g. Employee, Next of Kin'), 'Employee');
        type(screen.getByPlaceholderText('read, write'), 'read, write');

        submit();
        await waitFor(() => expect(createMock).toHaveBeenCalled());
        const payload = createMock.mock.calls[0][0];
        expect(payload).toEqual({
            '@type': 'Individual',
            givenName: 'John',
            familyName: 'Doe',
            middleName: 'M',
            gender: 'male',
            contactMediums: [{ mediumType: 'phone', preferred: false, value: '+372 1234' }],
            identifications: [{ identificationType: 'Passport', identificationId: 'X123' }],
            taxExemptions: [{
                certificateNumber: 'CERT-1',
                issuingJurisdiction: 'Estonia',
                validFor: { startDateTime: '2026-03-04T05:06:07.000Z' },
            }],
            externalReferences: [{ externalSystemId: 'CRM', externalReference: 'C-1' }],
            attachments: [{ name: 'Doc', url: 'https://example.com/d.pdf', mimeType: 'application/pdf', attachmentType: 'Contract' }],
            relatedParties: [expect.objectContaining({ relatedPartyId: 'rel-1', role: 'Employee', permissions: ['read', 'write'] })],
        });
    });

    it('create Organization without sub-resources', async () => {
        setup();
        renderNew();
        fireEvent.click(screen.getByRole('radio', { name: /Organization/i }));
        type(screen.getByLabelText('Trading Name *'), 'Acme');
        submit();
        await waitFor(() => expect(createMock).toHaveBeenCalled());
        expect(createMock.mock.calls[0][0]).toEqual({ '@type': 'Organization', tradingName: 'Acme', isLegalEntity: true });
    });

    it('create Organization with sub-resources', async () => {
        setup();
        renderNew();
        fireEvent.click(screen.getByRole('radio', { name: /Organization/i }));
        type(screen.getByLabelText('Trading Name *'), 'Acme');
        type(screen.getByPlaceholderText('e.g., LLC, Inc, GmbH'), 'LLC');
        fireEvent.click(screen.getByLabelText('Legal Entity'));
        fireEvent.click(screen.getByRole('button', { name: /add reference/i }));
        type(screen.getByPlaceholderText('e.g. LegacyCRM'), 'CRM');
        type(screen.getByPlaceholderText('e.g. CUST-123'), 'C-1');
        submit();
        await waitFor(() => expect(createMock).toHaveBeenCalled());
        expect(createMock.mock.calls[0][0]).toEqual({
            '@type': 'Organization',
            tradingName: 'Acme',
            isLegalEntity: false,
            organizationType: 'LLC',
            externalReferences: [{ externalSystemId: 'CRM', externalReference: 'C-1' }],
        });
    });

    const individual: Individual = {
        id: 'p1', '@type': 'Individual', status: 'Active', givenName: 'John', familyName: 'Doe',
        middleName: 'M', birthDate: '1990-01-01', gender: 'male',
        contactMediums: [], identifications: [],
    };
    const organization: Organization = {
        id: 'o1', '@type': 'Organization', status: 'Active', tradingName: 'Globex', isLegalEntity: true,
        organizationType: 'Inc', contactMediums: [], identifications: [],
    };

    it('edit Individual without sub-resources', async () => {
        setup(individual);
        renderEdit('p1');
        submit();
        await waitFor(() => expect(updateMock).toHaveBeenCalled());
        expect(updateMock.mock.calls[0][0]).toEqual({
            id: 'p1', '@type': 'Individual', givenName: 'John', familyName: 'Doe',
            middleName: 'M', birthDate: '1990-01-01', gender: 'male',
        });
        expect(mockNavigate).toHaveBeenCalledWith('/parties');
    });

    it('edit Individual with every sub-resource keeps them as loaded (ids included)', async () => {
        setup({ ...individual, ...subResources });
        renderEdit('p1');
        submit();
        await waitFor(() => expect(updateMock).toHaveBeenCalled());
        expect(updateMock.mock.calls[0][0]).toEqual({
            id: 'p1', '@type': 'Individual', givenName: 'John', familyName: 'Doe',
            middleName: 'M', birthDate: '1990-01-01', gender: 'male',
            ...subResources,
        });
    });

    it('edit Organization without sub-resources', async () => {
        setup(organization);
        renderEdit('o1');
        submit();
        await waitFor(() => expect(updateMock).toHaveBeenCalled());
        expect(updateMock.mock.calls[0][0]).toEqual({
            id: 'o1', '@type': 'Organization', tradingName: 'Globex', isLegalEntity: true, organizationType: 'Inc',
        });
    });

    it('edit Organization with every sub-resource keeps them as loaded (ids included)', async () => {
        setup({ ...organization, ...subResources });
        renderEdit('o1');
        submit();
        await waitFor(() => expect(updateMock).toHaveBeenCalled());
        expect(updateMock.mock.calls[0][0]).toEqual({
            id: 'o1', '@type': 'Organization', tradingName: 'Globex', isLegalEntity: true, organizationType: 'Inc',
            ...subResources,
        });
    });
});
