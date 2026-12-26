import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { createQueryWrapper } from '../../test/queryWrapper';
import InstallationStep, { InstallationStepView } from './InstallationStep';

vi.mock('../../api/client', () => ({
    apiClient: { get: vi.fn(), post: vi.fn() },
}));

import { apiClient } from '../../api/client';

const monAm = { startDateTime: '2026-12-28T08:00:00Z', endDateTime: '2026-12-28T10:00:00Z' };
const monPm = { startDateTime: '2026-12-28T10:00:00Z', endDateTime: '2026-12-28T12:00:00Z' };
const tueAm = { startDateTime: '2026-12-29T08:00:00Z', endDateTime: '2026-12-29T10:00:00Z' };
const booked = { id: 'a1', status: 'confirmed', ...monAm };

const conflict = (message: string) => Object.assign(new Error('409'), { response: { status: 409, data: { error: message } } });

function renderStep() {
    const { wrapper: Wrapper } = createQueryWrapper();
    return render(
        <Wrapper>
            <InstallationStep orderId="ord-1" />
        </Wrapper>,
    );
}

/** The BFF as the step sees it: the appointment read, the slot search and the booking. */
function bff(opts: { appointment?: unknown; slots?: unknown[][]; book?: () => Promise<unknown> } = {}) {
    const slotReplies = [...(opts.slots ?? [[monAm, monPm, tueAm]])];
    vi.mocked(apiClient.get).mockResolvedValue({ data: { appointment: opts.appointment ?? null } });
    vi.mocked(apiClient.post).mockImplementation(async (url: string) => {
        if (url.endsWith('/slots')) return { data: { slots: slotReplies.length > 1 ? slotReplies.shift() : slotReplies[0] } };
        return opts.book ? opts.book() : { data: { appointment: booked } };
    });
}

beforeEach(() => {
    vi.mocked(apiClient.get).mockReset();
    vi.mocked(apiClient.post).mockReset();
});

describe('InstallationStep', () => {
    it('shows a loading line while the appointment is read', async () => {
        vi.mocked(apiClient.get).mockReturnValue(new Promise(() => undefined));
        renderStep();
        expect(await screen.findByTestId('installation-loading')).toHaveTextContent(/checking your installation appointment/i);
    });

    it('stays out of the way when the appointment cannot be read', async () => {
        vi.mocked(apiClient.get).mockRejectedValue(new Error('404'));
        renderStep();
        expect(await screen.findByTestId('installation-unavailable')).toHaveTextContent(/not available right now/i);
        expect(screen.queryByRole('button')).not.toBeInTheDocument();
    });

    it('shows the booked appointment, in UTC, instead of the form', async () => {
        bff({ appointment: booked });
        renderStep();

        const card = await screen.findByTestId('installation-booked');
        expect(card).toHaveTextContent('Monday 28 December, 08:00-10:00 UTC');
        expect(card).toHaveTextContent('Status: confirmed');
        expect(screen.queryByRole('button', { name: /show free slots/i })).not.toBeInTheDocument();
    });

    it('offers the free slots grouped by day, and books the chosen one', async () => {
        const user = userEvent.setup();
        bff();
        renderStep();

        await user.type(await screen.findByLabelText('City'), 'Tallinn');
        await user.type(screen.getByLabelText('Postcode'), '10111');
        await user.click(screen.getByRole('button', { name: 'Show free slots' }));

        const slots = await screen.findByTestId('installation-slots');
        expect(apiClient.post).toHaveBeenCalledWith('/api/me/orders/ord-1/appointment/slots', { city: 'Tallinn', postcode: '10111' });
        const monday = within(within(slots).getByRole('group', { name: 'Monday 28 December' }));
        expect(monday.getAllByRole('radio').map((r) => r.parentElement?.textContent)).toEqual(['08:00-10:00 UTC', '10:00-12:00 UTC']);
        expect(within(slots).getByRole('group', { name: 'Tuesday 29 December' })).toBeInTheDocument();

        const book = screen.getByRole('button', { name: 'Book selected slot' });
        expect(book).toBeDisabled();
        await user.click(screen.getByLabelText('10:00-12:00 UTC'));
        expect(book).toBeEnabled();
        await user.click(book);

        expect(await screen.findByTestId('installation-booked')).toBeInTheDocument();
        expect(apiClient.post).toHaveBeenLastCalledWith('/api/me/orders/ord-1/appointment', { ...monPm, city: 'Tallinn', postcode: '10111' });
    });

    it('says so when no slot is free', async () => {
        const user = userEvent.setup();
        bff({ slots: [[]] });
        renderStep();

        await user.click(await screen.findByRole('button', { name: 'Show free slots' }));

        expect(await screen.findByTestId('installation-no-slots')).toHaveTextContent(/no free slots/i);
        expect(screen.queryByRole('button', { name: 'Book selected slot' })).not.toBeInTheDocument();
        expect(screen.getByRole('button', { name: 'Refresh free slots' })).toBeInTheDocument();
    });

    it('shows why a search failed, with the server reason when there is one', async () => {
        const user = userEvent.setup();
        bff();
        renderStep();
        await user.click(await screen.findByRole('button', { name: 'Show free slots' }));
        await screen.findByTestId('installation-slots');

        vi.mocked(apiClient.post).mockRejectedValueOnce(new Error('boom'));
        await user.click(screen.getByRole('button', { name: 'Refresh free slots' }));

        expect(await screen.findByRole('alert')).toHaveTextContent('The free slots could not be loaded. Try again.');
    });

    it('when the slot was taken meanwhile it says so, drops the choice and shows what is free now', async () => {
        const user = userEvent.setup();
        bff({
            slots: [[monAm, monPm], [monPm]],
            book: () => Promise.reject(conflict('That time slot is no longer available. Choose another.')),
        });
        renderStep();
        await user.click(await screen.findByRole('button', { name: 'Show free slots' }));
        await user.click(await screen.findByLabelText('08:00-10:00 UTC'));

        await user.click(screen.getByRole('button', { name: 'Book selected slot' }));

        expect(await screen.findByRole('alert')).toHaveTextContent('That time slot is no longer available. Choose another.');
        await waitFor(() => expect(screen.queryByLabelText('08:00-10:00 UTC')).not.toBeInTheDocument());
        expect(screen.getByLabelText('10:00-12:00 UTC')).not.toBeChecked();
        expect(screen.getByRole('button', { name: 'Book selected slot' })).toBeDisabled();
    });

    it('a booking that fails without a reason shows the generic text, and a new search clears it', async () => {
        const user = userEvent.setup();
        bff({ slots: [[monAm, monPm]], book: () => Promise.reject(new Error('boom')) });
        renderStep();
        await user.click(await screen.findByRole('button', { name: 'Show free slots' }));
        await user.click(await screen.findByLabelText('08:00-10:00 UTC'));
        await user.click(screen.getByRole('button', { name: 'Book selected slot' }));
        expect(await screen.findByRole('alert')).toHaveTextContent('The slot could not be booked. Try again.');

        await user.click(screen.getByRole('button', { name: 'Refresh free slots' }));
        await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument());
    });
});

describe('InstallationStepView', () => {
    const noop = () => undefined;
    const base = {
        appointment: null, unavailable: false, area: { city: '', postcode: '' }, onAreaChange: noop, slots: undefined,
        searching: false, onSearch: noop, selected: undefined, onSelect: noop, booking: false, onBook: noop,
    };

    it('hands the chosen slot to onBook and marks it as checked', async () => {
        const user = userEvent.setup();
        const onBook = vi.fn();
        render(<InstallationStepView {...base} slots={[monAm, monPm]} selected={monPm} onBook={onBook} />);

        expect(screen.getByLabelText('10:00-12:00 UTC')).toBeChecked();
        expect(screen.getByLabelText('08:00-10:00 UTC')).not.toBeChecked();
        await user.click(screen.getByRole('button', { name: 'Book selected slot' }));

        expect(onBook).toHaveBeenCalledExactlyOnceWith(monPm);
    });
});
