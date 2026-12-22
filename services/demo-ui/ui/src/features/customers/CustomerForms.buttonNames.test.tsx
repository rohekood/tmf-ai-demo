import { render, screen, fireEvent } from '@testing-library/react';
import { describe, it, expect, vi } from 'vitest';
import { MemoryRouter } from 'react-router-dom';
import CustomerEditForm from './CustomerEditForm';
import CustomerOnboardPage from './CustomerOnboardPage';
import * as api from './api';
import { NotificationProvider } from '../../design-system/components/common/ToastProvider'

vi.mock('../parties/components/PartyPicker', () => ({ default: () => <div /> }));
vi.mock('./components/RelatedPartiesForm', () => ({ default: () => <div /> }));
vi.mock('./api', async () => {
    const actual = await vi.importActual('./api');
    return { ...actual, useUpdateCustomer: vi.fn(), useOnboardCustomer: vi.fn() };
});

describe('customer forms icon-button accessible names', () => {
    it('names the account and consent remove buttons on the edit form', () => {
        vi.mocked(api.useUpdateCustomer).mockReturnValue({ mutateAsync: vi.fn(), isPending: false } as never);
        render(
            <MemoryRouter>
                <CustomerEditForm customer={{ id: 'c1', name: 'Acme', status: 'active', partyId: 'p1' } as never} />
            </MemoryRouter>
        );
        fireEvent.click(screen.getByRole('button', { name: /add account/i }));
        fireEvent.click(screen.getByRole('button', { name: /add account/i }));
        fireEvent.click(screen.getByRole('button', { name: /add consent/i }));
        expect(screen.getByRole('button', { name: 'Remove account 1' })).toBeInTheDocument();
        expect(screen.getByRole('button', { name: 'Remove account 2' })).toBeInTheDocument();
        expect(screen.getByRole('button', { name: 'Remove privacy consent 1' })).toBeInTheDocument();
    });

    it('names the account and consent remove buttons on the onboarding page', () => {
        vi.mocked(api.useOnboardCustomer).mockReturnValue({ mutateAsync: vi.fn(), isPending: false } as never);
        render(<MemoryRouter><NotificationProvider><CustomerOnboardPage /></NotificationProvider></MemoryRouter>);
        fireEvent.click(screen.getByRole('button', { name: 'Add Account' }));
        fireEvent.click(screen.getByRole('button', { name: 'Add Consent' }));
        expect(screen.getByRole('button', { name: 'Remove account 1' })).toBeInTheDocument();
        expect(screen.getByRole('button', { name: 'Remove privacy consent 1' })).toBeInTheDocument();
    });
});
