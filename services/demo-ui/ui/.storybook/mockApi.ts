import type { AxiosAdapter, AxiosResponse, InternalAxiosRequestConfig } from 'axios';
import { apiClient } from '../src/api/client';

// Stories must not depend on the BFF (Storybook is served statically and also run as vitest
// browser tests; neither has a backend). apiClient is axios, which talks XHR rather than fetch, so
// instead of a fetch decorator the shared client gets a mock adapter: known GET paths answer from the fixtures below, anything else
// is logged as an error and rejected with a 404, so a story that needs a new mock shows up loudly
// instead of hitting a missing backend.
//
// Add a fixture here when a story renders a component that calls the API.
const fixtures: Record<string, unknown> = {
    // CategoryPicker calls useCategories() even when a story passes `categories` explicitly.
    '/api/categories': [],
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
