import { useState } from 'react';
import { render, screen, fireEvent, act } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import PartyDetailPage from './PartyDetailPage';
import { __resetDeletionPollsForTests } from './useDeletionPolling';
import * as api from './api';
import { NotificationProvider } from '../../design-system/components/common/ToastProvider';
import { createQueryWrapper } from '../../test/queryWrapper';
import { advancePolling } from '../../test/advancePolling';;
import type { Individual, Organization } from './types';
import { ConfirmProvider } from '../../components/dialogs/ConfirmProvider'
import { acceptConfirm, cancelConfirm } from '../../test/confirmDialog'

const mockNavigate = vi.fn();
vi.mock('react-router-dom', async () => {
    const actual = await vi.importActual<typeof import('react-router-dom')>('react-router-dom');
    return { ...actual, useNavigate: () => mockNavigate };
});

const getMock = vi.fn();
vi.mock('../../api/client', () => ({ apiClient: { get: (...args: unknown[]) => getMock(...args) } }));

vi.mock('./api', async () => {
    const actual = await vi.importActual('./api');
    return { ...actual, useParty: vi.fn(), useDeleteParty: vi.fn() };
});

const individual: Individual = {
    id: 'p1', '@type': 'Individual', givenName: 'John', familyName: 'Doe',
    middleName: 'M', birthDate: '1990-01-15', gender: 'male', status: 'Active',
    contactMediums: [
        { id: 'c1', mediumType: 'email', value: 'john@example.com', preferred: true },
        { id: 'c2', mediumType: 'phone', value: '+372 1', preferred: false },
        { id: 'c3', mediumType: 'postal', preferred: false, street1: 'Main 1', city: 'Tallinn', country: 'EE' },
    ],
    identifications: [{ id: 'i1', identificationType: 'Passport', identificationId: 'X1', issuingAuthority: 'PPA' }],
    relatedParties: [{ id: 'r1', role: 'guardian', relatedPartyId: 'rp1', relatedPartyName: 'Jane', permissions: ['read', 'write'] }],
};

const organization: Organization = {
    id: 'p2', '@type': 'Organization', tradingName: 'Acme', isLegalEntity: false,
    organizationType: 'LLC', status: 'Active', contactMediums: [], identifications: [], relatedParties: [],
};

function mutateImpl(behavior: 'success' | 'error') {
    return (_id: string, opts: { onSuccess: () => void; onError: (e: Error) => void }) => {
        if (behavior === 'success') opts.onSuccess();
        else opts.onError(new Error('explode'));
    };
}

function setup(party: unknown, mutate: (...args: never[]) => void = vi.fn()) {
    vi.mocked(api.useParty).mockReturnValue({ data: party, isLoading: false, error: null } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
    vi.mocked(api.useDeleteParty).mockReturnValue({ mutate, isPending: false } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
}

const renderPage = (route = '/parties/p1') =>
    render(
        <MemoryRouter initialEntries={[route]}>
            <NotificationProvider>
                <Routes>
                    <Route path="/parties/:id" element={<ConfirmProvider><PartyDetailPage /></ConfirmProvider>} />
                </Routes>
            </NotificationProvider>
        </MemoryRouter>,
        { wrapper: createQueryWrapper().wrapper },
    );

/** The page sits under an app-level NotificationProvider that outlives it, like in the real app. */
function renderLeavablePage() {
    function Host() {
        const [shown, setShown] = useState(true);
        return (
            <MemoryRouter initialEntries={['/parties/p1']}>
                <NotificationProvider>
                    <button onClick={() => setShown(false)}>leave</button>
                    <button onClick={() => setShown(true)}>return</button>
                    {shown && (
                        <Routes>
                            <Route path="/parties/:id" element={<ConfirmProvider><PartyDetailPage /></ConfirmProvider>} />
                        </Routes>
                    )}
                </NotificationProvider>
            </MemoryRouter>
        );
    }
    render(<Host />, { wrapper: createQueryWrapper().wrapper });
    const leave = () => fireEvent.click(screen.getByText('leave'));
    leave.back = () => fireEvent.click(screen.getByText('return'));
    return leave;
}

beforeEach(() => {
    mockNavigate.mockClear();
    getMock.mockReset();
});

describe('PartyDetailPage rendering branches', () => {
    it('renders all Individual detail branches', () => {
        setup(individual);
        renderPage();
        expect(screen.getByText('15 Jan 1990')).toBeInTheDocument(); // birth date, en-IE
        expect(screen.getByText('male')).toBeInTheDocument();
        expect(screen.getByText('+372 1')).toBeInTheDocument();
        expect(screen.getByText('Main 1, Tallinn, EE')).toBeInTheDocument();
        expect(screen.getByText('Issued by: PPA')).toBeInTheDocument();
        expect(screen.getByText('Jane')).toBeInTheDocument();
        expect(screen.getByText(/read, write/)).toBeInTheDocument();
    });

    it('renders Organization detail branches', () => {
        setup(organization);
        renderPage('/parties/p2');
        expect(screen.getAllByText('Acme').length).toBeGreaterThan(0);
        expect(screen.getByText('No')).toBeInTheDocument(); // legal entity false
        expect(screen.getByText('LLC')).toBeInTheDocument();
    });

    it('renders an error state', () => {
        vi.mocked(api.useParty).mockReturnValue({ data: undefined, isLoading: false, error: new Error('nope') } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
        vi.mocked(api.useDeleteParty).mockReturnValue({ mutate: vi.fn(), isPending: false } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
        renderPage();
        expect(screen.getByText('Could not load party. Please try again.')).toBeInTheDocument();
    });
});

describe('PartyDetailPage deletion polling', () => {
    beforeEach(() => vi.useFakeTimers());
    afterEach(() => {
        vi.useRealTimers();
        __resetDeletionPollsForTests();
    });

    it('navigates away once the party reports Deleted', async () => {
        getMock.mockResolvedValue({ data: { status: 'Deleted' } });
        setup(individual, mutateImpl('success'));
        renderPage();

        fireEvent.click(screen.getByRole('button', { name: /delete/i }));
        await acceptConfirm();
        await advancePolling(600);
        expect(mockNavigate).toHaveBeenCalledWith('/parties');
    });

    it('stays on the page when the party is still Active', async () => {
        getMock.mockResolvedValue({ data: { status: 'Active' } });
        setup(individual, mutateImpl('success'));
        renderPage();

        fireEvent.click(screen.getByRole('button', { name: /delete/i }));
        await acceptConfirm();
        await advancePolling(600);
        expect(mockNavigate).not.toHaveBeenCalled();
    });

    it('keeps polling while DeletionPending then resolves', async () => {
        getMock
            .mockResolvedValueOnce({ data: { status: 'DeletionPending' } })
            .mockResolvedValueOnce({ data: { status: 'Deleted' } });
        setup(individual, mutateImpl('success'));
        renderPage();

        fireEvent.click(screen.getByRole('button', { name: /delete/i }));
        await acceptConfirm();
        await advancePolling(600); // first poll -> DeletionPending
        await advancePolling(1010); // second poll -> Deleted (the interval runs from when the first result landed)
        expect(mockNavigate).toHaveBeenCalledWith('/parties');
    });

    it('navigates for an unexpected status', async () => {
        getMock.mockResolvedValue({ data: { status: 'Archived' } });
        setup(individual, mutateImpl('success'));
        renderPage();
        fireEvent.click(screen.getByRole('button', { name: /delete/i }));
        await acceptConfirm();
        await advancePolling(600);
        expect(mockNavigate).toHaveBeenCalledWith('/parties');
    });

    it('treats a 404 as a successful deletion', async () => {
        getMock.mockRejectedValue({ response: { status: 404 } });
        setup(individual, mutateImpl('success'));
        renderPage();
        fireEvent.click(screen.getByRole('button', { name: /delete/i }));
        await acceptConfirm();
        await advancePolling(600);
        expect(mockNavigate).toHaveBeenCalledWith('/parties');
    });

    it('logs and surfaces a non-404 status-check error', async () => {
        const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
        getMock.mockRejectedValue(new Error('network'));
        setup(individual, mutateImpl('success'));
        renderPage();
        fireEvent.click(screen.getByRole('button', { name: /delete/i }));
        await acceptConfirm();
        await advancePolling(600);
        expect(errorSpy).toHaveBeenCalledWith('Error checking status', expect.any(Error));
        expect(mockNavigate).not.toHaveBeenCalled();
        errorSpy.mockRestore();
    });

    it('times out after repeated DeletionPending polls', async () => {
        getMock.mockResolvedValue({ data: { status: 'DeletionPending' } });
        setup(individual, mutateImpl('success'));
        renderPage();
        fireEvent.click(screen.getByRole('button', { name: /delete/i }));
        await acceptConfirm();
        await advancePolling(600);
        for (let i = 0; i < 17; i++) {
            await advancePolling(1000);
        }
        expect(mockNavigate).toHaveBeenCalledWith('/parties');
    });

    it('does not navigate after leaving mid-poll, but the outcome toast still arrives', async () => {
        getMock.mockResolvedValueOnce({ data: { status: 'DeletionPending' } });
        getMock.mockResolvedValue({ data: { status: 'Deleted' } });
        setup(individual, mutateImpl('success'));
        const leave = renderLeavablePage();
        fireEvent.click(screen.getByRole('button', { name: /delete/i }));
        await acceptConfirm();
        await advancePolling(600);
        expect(getMock).toHaveBeenCalledTimes(1);
        leave();
        expect(screen.queryByRole('button', { name: /delete/i })).not.toBeInTheDocument();
        await advancePolling(2000);
        expect(getMock).toHaveBeenCalledTimes(2);
        expect(screen.getByText('Party deleted successfully')).toBeInTheDocument();
        expect(mockNavigate).not.toHaveBeenCalled();
    });

    it('shows the delete as pending when the page is reopened mid-poll, so no second DELETE is sent', async () => {
        getMock.mockResolvedValueOnce({ data: { status: 'DeletionPending' } });
        getMock.mockResolvedValue({ data: { status: 'DeletionPending' } });
        const mutate = vi.fn(mutateImpl('success'));
        setup(individual, mutate);
        const leave = renderLeavablePage();
        fireEvent.click(screen.getByRole('button', { name: /delete/i }));
        await acceptConfirm();
        await advancePolling(600);
        leave();
        act(() => leave.back());
        expect(screen.getByRole('button', { name: /delete/i })).toBeDisabled();
        fireEvent.click(screen.getByRole('button', { name: /delete/i }));
        expect(mutate).toHaveBeenCalledTimes(1);
        getMock.mockResolvedValue({ data: { status: 'Active' } });
        await advancePolling(2000);
        expect(screen.getByRole('button', { name: /delete/i })).not.toBeDisabled();
    });

    it('leaving during the initial delay still checks once and toasts, without navigating', async () => {
        getMock.mockResolvedValue({ data: { status: 'Deleted' } });
        setup(individual, mutateImpl('success'));
        const leave = renderLeavablePage();
        fireEvent.click(screen.getByRole('button', { name: /delete/i }));
        await acceptConfirm();
        act(() => leave());
        await advancePolling(5000);
        expect(getMock).toHaveBeenCalledTimes(1);
        expect(screen.getByText('Party deleted successfully')).toBeInTheDocument();
        expect(mockNavigate).not.toHaveBeenCalled();
    });

    it('declining the confirm starts no polling', async () => {
        setup(individual, mutateImpl('success'));
        renderPage();
        fireEvent.click(screen.getByRole('button', { name: /delete/i }));
        await cancelConfirm();
        await advancePolling(5000);
        expect(getMock).not.toHaveBeenCalled();
        expect(mockNavigate).not.toHaveBeenCalled();
    });

    it('disables the Delete button while the status is being polled and re-enables it after Active', async () => {
        getMock.mockResolvedValue({ data: { status: 'DeletionPending' } });
        setup(individual, mutateImpl('success'));
        renderPage();
        fireEvent.click(screen.getByRole('button', { name: /delete/i }));
        await acceptConfirm();
        expect(screen.getByRole('button', { name: /delete/i })).toBeDisabled();
        getMock.mockResolvedValue({ data: { status: 'Active' } });
        await advancePolling(1600);
        expect(screen.getByRole('button', { name: /delete/i })).not.toBeDisabled();
        expect(mockNavigate).not.toHaveBeenCalled();
    });

    it('surfaces a delete mutation error', async () => {
        setup(individual, mutateImpl('error'));
        renderPage();
        fireEvent.click(screen.getByRole('button', { name: /delete/i }));
        await acceptConfirm();
        // onError path runs synchronously; no polling expected
        expect(getMock).not.toHaveBeenCalled();
        expect(mockNavigate).not.toHaveBeenCalled();
    });

    const failWith = (err: unknown) => (_id: string, opts: { onError: (e: unknown) => void }) => opts.onError(err);

    it("shows the BFF's 409 reason when the party has linked customers", async () => {
        const err = Object.assign(new Error('Request failed with status code 409'), {
            response: { status: 409, data: { error: 'party has 2 linked customers', correlationId: 'c1' } },
        });
        setup(individual, failWith(err));
        renderPage();
        fireEvent.click(screen.getByRole('button', { name: /delete/i }));
        await acceptConfirm();
        expect(screen.getByText('party has 2 linked customers')).toBeInTheDocument();
        expect(screen.queryByText(/Request failed with status code/)).not.toBeInTheDocument();
    });

    it('falls back to a linked-customers message on a 409 without a body reason', async () => {
        const err = Object.assign(new Error('Request failed with status code 409'), { response: { status: 409, data: '' } });
        setup(individual, failWith(err));
        renderPage();
        fireEvent.click(screen.getByRole('button', { name: /delete/i }));
        await acceptConfirm();
        expect(screen.getByText('Cannot delete: party has linked customers.')).toBeInTheDocument();
    });

    it('falls back to friendly text for other failures without a body reason', async () => {
        setup(individual, failWith(new Error('Network Error')));
        renderPage();
        fireEvent.click(screen.getByRole('button', { name: /delete/i }));
        await acceptConfirm();
        expect(screen.getByText('Could not delete the party. Check your internet connection and try again.')).toBeInTheDocument();
        expect(screen.queryByText(/Network Error/)).not.toBeInTheDocument();
    });
});
