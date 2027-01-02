import type { AxiosAdapter, AxiosResponse, InternalAxiosRequestConfig } from 'axios';
import { apiClient } from '../src/api/client';

// Stories must not depend on the BFF (Storybook is served statically and also run as vitest
// browser tests; neither has a backend). apiClient is axios, which talks XHR rather than fetch, so
// instead of a fetch decorator the shared client gets a mock adapter: known GET paths answer from the fixtures below, anything else
// is logged as an error and rejected with a 404, so a story that needs a new mock shows up loudly
// instead of hitting a missing backend.
//
// Add a fixture here when a story renders a component that calls the API.
const storyCart = (status: string, totals: Record<string, number>, unit = 79.9, extraItems: unknown[] = [], unitRate?: number) => ({
    id: 'story-cart',
    status,
    totalPriceCurrency: 'EUR',
    ...totals,
    items: [{ id: 'i1', offeringId: 'off-1', name: 'Fibre 500', quantity: 1, price: { amount: unit, currency: 'EUR' },
        ...(unitRate === undefined ? {} : { itemPrice: [{ priceType: 'recurring', taxRate: unitRate }] }) }, ...extraItems],
});

const fixtures: Record<string, unknown> = {
    // CategoryPicker calls useCategories() even when a story passes `categories` explicitly.
    '/api/categories': [],
    // The cart service's reply shape (totalPriceAmount is the gross), one cart per CartPage story.
    '/api/cart/story-priced': storyCart('Active', { totalPriceAmount: 95.88, totalNetAmount: 79.9, totalTaxAmount: 15.98, taxRate: 0.2 }),
    '/api/cart/story-mixed-rates': storyCart('Active', { totalPriceAmount: 98.98, totalNetAmount: 89.9, totalTaxAmount: 9.08, taxRate: 0.1 }, 79.9, [
        { id: 'i2', offeringId: 'off-2', name: 'Reduced-rate add-on', quantity: 1, price: { amount: 10, currency: 'EUR' }, itemPrice: [{ priceType: 'recurring', taxRate: 0.09 }] },
    ], 0.2),
    '/api/cart/story-no-tax': storyCart('Active', { totalPriceAmount: 79.9, totalNetAmount: 79.9, totalTaxAmount: 0, taxRate: 0 }),
    '/api/cart/story-pricing': storyCart('Pricing', { totalPriceAmount: 0, totalNetAmount: 0, totalTaxAmount: 0, taxRate: 0 }, 0),
};

const respond = (config: InternalAxiosRequestConfig, status: number, data: unknown): AxiosResponse => ({
    data,
    status,
    statusText: status === 200 ? 'OK' : 'Not Found',
    headers: {},
    config,
});

export const mockAdapter: AxiosAdapter = async (config) => {
    const method = (config.method ?? 'get').toLowerCase();
    const path = (config.url ?? '').split('?')[0];
    if (method === 'get' && path in fixtures) {
        return respond(config, 200, fixtures[path]);
    }
    console.error(`[storybook] unmocked API request: ${method.toUpperCase()} ${path}; add a fixture to .storybook/mockApi.ts`);
    const response = respond(config, 404, { message: 'unmocked in Storybook' });
    throw Object.assign(new Error('Request failed with status code 404'), { isAxiosError: true, config, response });
};

export const installMockApi = () => {
    apiClient.defaults.adapter = mockAdapter;
};
