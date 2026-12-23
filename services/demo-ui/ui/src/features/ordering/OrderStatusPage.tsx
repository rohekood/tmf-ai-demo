import { useEffect, type ReactNode } from 'react';
import { useParams, useNavigate } from 'react-router-dom';
import { useSagaStatus } from './api';
import { StatusBadge } from '../../components/StatusBadge/StatusBadge';
import { LoadingState } from '../../components/state/LoadingState';
import { ErrorState } from '../../components/state/ErrorState';
import { clearCartId, getCartId, removeQualifiedService } from './storage';
import { useEventsWebSocket } from '../events/useEventsWebSocket';
import OrderStepTracker from './OrderStepTracker';
import './ordering.css';
import { ButtonLink } from '../../components/button/Button';

// Danger alert for a terminal saga status, with the way back to the cart. role="alert" so
// assistive tech announces a terminal failure the moment it appears.
function TerminalAlert({ title, children }: { title: string; children?: ReactNode }) {
    return (
        <div className="alert alert-danger" role="alert" style={{ marginTop: '1.5rem', display: 'block' }}>
            <p style={{ fontWeight: 700 }}>{title}</p>
            {children}
            <ButtonLink variant="link" to="/order/cart" style={{ display: 'inline-block', marginTop: '0.75rem', color: 'inherit', textDecoration: 'underline' }}>
                Modify Cart
            </ButtonLink>
        </div>
    );
}

export default function OrderStatusPage() {
    const { sagaId } = useParams<{ sagaId: string }>();
    const navigate = useNavigate();

    const { data: statusData, isLoading, error, failureReason, refetch } = useSagaStatus(sagaId);

    // Live updates for logged-in users: an event of this page's saga (payload sagaId, as carried
    // by evt.order.saga.status.changed) on the user's /ws/events stream refetches the saga status
    // at once; events of the user's other orders or topics are ignored (no refetch storms). Polling (useSagaStatus) stays on as the fallback, and is the only
    // mechanism for anonymous users, for whom the hook never connects.
    const { events } = useEventsWebSocket();
    const latestEvent = events.find((e) => e.sagaId === sagaId);
    useEffect(() => {
        if (latestEvent) void refetch();
    }, [latestEvent, refetch]);

    // A fulfilled cart must not be re-ordered: POCV accepts a new saga for a cart once its
    // saga is COMPLETED, so forget the stored cart id (only if it is still this saga's cart,
    // not a newer one). FAILED / TIMED_OUT keep it so "Modify Cart" still shows the items.
    const completedCartId = statusData?.status === 'COMPLETED' ? statusData.cartId : undefined;
    useEffect(() => {
        if (completedCartId) removeQualifiedService(completedCartId);
        if (completedCartId && getCartId() === completedCartId) {
            clearCartId();
        }
    }, [completedCartId]);

    useEffect(() => {
        if (statusData?.status === 'COMPLETED' && statusData.orderId) {
            // Wait 2 seconds to show the completed state, then redirect
            const t = setTimeout(() => {
                navigate(`/order/confirmation/${statusData.orderId}`);
            }, 2000);
            return () => clearTimeout(t);
        }
    }, [statusData, navigate]);

    // The BFF accepts the checkout before POCV has created the saga, so the first polls
    // 404 and are retried (api.ts); say so instead of showing a blank loader.
    const notRegisteredYet =
        (failureReason as { response?: { status?: number } } | null | undefined)?.response?.status === 404;
    if (isLoading && !statusData) {
        return notRegisteredYet ? (
            <div className="page page--narrow">
                <div className="alert alert-info" role="status">Waiting for order to be registered</div>
            </div>
        ) : (
            <div className="page"><LoadingState subject="order status" /></div>
        );
    }

    if (error) {
        return (
            <div className="page page--narrow">
                <ErrorState subject="order status" error={error as Error} mapNotFound={false} onRetry={() => void refetch()}>
                    <ButtonLink variant="link" to="/order/cart">Back to Cart</ButtonLink>
                </ErrorState>
            </div>
        );
    }

    return (
        <div className="page page--narrow">
            <div style={{ textAlign: 'center' }}>
                <h1 className="page-title">Processing Order</h1>
                <p className="page-subtitle mono">Saga ID: {sagaId}</p>
                {statusData?.status && <StatusBadge status={statusData.status} />}
            </div>

            <div className="card">
                <OrderStepTracker sagaStatus={statusData?.status} currentStep={statusData?.currentStep} />

                {statusData?.status === 'COMPENSATING' && (
                    <div className="alert alert-warning" role="status" style={{ marginTop: '1.5rem', display: 'block' }}>
                        Order processing failed; rolling back the reservation.
                    </div>
                )}

                {statusData?.status === 'TIMED_OUT' && (
                    <TerminalAlert title="Order timed out">
                        <p>We could not confirm your order in time. Check your orders before trying again, then review your cart if you need to retry.</p>
                    </TerminalAlert>
                )}

                {statusData?.status === 'FAILED' && <TerminalAlert title="Order processing failed" />}
            </div>
        </div>
    );
}
