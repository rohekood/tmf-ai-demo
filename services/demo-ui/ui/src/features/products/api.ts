import { useQuery } from '@tanstack/react-query';
import { apiClient } from '../../api/client';
import type { Product } from './types';

export const MY_PRODUCTS_KEY = 'my-products';
export const PRODUCTS_PAGE_SIZE = 20;

export interface ProductPaging {
    offset: number;
    limit: number;
}

// Product Inventory's X-Result-Count is the size of the returned page, not the total number of
// products, so it cannot drive paging: the page infers "more" from a full page instead.
async function fetchMyProducts({ offset, limit }: ProductPaging): Promise<Product[]> {
    const response = await apiClient.get<Product[]>('/api/me/products', { params: { offset, limit } });
    return response.data;
}

/** The signed-in customer's products, one page at a time. */
export function useMyProducts(paging: ProductPaging) {
    return useQuery({
        queryKey: [MY_PRODUCTS_KEY, paging.offset, paging.limit],
        queryFn: () => fetchMyProducts(paging),
    });
}
