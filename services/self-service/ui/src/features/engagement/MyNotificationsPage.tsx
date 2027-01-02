import { useState } from 'react';
import { Bell } from 'lucide-react';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { EmptyState } from '../../components/state/EmptyState';
import { ErrorState } from '../../components/state/ErrorState';
import { LoadingState } from '../../components/state/LoadingState';
import { StatusBadge } from '../../components/StatusBadge/StatusBadge';
import type { BadgeTone } from '../../components/StatusBadge/tones';
import { Button } from '../../components/button/Button';
import { formatDateTime } from '../../lib/format';
import { isRouteOff, useMyLoyaltyAccount, useMyNotifications, NOTIFICATIONS_PAGE_SIZE } from './api';
import './MyNotificationsPage.css';

/** What a delivery state means to the customer, and the badge tone that goes with it. */
const STATE_LABEL: Record<string, { label: string; tone: BadgeTone }> = {
    completed: { label: 'Sent', tone: 'success' },
    inProgress: { label: 'Sending', tone: 'info' },
    initial: { label: 'Queued', tone: 'warning' },
    failed: { label: 'Not delivered', tone: 'danger' },
};

export default function MyNotificationsPage() {
    const [offset, setOffset] = useState(0);
    const { data, isLoading, error, refetch } = useMyNotifications({ offset, limit: NOTIFICATIONS_PAGE_SIZE });
    const loyalty = useMyLoyaltyAccount();

    const items = data?.items ?? [];
    const total = data?.total;
    // Exact when the service reports the total; otherwise a full page is the only "more" signal.
    const hasNext = total === undefined ? items.length === NOTIFICATIONS_PAGE_SIZE : offset + items.length < total;
    const unavailable = isRouteOff(error);
    const points = loyalty.data?.balance;

    return (
        <div className="my-notifications-page">
            <PageHeader title="Notifications and points" subtitle="The messages we sent you about your orders and bills, and your loyalty points" />
            <section className="card my-notifications-points" aria-labelledby="my-points-heading">
                <h2 id="my-points-heading" className="my-notifications-points__label">Points balance</h2>
                {loyalty.isLoading ? (
                    <p className="my-notifications-muted" role="status">Loading points...</p>
                ) : loyalty.error ? (
                    <p className="my-notifications-muted" role="alert">Your points balance could not be loaded.</p>
                ) : (
                    <>
                        <p className="my-notifications-points__value" data-testid="points-balance">
                            {(points?.amount ?? 0).toLocaleString('en-IE')} {points?.amount === 1 ? 'point' : 'points'}
                        </p>
                        <p className="my-notifications-muted">
                            {loyalty.data ? `Updated ${formatDateTime(loyalty.data.lastUpdate, '-')}` : 'You earn points when an order you placed completes.'}
                        </p>
                    </>
                )}
            </section>

            <section aria-labelledby="my-notifications-heading">
                <h2 id="my-notifications-heading" className="my-notifications-points__label">Notifications</h2>
                {isLoading ? (
                    <LoadingState subject="notifications" variant="card" />
                ) : unavailable ? (
                    <EmptyState
                        icon={<Bell size={48} />}
                        title="Notifications are not available yet."
                        description="Your notifications cannot be shown until customer engagement is switched on for this environment."
                    />
                ) : error ? (
                    <ErrorState subject="notifications" error={error} mapNotFound={false} onRetry={() => void refetch()} />
                ) : items.length === 0 ? (
                    offset > 0 ? (
                        <EmptyState
                            icon={<Bell size={48} />}
                            title="No more notifications."
                            action={<Button variant="secondary" onClick={() => setOffset(0)}>Back to the first page</Button>}
                        />
                    ) : (
                        <EmptyState
                            icon={<Bell size={48} />}
                            title="You have no notifications yet."
                            description="We message you when an order you placed changes."
                        />
                    )
                ) : (
                    <ul className="my-notifications-list">
                        {items.map((n) => {
                            const state = STATE_LABEL[n.state] ?? { label: n.state, tone: 'neutral' as const };
                            return (
                                <li key={n.id} className="card my-notifications-item" data-testid="notification">
                                    <div className="my-notifications-item__head">
                                        <span className="my-notifications-item__subject">{n.subject}</span>
                                        <StatusBadge status={n.state} tone={state.tone}>{state.label}</StatusBadge>
                                    </div>
                                    <p>{n.content}</p>
                                    <p className="my-notifications-muted">{formatDateTime(n.sendTime ?? n.createdDate, '-')}</p>
                                </li>
                            );
                        })}
                    </ul>
                )}
                {(offset > 0 || hasNext) && !isLoading && !error && (
                    <nav className="my-notifications-paging" aria-label="Notifications pages">
                        <Button variant="secondary" disabled={offset === 0} onClick={() => setOffset(Math.max(0, offset - NOTIFICATIONS_PAGE_SIZE))}>
                            Previous
                        </Button>
                        <span className="my-notifications-muted">
                            Page {offset / NOTIFICATIONS_PAGE_SIZE + 1}
                            {total !== undefined && ` of ${Math.max(1, Math.ceil(total / NOTIFICATIONS_PAGE_SIZE))} (${total} in total)`}
                        </span>
                        <Button variant="secondary" disabled={!hasNext} onClick={() => setOffset(offset + NOTIFICATIONS_PAGE_SIZE)}>
                            Next
                        </Button>
                    </nav>
                )}
            </section>
        </div>
    );
}
