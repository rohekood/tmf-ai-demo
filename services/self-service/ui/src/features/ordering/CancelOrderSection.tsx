import { useEffect, useRef } from 'react';
import { Button } from '../../components/button/Button';
import { useConfirm } from '../../components/dialogs/Confirm';
import { saveErrorMessage } from '../../lib/saveError';
import { useCancelOrder } from './api';
import './ordering.css';

const CANCEL_FAILED = 'We could not cancel your order. Try again, or contact support if it keeps failing.';

/**
 * The customer's way to cancel their own order: a button, a confirmation dialog saying what cancelling does
 * (the shared ConfirmDialog: focus moves into it and back, Escape and Cancel keep the order), then the result.
 * A refusal (the order is already being fulfilled or installed, or it ends a product) shows the server's reason
 * and leaves the order as it is. Account Payment refunds the checkout payment of a cancelled order in full (not bills already collected) (no fee, no partial
 * cancel); the text names no date or amount, because when the money shows is the bank's and a refund the
 * gateway refuses goes to an operator, not to this page.
 */
export default function CancelOrderSection({ orderId }: { orderId: string }) {
    const confirmAction = useConfirm();
    const cancel = useCancelOrder(orderId);
    const errorRef = useRef<HTMLDivElement>(null);

    // The dialog returns focus to the button; after a refusal the reason is what the user needs next.
    useEffect(() => {
        if (cancel.isError) errorRef.current?.focus();
    }, [cancel.isError]);

    const onCancelClick = async () => {
        const confirmed = await confirmAction({
            title: 'Cancel this order?',
            message:
                'The order will be cancelled and cannot be restarted: you would place a new order instead. ' +
                'The payment taken at checkout for this order is refunded in full to the payment method it was taken from. ' +
                'An order that is already being fulfilled or installed can no longer be cancelled.',
            confirmLabel: 'Cancel order',
            cancelLabel: 'Keep order',
            tone: 'danger',
        });
        if (confirmed) cancel.mutate();
    };

    return (
        <section className="card cancel-order" aria-labelledby="cancel-order-title" data-testid="cancel-order">
            <h2 className="section-title" id="cancel-order-title">Cancel this order</h2>
            <p className="field-hint">Changed your mind? You can cancel until the order is being fulfilled.</p>
            {cancel.isError && (
                <div className="alert alert-danger alert--stacked" role="alert" tabIndex={-1} ref={errorRef} data-testid="cancel-order-error">
                    {saveErrorMessage(cancel.error, CANCEL_FAILED)}
                </div>
            )}
            <Button variant="danger" onClick={() => void onCancelClick()} loading={cancel.isPending}>
                Cancel order
            </Button>
        </section>
    );
}
