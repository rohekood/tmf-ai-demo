/// <reference types="node" />
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, it, expect, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { createQueryWrapper } from '../../test/queryWrapper';
import { NotificationProvider } from '../../design-system/components/common/ToastProvider';
import QualifyPage from './QualifyPage';

// The session body the qualification service replies with for an address GIS reports as
// INVALID_ADDRESS, as the BFF forwards it (services/self-service/docs/contracts). The qualification
// usecase test and the BFF handler test assert the same file, so this page only shows the new
// constraint text while the backend still produces it unchanged. The real api hook and the
// axios-level client run; only the HTTP call is stubbed.

vi.mock('../../api/client', () => ({
    apiClient: { get: vi.fn(), post: vi.fn(), delete: vi.fn() },
}));

vi.mock('../../auth/context', () => ({
    useAuth: () => ({
        isAuthenticated: true,
        isLoading: false,
        enabled: true,
        loginWithRedirect: vi.fn(),
        logout: vi.fn(),
        getAccessTokenSilently: vi.fn(),
        user: undefined,
    }),
}));

vi.mock('../provisioning/useProvisioning', () => ({
    useProvisioning: () => ({ customerId: 'cust-1' }),
}));

import { apiClient } from '../../api/client';

const session = JSON.parse(
    readFileSync(resolve(process.cwd(), '../docs/contracts/qualification-session-invalid-address.json'), 'utf-8')
) as { id: string; status: string; qualifiedOffers: { constraints: string[] }[] };

describe('QualifyPage (qualification session contract)', () => {
    it('shows the constraint text of the shared fixture, not the outside-service-area one', async () => {
        const constraint = session.qualifiedOffers[0].constraints[0];
        expect(constraint).toBe('Address not recognised: check street, number, zip and city');
        // The BFF answers POST /api/qualification/check with {sessionId, status, qualifiedOffers}.
        vi.mocked(apiClient.post).mockResolvedValue({
            data: { sessionId: session.id, status: session.status, qualifiedOffers: session.qualifiedOffers },
        });
        const user = userEvent.setup();
        const { wrapper: Wrapper } = createQueryWrapper();
        render(
            <Wrapper><NotificationProvider><MemoryRouter><QualifyPage /></MemoryRouter></NotificationProvider></Wrapper>
        );

        await user.type(screen.getByLabelText(/Street/i), 'Main St');
        await user.type(screen.getByLabelText(/Number/i), '12');
        await user.type(screen.getByLabelText(/City/i), 'Berlin');
        await user.type(screen.getByLabelText(/ZIP/i), '00000');
        await user.click(screen.getByRole('button', { name: /Check Availability/i }));

        expect(await screen.findByText(constraint)).toBeInTheDocument();
        expect(screen.queryByText('Address outside service area')).not.toBeInTheDocument();
        expect(screen.getByRole('button', { name: /Add to Cart/i })).toBeDisabled();
        expect(apiClient.post).toHaveBeenCalledWith('/api/qualification/check', expect.objectContaining({ address: { street: 'Main St', number: '12', city: 'Berlin', zip: '00000' } }));
    });
});
