import { useQuery } from '@tanstack/react-query';
import { apiClient } from '../../api/client';
import type { LoyaltyAccount, Notification } from './types';

export const MY_NOTIFICATIONS_KEY = 'my-notifications';
export const MY_LOYALTY_KEY = 'my-loyalty';
export const NOTIFICATIONS_PAGE_SIZE = 20;

export interface NotificationPaging {
    offset: number;
    limit: number;
}

export interface NotificationsPage {
    /** Newest first (the service's order). */
    items: Notification[];
    /** Every notification of the customer (X-Total-Count); undefined when the service did not send it. */
    total: number | undefined;
}

/** The BFF answers 404 for the route itself while Customer Engagement is not deployed (off by default). */
export const isRouteOff = (error: unknown): boolean =>
    (error as { response?: { status?: number } } | null)?.response?.status === 404;

async function fetchNotifications({ offset, limit }: NotificationPaging): Promise<NotificationsPage> {
    const response = await apiClient.get<{ notifications: Notification[] }>('/api/me/notifications', { params: { offset, limit } });
    const total = Number(response.headers?.['x-total-count']);
    return { items: response.data.notifications, total: Number.isInteger(total) && total >= 0 ? total : undefined };
}

// A 404 means the route is off, not a blip: do not retry it.
const retry = (count: number, error: Error) => !isRouteOff(error) && count < 1;

/** The signed-in customer's notifications, one page at a time. */
export function useMyNotifications(paging: NotificationPaging, enabled = true) {
    return useQuery({
        queryKey: [MY_NOTIFICATIONS_KEY, paging.offset, paging.limit],
        queryFn: () => fetchNotifications(paging),
        enabled,
        retry,
    });
}

/** The signed-in customer's points account; `null` when they have none yet. */
export function useMyLoyaltyAccount(enabled = true) {
    return useQuery({
        queryKey: [MY_LOYALTY_KEY],
        queryFn: async (): Promise<LoyaltyAccount | null> => {
            const { data } = await apiClient.get<{ account: LoyaltyAccount | null }>('/api/me/loyalty');
            return data.account;
        },
        enabled,
        retry,
    });
}

/**
 * Whether the notifications route exists. Reuses the first-page query (same cache entry as the
 * page itself), so no extra request; true until a 404 proves the route is off.
 */
export function useMyNotificationsAvailable(enabled: boolean): boolean {
    const { error } = useMyNotifications({ offset: 0, limit: NOTIFICATIONS_PAGE_SIZE }, enabled);
    return !isRouteOff(error);
}
