import { useCallback, useEffect, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { apiClient } from '../../api/client';
import type {
    QualificationRequest,
    QualificationResult,
    CartItemRequest,
    AddCartItemResponse,
    Cart,
    CartWire,
    OrderWire,
    OneTimePrice,
    PriceWire,
    CheckoutRequest,
    SagaStatusResponse
} from './types';
import type { PaymentConfig } from './payment/types';

// UC-01: Qualification API
export const checkQualification = async (request: QualificationRequest): Promise<QualificationResult> => {
    const { data } = await apiClient.post<QualificationResult>('/api/qualification/check', request);
    return data;
};

// UC-02: Cart API
export const addCartItem = async (request: CartItemRequest): Promise<AddCartItemResponse> => {
    const { data } = await apiClient.post<AddCartItemResponse>('/api/cart/items', request);
    return data;
};

const finite = (n: unknown): number | undefined => (typeof n === 'number' && Number.isFinite(n) ? n : undefined);

const positive = (n: number | undefined): n is number => n !== undefined && n > 0;

/**
 * The one-time fee of a cart total (`amount` is the gross) or of an item (gross = net + tax, the net being
 * the line's netAmount or else the unit fee): undefined when there is no positive fee. The fee keeps its
 * own currency, defaulting to the cart's.
 */
const oneTimeOf = (prices: PriceWire[] | undefined, currency: string): OneTimePrice | undefined => {
    const entry = prices?.find((p) => p.priceType === 'oneTime');
    if (!entry) return undefined;
    const netAmount = finite(entry.netAmount);
    const taxAmount = finite(entry.taxAmount);
    const amount = finite(entry.amount) ?? (finite(netAmount ?? entry.unitPrice) ?? 0) + (taxAmount ?? 0);
    if (!positive(amount)) return undefined;
    return { amount, netAmount, taxAmount, taxRate: finite(entry.taxRate), currency: entry.currency ?? currency };
};

/**
 * Maps the cart service's reply to the screens' Cart. The gross total is totalPriceAmount (what
 * checkout pays), so the total shown and the payment amount are one field. A missing net, tax or
 * rate stays undefined (inline pricing may send zeros or nothing): the screens decide what to show.
 */
export const normalizeCart = (raw: CartWire): Cart => {
    const currency = raw.totalPriceCurrency ?? '';
    return {
        id: raw.id,
        status: raw.status ?? 'Active',
        currency,
        totalPrice: finite(raw.totalPriceAmount) ?? 0,
        netAmount: finite(raw.totalNetAmount),
        taxAmount: finite(raw.totalTaxAmount),
        taxRate: finite(raw.taxRate),
        oneTime: oneTimeOf(raw.cartTotalPrice, currency),
        items: (raw.items ?? []).map((item) => {
            // The reply always carries items[].price as {amount, currency}; a bare item is shown as 0.
            const priced = item.price;
            return {
                id: item.id,
                offeringId: item.offeringId,
                quantity: item.quantity,
                name: item.name,
                price: finite(priced?.amount) ?? 0,
                currency: priced?.currency ?? currency,
                oneTime: oneTimeOf(item.itemPrice, currency),
                taxRate: finite(item.itemPrice?.find((p) => p.priceType === 'recurring')?.taxRate),
            };
        }),
    };
};

// GET of an unknown cart answers null (the BFF passes the service's reply through): keep that as null.
export const getCart = async (cartId: string): Promise<Cart | null> => {
    const { data } = await apiClient.get<CartWire | null>(`/api/cart/${cartId}`);
    return data ? normalizeCart(data) : null;
};

/**
 * Maps a productOrder to the Cart the summary components show: the recurring entry of orderTotalPrice
 * is the monthly total (gross amount, net, tax, rate) and the oneTime entry the fee. An order stored
 * without orderTotalPrice shows the sum of its items' prices as the total.
 */
export const normalizeOrder = (raw: OrderWire): Cart => {
    const totals = raw.orderTotalPrice ?? [];
    const recurring = totals.find((p) => p.priceType === 'recurring');
    const items = raw.productOrderItem ?? [];
    const cart = normalizeCart({
        id: raw.id,
        totalPriceAmount: recurring
            ? recurring.amount
            : items.reduce((sum, i) => sum + (finite(i.price?.amount) ?? 0) * i.quantity, 0),
        totalNetAmount: recurring?.netAmount,
        totalTaxAmount: recurring?.taxAmount,
        taxRate: recurring?.taxRate,
        totalPriceCurrency: recurring?.currency ?? items[0]?.price?.currency,
        cartTotalPrice: totals,
        items,
    });
    return { ...cart, state: raw.state };
};

/** The caller's own order: the BFF answers 404 for an unknown order and for another customer's. */
export const getOrder = async (orderId: string): Promise<Cart> => {
    const { data } = await apiClient.get<OrderWire>(`/api/me/orders/${encodeURIComponent(orderId)}`);
    return normalizeOrder(data);
};

/** What the BFF answers a cancel with: the order and its new state. */
export interface OrderCancelled {
    id: string;
    state: string;
}

/**
 * Cancels the caller's own order. The BFF answers 404 for an unknown order and for another customer's, and 409
 * with the reason in `error` when the order can no longer be cancelled (fulfilled, installed, or a termination).
 */
export const cancelOrder = async (orderId: string): Promise<OrderCancelled> => {
    const { data } = await apiClient.post<OrderCancelled>(`/api/me/orders/${encodeURIComponent(orderId)}/cancel`);
    return data;
};

export const removeCartItem = async (cartId: string, itemId: string): Promise<void> => {
    await apiClient.delete(`/api/cart/${cartId}/items/${itemId}`);
};

// UC-03: Checkout/Saga API
export const checkout = async (request: CheckoutRequest): Promise<{ sagaId: string }> => {
    const { data } = await apiClient.post<{ sagaId: string }>('/api/orders/checkout', request);
    return data;
};

/** Which payment provider's hosted capture to load, and its publishable key (BFF GET /api/payment/config). */
export const getPaymentConfig = async (): Promise<PaymentConfig> => {
    const { data } = await apiClient.get<PaymentConfig>('/api/payment/config');
    return data;
};

export const getSagaStatus = async (sagaId: string): Promise<SagaStatusResponse> => {
    const { data } = await apiClient.get<SagaStatusResponse>(`/api/orders/saga/${sagaId}`);
    return data;
};

// --- Hooks ---

export const useCheckQualification = () => {
    return useMutation<QualificationResult, Error, QualificationRequest>({
        mutationFn: checkQualification,
    });
};

// How often a cart in status Pricing is refetched. evt.cart.session.priced does not reach the browser
// (the BFF's /ws/events binds only catalog, order saga, qualification and cart add-failed events), so polling is the way
// the pricing state clears. The browser smoke reads this constant from this file's source: keep the
// `export const CART_PRICING_POLL_INTERVAL_MS = <number>;` form.
export const CART_PRICING_POLL_INTERVAL_MS = 2000;

// How long a cart may stay in Pricing before the poll stops and the screens offer a Retry (the
// Pricing service is probably down). A fetch error also stops the poll: the page shows the error.
export const CART_PRICING_TIMEOUT_MS = 30_000;

export const useCart = (cartId?: string) => {
    const [gaveUp, setGaveUp] = useState(false);
    const query = useQuery({
        queryKey: ['cart', cartId],
        queryFn: () => getCart(cartId!),
        enabled: !!cartId,
        refetchInterval: (q) =>
            q.state.data?.status === 'Pricing' && !q.state.error && !gaveUp ? CART_PRICING_POLL_INTERVAL_MS : false,
    });
    const pricing = query.data?.status === 'Pricing';
    useEffect(() => {
        if (!pricing || gaveUp) return;
        const timer = setTimeout(() => setGaveUp(true), CART_PRICING_TIMEOUT_MS);
        return () => clearTimeout(timer);
    }, [pricing, gaveUp]);
    // A cart that leaves Pricing starts the next Pricing episode with a fresh budget.
    useEffect(() => {
        if (!pricing) return;
        return () => setGaveUp(false);
    }, [pricing]);
    const { refetch } = query;
    const retryPricing = useCallback(() => {
        setGaveUp(false);
        void refetch();
    }, [refetch]);
    return { ...query, pricingTimedOut: pricing && gaveUp, retryPricing };
};

export const useOrder = (orderId?: string) =>
    useQuery({
        queryKey: ['order', orderId],
        queryFn: () => getOrder(orderId!),
        enabled: !!orderId,
        // An order never changes once placed, and a 404 (not yours / route off) is not worth retrying.
        retry: (failureCount, error) =>
            (error as { response?: { status?: number } }).response?.status !== 404 && failureCount < 2,
    });

/** Cancels the order, then refetches it so the page shows its new state. */
export const useCancelOrder = (orderId: string) => {
    const queryClient = useQueryClient();
    return useMutation({
        mutationFn: () => cancelOrder(orderId),
        onSuccess: () => queryClient.invalidateQueries({ queryKey: ['order', orderId] }),
    });
};

export const useAddCartItem = () => {
    return useMutation({
        mutationFn: addCartItem,
    });
};

export const useRemoveCartItem = () => {
    return useMutation({
        mutationFn: ({ cartId, itemId }: { cartId: string; itemId: string }) => removeCartItem(cartId, itemId),
    });
};

export const usePaymentConfig = () =>
    useQuery({
        queryKey: ['payment-config'],
        queryFn: getPaymentConfig,
        // The deployment's config: stable while the page is open.
        staleTime: Infinity,
        retry: 1,
    });

export const useCheckout = () => {
    return useMutation({
        mutationFn: checkout,
    });
};

// The BFF returns 202 before POCV has created the saga, so the first polls may
// legitimately get a 404; keep retrying those for a while before giving up.
const SAGA_NOT_FOUND_RETRIES = 10;
// Poll interval for a pending saga. The browser smoke (smoke/run.mjs) reads this constant from
// this file's source to size its "no polling after a terminal status" wait: keep the
// `export const SAGA_POLL_INTERVAL_MS = <number>;` form.
export const SAGA_POLL_INTERVAL_MS = 3000;

const DEFAULT_RETRIES = 3;

const errorStatus = (error: unknown): number | undefined =>
    (error as { response?: { status?: number } } | null | undefined)?.response?.status;

export const shouldRetrySagaStatus = (failureCount: number, error: unknown): boolean => {
    const status = errorStatus(error);
    // A 400 means the BFF refused the saga id itself (not a uuid); it never becomes valid.
    if (status === 400) return false;
    return failureCount < (status === 404 ? SAGA_NOT_FOUND_RETRIES : DEFAULT_RETRIES);
};

export const useSagaStatus = (sagaId?: string) => {
    return useQuery({
        queryKey: ['sagaStatus', sagaId],
        queryFn: () => getSagaStatus(sagaId!),
        enabled: !!sagaId,
        retry: shouldRetrySagaStatus,
        retryDelay: 1000,
        refetchInterval: (query) => {
            if (errorStatus(query.state.error) === 400) return false;
            const status = query.state.data?.status;
            return status === 'COMPLETED' || status === 'FAILED' || status === 'TIMED_OUT' ? false : SAGA_POLL_INTERVAL_MS;
        },
    });
};
