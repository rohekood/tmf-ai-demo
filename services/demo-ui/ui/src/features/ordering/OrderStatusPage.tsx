import { useEffect } from 'react';
import { useParams, useNavigate, Link } from 'react-router-dom';
import { useSagaStatus } from './api';
import { StatusBadge } from '../../components/StatusBadge/StatusBadge';
import { PageLoader } from '../../design-system/components/common/PageLoader';
import { useEventsWebSocket } from '../events/useEventsWebSocket';
import OrderStepTracker from './OrderStepTracker';
import './ordering.css';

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
            <PageLoader />
        );
    }

    if (error) return <div className="page"><div className="alert alert-danger">Error fetching status.</div></div>;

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
                    <div className="alert alert-danger" role="alert" style={{ marginTop: '1.5rem', display: 'block' }}>
                        <p style={{ fontWeight: 700 }}>Order timed out</p>
                        <p>We did not get an answer in time, so the order was cancelled. You can review your cart and try again.</p>
                        <Link to="/order/cart" className="btn-link" style={{ display: 'inline-block', marginTop: '0.75rem', color: 'inherit', textDecoration: 'underline' }}>
                            Modify Cart
                        </Link>
                    </div>
                )}

                {statusData?.status === 'FAILED' && (
                    <div className="alert alert-danger" style={{ marginTop: '1.5rem', display: 'block' }}>
                        <p style={{ fontWeight: 700 }}>Order processing failed</p>
                        <Link to="/order/cart" className="btn-link" style={{ display: 'inline-block', marginTop: '0.75rem', color: 'inherit', textDecoration: 'underline' }}>
                            Modify Cart
                        </Link>
                    </div>
                )}
            </div>
        </div>
    );
}
