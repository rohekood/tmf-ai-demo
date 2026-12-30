import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { apiClient } from '../../api/client';
import type { Product } from './types';

export const MY_PRODUCTS_KEY = 'my-products';
export const PRODUCTS_PAGE_SIZE = 20;

export interface ProductPaging {
    offset: number;
    limit: number;
}

export interface ProductsPage {
    items: Product[];
    /** Every product of the customer (X-Total-Count); undefined when the service did not send it. */
    total: number | undefined;
}

/** The BFF answers 404 for the route itself while Product Inventory is not deployed (off by default). */
export const isRouteOff = (error: unknown): boolean =>
    (error as { response?: { status?: number } } | null)?.response?.status === 404;

async function fetchMyProducts({ offset, limit }: ProductPaging): Promise<ProductsPage> {
    const response = await apiClient.get<Product[]>('/api/me/products', { params: { offset, limit } });
    // TMF convention: X-Total-Count is every match, X-Result-Count only the size of this page.
    const total = Number(response.headers?.['x-total-count']);
    return { items: response.data, total: Number.isInteger(total) && total >= 0 ? total : undefined };
}

/** A fixed refetch interval in ms, off, or a function of the page last fetched (so it can stop once a condition is met). */
export type ProductsRefetch = number | false | ((page: ProductsPage | undefined) => number | false);

/** The signed-in customer's products, one page at a time. */
export function useMyProducts(paging: ProductPaging, enabled = true, refetchInterval: ProductsRefetch = false) {
    return useQuery({
        queryKey: [MY_PRODUCTS_KEY, paging.offset, paging.limit],
        queryFn: () => fetchMyProducts(paging),
        enabled,
        refetchInterval: typeof refetchInterval === 'function' ? (query) => refetchInterval(query.state.data) : refetchInterval,
        // A 404 means the route is off, not a blip: do not retry it.
        retry: (count, error) => !isRouteOff(error) && count < 1,
    });
}

/**
 * Whether the "My products" route exists. Reuses the first-page products query (same cache entry
 * as the page itself), so no extra request; true until a 404 proves the route is off.
 */
export function useMyProductsAvailable(enabled: boolean): boolean {
    const { error } = useMyProducts({ offset: 0, limit: PRODUCTS_PAGE_SIZE }, enabled);
    return !isRouteOff(error);
}

/** What the BFF answers an end-product request with: the product, the termination order and the state. */
export interface ProductTerminated {
    id: string;
    orderId: string;
    state: string;
}

/**
 * Ends the caller's own product. The BFF answers 404 for an unknown product and for another customer's, 409 with
 * the reason in `error` when the product cannot be ended (already ended, still being set up) and 501 when ending
 * products is switched off. Product Inventory marks the product terminated a moment after the 200.
 */
export const terminateProduct = async (productId: string): Promise<ProductTerminated> => {
    const { data } = await apiClient.post<ProductTerminated>(`/api/me/products/${encodeURIComponent(productId)}/terminate`);
    return data;
};

/** Ends a product, then refetches the products so the page shows its new state. */
export const useTerminateProduct = () => {
    const queryClient = useQueryClient();
    return useMutation({
        mutationFn: terminateProduct,
        onSuccess: () => queryClient.invalidateQueries({ queryKey: [MY_PRODUCTS_KEY] }),
    });
};
