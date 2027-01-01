import { describe, it, expect, vi, beforeEach } from 'vitest';
import { act, fireEvent, render, screen } from '@testing-library/react';
import CancelOrderSection from './CancelOrderSection';
import * as api from './api';
import { ConfirmProvider } from '../../components/dialogs/ConfirmProvider';
import { acceptConfirm, findConfirmDialog } from '../../test/confirmDialog';

vi.mock('./api', () => ({ useCancelOrder: vi.fn() }));

const mutate = vi.fn();

function mockCancel(state: { isPending?: boolean; isError?: boolean; error?: unknown } = {}) {
    vi.mocked(api.useCancelOrder).mockReturnValue({ mutate, ...state } as unknown as ReturnType<typeof api.useCancelOrder>);
}

const renderSection = () => render(<ConfirmProvider><CancelOrderSection orderId="ord-1" /></ConfirmProvider>);

describe('CancelOrderSection', () => {
    beforeEach(() => {
        mutate.mockReset();
        mockCancel();
    });

    it('cancels the order named by the route, and nothing before the user confirms', async () => {
        renderSection();
        expect(api.useCancelOrder).toHaveBeenCalledWith('ord-1');
        fireEvent.click(screen.getByRole('button', { name: 'Cancel order' }));
        await findConfirmDialog();
        expect(mutate).not.toHaveBeenCalled();
        await acceptConfirm('Cancel order');
        expect(mutate).toHaveBeenCalledTimes(1);
    });

    it('keeps the order when the dialog is dismissed', async () => {
        renderSection();
        fireEvent.click(screen.getByRole('button', { name: 'Cancel order' }));
        await findConfirmDialog();
        await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Keep order' })); });
        expect(mutate).not.toHaveBeenCalled();
        await act(async () => {});
        expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    });

    it('can be dismissed with Escape too', async () => {
        renderSection();
        fireEvent.click(screen.getByRole('button', { name: 'Cancel order' }));
        const dialog = await findConfirmDialog();
        await act(async () => { fireEvent.keyDown(dialog, { key: 'Escape' }); });
        expect(mutate).not.toHaveBeenCalled();
    });

    it('explains what cancelling does without promising a refund timeline, and focuses the safe action', async () => {
        renderSection();
        fireEvent.click(screen.getByRole('button', { name: 'Cancel order' }));
        const dialog = await findConfirmDialog();
        expect(dialog).toHaveAccessibleName('Cancel this order?');
        const text = dialog.textContent ?? '';
        expect(text).toMatch(/cannot be restarted/i);
        expect(text).toMatch(/the payment taken at checkout for this order is refunded in full to the payment method it was taken from/i);
        expect(text).toMatch(/already being fulfilled or installed can no longer be cancelled/i);
        expect(text).not.toMatch(/\b(days?|hours?|weeks?|within|immediately)\b/i);
        expect(screen.getByRole('button', { name: 'Keep order' })).toHaveFocus();
    });

    it('shows the button busy while the cancel runs', () => {
        mockCancel({ isPending: true });
        renderSection();
        expect(screen.getByRole('button', { name: /Cancel order/ })).toBeDisabled();
    });

    it('shows the server reason of a refusal as an alert and moves focus to it', () => {
        mockCancel({ isError: true, error: { response: { status: 409, data: { error: 'This order can no longer be cancelled.', correlationId: 'x' } } } });
        renderSection();
        const alert = screen.getByRole('alert');
        expect(alert).toHaveTextContent('This order can no longer be cancelled.');
        expect(alert).toHaveFocus();
    });

    it('shows generic text when the failure has no usable reason', () => {
        mockCancel({ isError: true, error: new Error('Network Error') });
        renderSection();
        expect(screen.getByRole('alert')).toHaveTextContent(/could not cancel your order/i);
    });

    it('shows no alert before a failure', () => {
        renderSection();
        expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    });
});
