import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach } from 'vitest';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import PartyFormPage from './PartyFormPage';
import * as api from './api';
import type { Organization } from './types';

const mockNavigate = vi.fn();
vi.mock('react-router-dom', async () => {
    const actual = await vi.importActual<typeof import('react-router-dom')>('react-router-dom');
    return { ...actual, useNavigate: () => mockNavigate };
});

// Stub PartyPicker so related-party selection can be driven.
vi.mock('./components/PartyPicker', () => ({
    default: ({ onChange }: { onChange: (p: unknown) => void }) => (
        <div>
            <button type="button" onClick={() => onChange({ id: 'rel-1', '@type': 'Organization', tradingName: 'RelOrg' })}>rp-pick</button>
            <button type="button" onClick={() => onChange(null)}>rp-clear</button>
        </div>
    ),
}));

vi.mock('./api', async () => {
    const actual = await vi.importActual('./api');
    return {
        ...actual,
        useParty: vi.fn(),
        useCreateParty: vi.fn(),
        useUpdateParty: vi.fn(),
    };
});

function setup(createMock = vi.fn(), updateMock = vi.fn(), party: unknown = undefined, isPending = false) {
    vi.mocked(api.useParty).mockReturnValue({ data: party, isLoading: false } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
    vi.mocked(api.useCreateParty).mockReturnValue({ mutateAsync: createMock, isPending } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
    vi.mocked(api.useUpdateParty).mockReturnValue({ mutateAsync: updateMock, isPending: false } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
}

const renderNew = () =>
    render(
        <MemoryRouter initialEntries={['/parties/new']}>
            <Routes>
                <Route path="/parties/new" element={<PartyFormPage />} />
            </Routes>
        </MemoryRouter>
    );

const renderEdit = (id = 'p1') =>
    render(
        <MemoryRouter initialEntries={[`/parties/${id}/edit`]}>
            <Routes>
                <Route path="/parties/:id/edit" element={<PartyFormPage />} />
            </Routes>
        </MemoryRouter>
    );

const submit = () => fireEvent.submit(document.getElementById('party-form')!);

beforeEach(() => mockNavigate.mockClear());

describe('PartyFormPage repeatable sections', () => {
    it('creates an Individual with every sub-resource populated', async () => {
        const createMock = vi.fn().mockResolvedValue({});
        setup(createMock);
        renderNew();

        fireEvent.change(screen.getByLabelText('Given Name *'), { target: { value: 'John' } });
        fireEvent.change(screen.getByLabelText('Family Name *'), { target: { value: 'Doe' } });
        fireEvent.change(screen.getByLabelText('Gender'), { target: { value: 'male' } });

        // Contact medium
        fireEvent.click(screen.getByRole('button', { name: /add contact/i }));
        fireEvent.change(screen.getByDisplayValue('Email'), { target: { value: 'phone' } });
        fireEvent.change(screen.getByPlaceholderText('+1234567890'), { target: { value: '+372 1234' } });

        // Identification
        fireEvent.click(screen.getByRole('button', { name: /add id/i }));
        fireEvent.change(screen.getByPlaceholderText('e.g., Passport, SSN'), { target: { value: 'Passport' } });
        fireEvent.change(screen.getByPlaceholderText('ID number'), { target: { value: 'X123' } });

        // External reference
        fireEvent.click(screen.getByRole('button', { name: /add reference/i }));
        fireEvent.change(screen.getByPlaceholderText('e.g. LegacyCRM'), { target: { value: 'CRM' } });
        fireEvent.change(screen.getByPlaceholderText('e.g. CUST-123'), { target: { value: 'C-1' } });

        // Attachment
        fireEvent.click(screen.getByRole('button', { name: /add attachment/i }));
        fireEvent.change(screen.getByPlaceholderText('Document Name'), { target: { value: 'Doc' } });
        fireEvent.change(screen.getByPlaceholderText('https://...'), { target: { value: 'http://x' } });
        fireEvent.change(screen.getByPlaceholderText('application/pdf'), { target: { value: 'application/pdf' } });

        // Related party
        fireEvent.click(screen.getByRole('button', { name: /add relationship/i }));
        fireEvent.click(screen.getByText('rp-pick'));
        fireEvent.change(screen.getByPlaceholderText('e.g. Employee, Next of Kin'), { target: { value: 'Employee' } });
        fireEvent.change(screen.getByPlaceholderText('read, write'), { target: { value: 'read, write' } });

        submit();

        await waitFor(() => expect(createMock).toHaveBeenCalled());
        expect(createMock).toHaveBeenCalledWith(expect.objectContaining({
            '@type': 'Individual',
            givenName: 'John',
            gender: 'male',
            contactMediums: [expect.objectContaining({ mediumType: 'phone', value: '+372 1234' })],
            identifications: [expect.objectContaining({ identificationType: 'Passport', identificationId: 'X123' })],
            externalReferences: [expect.objectContaining({ externalSystemId: 'CRM', externalReference: 'C-1' })],
            attachments: [expect.objectContaining({ name: 'Doc', url: 'http://x', mimeType: 'application/pdf' })],
            relatedParties: [expect.objectContaining({ relatedPartyId: 'rel-1', role: 'Employee', permissions: ['read', 'write'] })],
        }));
        expect(mockNavigate).toHaveBeenCalledWith('/parties');
    });

    it('clears a related party selection', () => {
        setup();
        renderNew();
        fireEvent.click(screen.getByRole('button', { name: /add relationship/i }));
        fireEvent.click(screen.getByText('rp-pick'));
        fireEvent.click(screen.getByText('rp-clear'));
        // role input still present (item not removed)
        expect(screen.getByPlaceholderText('e.g. Employee, Next of Kin')).toBeInTheDocument();
    });

    it('removes an item from every section', () => {
        setup();
        renderNew();
        const adds = [/add contact/i, /add id/i, /add exemption/i, /add reference/i, /add attachment/i, /add relationship/i];
        const buttons = Array.from(document.querySelectorAll<HTMLElement>('button'));
        adds.forEach((re) => fireEvent.click(buttons.find((b) => re.test(b.textContent ?? ''))!));

        // Every section now has a delete (danger icon) button; remove them all.
        // Plain DOM queries: repeated getAllByRole('button') over the whole form is
        // slow (accessibility-tree computation) and made this test flaky under coverage load.
        const dangerButtons = () => Array.from(document.querySelectorAll<HTMLElement>('button.btn-icon--danger'));
        expect(dangerButtons().length).toBe(6);
        while (dangerButtons().length > 0) {
            fireEvent.click(dangerButtons()[0]);
        }

        expect(screen.getByText('No contact mediums added')).toBeInTheDocument();
        expect(screen.getByText('No identifications added')).toBeInTheDocument();
        expect(screen.getByText('No tax exemptions added')).toBeInTheDocument();
        expect(screen.getByText('No external references added')).toBeInTheDocument();
        expect(screen.getByText('No attachments added')).toBeInTheDocument();
        expect(screen.getByText('No related parties added')).toBeInTheDocument();
    });

    it('creates an Organization with a tax exemption and edited start date', async () => {
        const createMock = vi.fn().mockResolvedValue({});
        setup(createMock);
        renderNew();

        fireEvent.click(screen.getByRole('radio', { name: /Organization/i }));
        fireEvent.change(screen.getByLabelText('Trading Name *'), { target: { value: 'Acme' } });
        fireEvent.change(screen.getByPlaceholderText('e.g., LLC, Inc, GmbH'), { target: { value: 'LLC' } });
        fireEvent.click(screen.getByLabelText('Legal Entity')); // toggle off

        fireEvent.click(screen.getByRole('button', { name: /add exemption/i }));
        fireEvent.change(screen.getByPlaceholderText('Certificate #'), { target: { value: 'CERT-1' } });
        fireEvent.change(screen.getByPlaceholderText('Issuing Jurisdiction'), { target: { value: 'Estonia' } });
        // The only date input present in Organization mode is the tax exemption start date.
        fireEvent.change(document.querySelector('input[type="date"]')!, { target: { value: '2026-06-14' } });

        submit();

        await waitFor(() => expect(createMock).toHaveBeenCalled());
        const payload = createMock.mock.calls[0][0];
        expect(payload['@type']).toBe('Organization');
        expect(payload.tradingName).toBe('Acme');
        expect(payload.organizationType).toBe('LLC');
        expect(payload.isLegalEntity).toBe(false);
        expect(payload.taxExemptions[0].certificateNumber).toBe('CERT-1');
        expect(payload.taxExemptions[0].validFor.startDateTime).toContain('2026-06-1');
    });

    it('updates an existing Organization (edit mode) and shows the server error on failure, then clears it', async () => {
        const updateMock = vi
            .fn()
            .mockRejectedValueOnce({ response: { status: 400, data: { error: 'Party is archived' } } })
            .mockResolvedValueOnce({});
        const org: Organization = {
            id: 'org-1',
            '@type': 'Organization',
            tradingName: 'Globex',
            isLegalEntity: true,
            organizationType: 'Inc',
            status: 'Active',
            contactMediums: [{ id: 'c1', mediumType: 'email', preferred: true, value: 'a@b.c' }],
            identifications: [],
        };
        setup(vi.fn(), updateMock, org);
        renderEdit('org-1');

        expect(screen.getByDisplayValue('Globex')).toBeInTheDocument();
        submit();
        expect(await screen.findByRole('alert')).toHaveTextContent('Party is archived');
        expect(screen.getByDisplayValue('Globex')).toBeInTheDocument();
        expect(updateMock).toHaveBeenCalledWith(expect.objectContaining({ id: 'org-1', '@type': 'Organization' }));
        expect(mockNavigate).not.toHaveBeenCalled();

        submit();
        await waitFor(() => expect(mockNavigate).toHaveBeenCalledWith('/parties'));
        expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    });

    it('shows a generic message when the party save fails without server text', async () => {
        setup(vi.fn().mockRejectedValue(new Error('boom')), vi.fn());
        renderNew();
        submit();
        expect(await screen.findByRole('alert')).toHaveTextContent('Failed to save party.');
    });

    it('handles an Individual edit party with undefined sub-resource arrays', () => {
        const ind = {
            id: 'pi', '@type': 'Individual', givenName: 'A', familyName: 'B', status: 'Active',
        };
        setup(vi.fn(), vi.fn(), ind);
        renderEdit('pi');
        // All sections fall back to empty arrays -> empty-state text shown.
        expect(screen.getByText('No contact mediums added')).toBeInTheDocument();
        expect(screen.getByText('No attachments added')).toBeInTheDocument();
    });

    it('updates an Individual with all sub-resources populated', async () => {
        const updateMock = vi.fn().mockResolvedValue({});
        const ind = {
            id: 'pf', '@type': 'Individual', givenName: 'A', familyName: 'B', status: 'Active',
            contactMediums: [{ id: 'c1', mediumType: 'email', preferred: true, value: 'a@b.c' }],
            identifications: [{ id: 'i1', identificationType: 'SSN', identificationId: '1' }],
            taxExemptions: [{ id: 't1', certificateNumber: 'C', issuingJurisdiction: 'J' }],
            externalReferences: [{ id: 'e1', externalSystemId: 'S', externalReference: 'R' }],
            attachments: [{ id: 'a1', ownerId: 'pf', name: 'N', mimeType: 'application/pdf', attachmentType: 'Document', refType: 'S3', refId: 'javascript:legacy' }],
            relatedParties: [{ id: 'r1', role: 'x', relatedPartyId: 'rp' }],
        };
        setup(vi.fn(), updateMock, ind);
        renderEdit('pf');

        // Edit the tax-exemption date (validFor was undefined -> covers the {} fallback).
        const dateInputs = document.querySelectorAll('input[type="date"]');
        fireEvent.change(dateInputs[dateInputs.length - 1], { target: { value: '2026-06-14' } });
        submit();

        await waitFor(() => expect(updateMock).toHaveBeenCalled());
        expect(updateMock).toHaveBeenCalledWith(expect.objectContaining({
            id: 'pf',
            contactMediums: expect.any(Array),
            identifications: expect.any(Array),
            taxExemptions: expect.any(Array),
            externalReferences: expect.any(Array),
            attachments: expect.any(Array),
            relatedParties: expect.any(Array),
        }));
    });

    // The server's attachment (attachmentType/refType/refId, no url) is resent exactly as received,
    // including a legacy refId the current rules would reject, so the API's echo rule applies.
    it('resends an unmodified existing attachment exactly as received, without a url', async () => {
        const updateMock = vi.fn().mockResolvedValue({});
        const stored = {
            id: 'a1', ownerId: 'pf', name: 'N', mimeType: 'application/pdf', attachmentType: 'Document',
            refType: 'S3', refId: 'javascript:legacy', createdAt: '2026-01-01T00:00:00Z', updatedAt: '2026-01-02T00:00:00Z',
        };
        setup(vi.fn(), updateMock, { id: 'pf', '@type': 'Individual', givenName: 'A', familyName: 'B', status: 'Active', attachments: [stored] });
        renderEdit('pf');
        submit();
        await waitFor(() => expect(updateMock).toHaveBeenCalled());
        const sent = updateMock.mock.calls[0][0].attachments;
        expect(sent).toEqual([stored]);
        expect(sent[0]).not.toHaveProperty('url');
    });

    it('shows an empty attachment type for a stored attachment that has none', () => {
        const stored = { id: 'a1', ownerId: 'pf', name: 'N', mimeType: 'text/plain', refType: 'Internal', refId: 'r' };
        setup(vi.fn(), vi.fn(), { id: 'pf', '@type': 'Individual', givenName: 'A', familyName: 'B', status: 'Active', attachments: [stored] });
        renderEdit('pf');
        expect(screen.getByLabelText('Attachment Type')).toHaveValue('');
    });

    it('edits the attachment type of a new attachment', async () => {
        const createMock = vi.fn().mockResolvedValue({});
        setup(createMock);
        renderNew();
        fireEvent.change(screen.getByLabelText('Given Name *'), { target: { value: 'J' } });
        fireEvent.change(screen.getByLabelText('Family Name *'), { target: { value: 'D' } });
        fireEvent.click(screen.getByRole('button', { name: /add attachment/i }));
        expect(screen.getByLabelText('Attachment Type')).toHaveValue('Document');
        fireEvent.change(screen.getByLabelText('Attachment Type'), { target: { value: 'Invoice' } });
        fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'inv' } });
        fireEvent.change(screen.getByLabelText('URL *'), { target: { value: 'https://example.com/inv.pdf' } });
        submit();
        await waitFor(() => expect(createMock).toHaveBeenCalled());
        expect(createMock.mock.calls[0][0].attachments).toEqual([expect.objectContaining({ name: 'inv', attachmentType: 'Invoice' })]);
    });

    it('does not submit a new attachment without a url and announces the error on the field', async () => {
        const createMock = vi.fn().mockResolvedValue({});
        setup(createMock);
        renderNew();
        fireEvent.change(screen.getByLabelText('Given Name *'), { target: { value: 'J' } });
        fireEvent.change(screen.getByLabelText('Family Name *'), { target: { value: 'D' } });
        fireEvent.click(screen.getByRole('button', { name: /add attachment/i }));
        const url = screen.getByLabelText('URL *');
        expect(url).toHaveAttribute('aria-required', 'true');
        expect(url).not.toHaveAttribute('aria-invalid', 'true');
        submit();

        const alert = await screen.findByRole('alert');
        expect(alert).toHaveTextContent('Enter a URL for this attachment.');
        expect(url).toHaveAttribute('aria-invalid', 'true');
        expect(url).toHaveAttribute('aria-describedby', alert.id);
        expect(url).toHaveFocus();
        expect(createMock).not.toHaveBeenCalled();

        // A blank (whitespace) url is still missing; typing a url clears the error and submits.
        fireEvent.change(url, { target: { value: '   ' } });
        expect(screen.queryByRole('alert')).not.toBeInTheDocument();
        submit();
        expect(await screen.findByRole('alert')).toBeInTheDocument();
        fireEvent.change(url, { target: { value: 'https://example.com/a.pdf' } });
        expect(screen.queryByRole('alert')).not.toBeInTheDocument();
        expect(url).not.toHaveAttribute('aria-invalid', 'true');
        submit();
        await waitFor(() => expect(createMock).toHaveBeenCalled());
    });

    it('only flags the attachments that lack a url, and clears the flags when one is removed', async () => {
        const createMock = vi.fn().mockResolvedValue({});
        setup(createMock);
        renderNew();
        fireEvent.change(screen.getByLabelText('Given Name *'), { target: { value: 'J' } });
        fireEvent.change(screen.getByLabelText('Family Name *'), { target: { value: 'D' } });
        fireEvent.click(screen.getByRole('button', { name: /add attachment/i }));
        fireEvent.click(screen.getByRole('button', { name: /add attachment/i }));
        fireEvent.change(screen.getAllByLabelText('URL *')[0], { target: { value: 'https://example.com/a.pdf' } });
        submit();
        expect(await screen.findAllByRole('alert')).toHaveLength(1);
        expect(screen.getAllByLabelText('URL *')[1]).toHaveAttribute('aria-invalid', 'true');
        fireEvent.click(screen.getByRole('button', { name: 'Remove attachment 2' }));
        expect(screen.queryByRole('alert')).not.toBeInTheDocument();
        expect(createMock).not.toHaveBeenCalled();
    });

    // The server rejects a url for an attachment it already stores, so the field is read-only
    // and shows the stored reference; the attachment is resent as received.
    it('shows the url of a stored attachment read-only and never requires one', async () => {
        const updateMock = vi.fn().mockResolvedValue({});
        const stored = { id: 'a1', ownerId: 'pf', name: 'N', mimeType: 'text/plain', attachmentType: 'Doc', refType: 'S3', refId: 'https://example.com/stored.pdf' };
        setup(vi.fn(), updateMock, { id: 'pf', '@type': 'Individual', givenName: 'A', familyName: 'B', status: 'Active', attachments: [stored] });
        renderEdit('pf');
        const url = screen.getByLabelText('URL');
        expect(url).toHaveAttribute('readonly');
        // Styled through an opt-in modifier, not a bare input[readonly] selector.
        expect(url).toHaveClass('input--fixed');
        expect(url).toHaveValue('https://example.com/stored.pdf');
        expect(url).toHaveAttribute('aria-required', 'false');
        submit();
        await waitFor(() => expect(updateMock).toHaveBeenCalled());
        expect(updateMock.mock.calls[0][0].attachments).toEqual([stored]);
    });

    it('explains why a stored attachment url is read-only and links the hint to the input', () => {
        const stored = { id: 'a1', ownerId: 'pf', name: 'N', mimeType: 'text/plain', attachmentType: 'Doc', refType: 'S3', refId: 'https://example.com/stored.pdf' };
        setup(vi.fn(), vi.fn(), { id: 'pf', '@type': 'Individual', givenName: 'A', familyName: 'B', status: 'Active', attachments: [stored] });
        renderEdit('pf');
        const url = screen.getByLabelText('URL');
        const hint = screen.getByText(/cannot be changed/i);
        expect(hint).toHaveClass('field-hint');
        expect(hint).toHaveTextContent(/remove the attachment and add a new one/i);
        expect(url).toHaveAttribute('aria-describedby', hint.id);
    });

    it('shows no read-only hint for a new attachment, whose url is editable', () => {
        setup(vi.fn());
        renderNew();
        fireEvent.click(screen.getByRole('button', { name: /Add Attachment/i }));
        const url = screen.getByLabelText('URL *');
        expect(url).not.toHaveAttribute('readonly');
        expect(url).not.toHaveClass('input--fixed');
        expect(url).not.toHaveAttribute('aria-describedby');
        expect(screen.queryByText(/cannot be changed/i)).not.toBeInTheDocument();
    });

    it('creates an Organization with all sub-resources populated', async () => {
        const createMock = vi.fn().mockResolvedValue({});
        setup(createMock);
        renderNew();
        fireEvent.click(screen.getByRole('radio', { name: /Organization/i }));
        fireEvent.change(screen.getByLabelText('Trading Name *'), { target: { value: 'Acme' } });

        fireEvent.click(screen.getByRole('button', { name: /add contact/i }));
        fireEvent.change(screen.getByPlaceholderText('email@example.com'), { target: { value: 'a@b.c' } });
        fireEvent.click(screen.getByRole('button', { name: /add id/i }));
        fireEvent.click(screen.getByRole('button', { name: /add exemption/i }));
        fireEvent.click(screen.getByRole('button', { name: /add reference/i }));
        fireEvent.click(screen.getByRole('button', { name: /add attachment/i }));
        fireEvent.change(screen.getByLabelText('URL *'), { target: { value: 'https://example.com/d.pdf' } });
        fireEvent.click(screen.getByRole('button', { name: /add relationship/i }));
        submit();

        await waitFor(() => expect(createMock).toHaveBeenCalled());
        const payload = createMock.mock.calls[0][0];
        expect(payload.contactMediums).toHaveLength(1);
        expect(payload.identifications).toHaveLength(1);
        expect(payload.taxExemptions).toHaveLength(1);
        expect(payload.externalReferences).toHaveLength(1);
        expect(payload.attachments).toEqual([{ name: '', mimeType: '', url: 'https://example.com/d.pdf', attachmentType: 'Document' }]);
        expect(payload.relatedParties).toHaveLength(1);
    });

    it('disables the submit button while pending', () => {
        setup(vi.fn(), vi.fn(), undefined, true);
        renderNew();
        expect(screen.getByRole('button', { name: /create party/i })).toBeDisabled();
    });

    it('shows a loading state while the party loads in edit mode', () => {
        vi.mocked(api.useParty).mockReturnValue({ data: undefined, isLoading: true } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
        vi.mocked(api.useCreateParty).mockReturnValue({ mutateAsync: vi.fn(), isPending: false } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
        vi.mocked(api.useUpdateParty).mockReturnValue({ mutateAsync: vi.fn(), isPending: false } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
        renderEdit('p9');
        expect(screen.getByText('Loading party...')).toBeInTheDocument();
    });
});
