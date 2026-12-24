import { useQuery } from '@tanstack/react-query';
import { apiClient } from '../../api/client';
import type { Product, ProductPage } from './types';

export const MY_PRODUCTS_KEY = 'my-products';
export const PRODUCTS_PAGE_SIZE = 20;

export interface ProductPaging {
    offset: number;
    limit: number;
}

async function fetchMyProducts({ offset, limit }: ProductPaging): Promise<ProductPage> {
    const response = await apiClient.get<Product[]>('/api/me/products', { params: { offset, limit } });
    const count = Number(response.headers?.['x-result-count']);
    return {
        products: response.data,
        total: response.headers?.['x-result-count'] !== undefined && Number.isFinite(count) ? count : undefined,
    };
}

/** The signed-in customer's products, one page at a time. */
export function useMyProducts(paging: ProductPaging) {
    return useQuery({
        queryKey: [MY_PRODUCTS_KEY, paging.offset, paging.limit],
        queryFn: () => fetchMyProducts(paging),
    });
}
