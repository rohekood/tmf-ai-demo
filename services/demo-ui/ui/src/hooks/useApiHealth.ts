import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useRef } from 'react';
import { getRuntimeConfig } from '../config/runtime';

export type ApiHealthState = 'checking' | 'online' | 'offline';

/** How often the BFF is probed. Background tabs are not polled (refetchIntervalInBackground is off). */
export const API_HEALTH_POLL_INTERVAL_MS = 10_000;
/** Consecutive failed probes before the API is reported offline: one dropped probe is not an outage. */
export const API_HEALTH_FAILURE_THRESHOLD = 2;
/** A probe that has not answered by then counts as failed. */
export const API_HEALTH_TIMEOUT_MS = 5_000;

export const API_HEALTH_QUERY_KEY = ['api-health'] as const;

/**
 * Probes the BFF readiness route (GET /readyz: 200 "ok" while its broker connection is up, 503
 * otherwise). The route is public, so this deliberately bypasses the authenticated axios client: no
 * bearer token is attached and a 401 can never start the login redirect. The body is checked as well
 * as the status because a host without the route (e.g. `yarn dev`) answers with the SPA fallback page.
 */
async function probe(signal: AbortSignal): Promise<boolean> {
    try {
        const response = await fetch(`${getRuntimeConfig().apiUrl}/readyz`, {
            credentials: 'omit',
            cache: 'no-store',
            signal: AbortSignal.any([signal, AbortSignal.timeout(API_HEALTH_TIMEOUT_MS)]),
        });
        return response.ok && (await response.text()).trim() === 'ok';
    } catch {
        return false;
    }
}

/** Reports whether the API answers: 'checking' until the first probe settles, then 'online' or 'offline'. */
export function useApiHealth(): ApiHealthState {
    const queryClient = useQueryClient();
    const failures = useRef(0);
    const { data } = useQuery<ApiHealthState>({
        queryKey: API_HEALTH_QUERY_KEY,
        queryFn: async ({ signal }) => {
            if (await probe(signal)) {
                failures.current = 0;
                return 'online';
            }
            failures.current += 1;
            if (failures.current >= API_HEALTH_FAILURE_THRESHOLD) return 'offline';
            // Below the threshold the last verdict stands.
            return queryClient.getQueryData<ApiHealthState>(API_HEALTH_QUERY_KEY) ?? 'checking';
        },
        retry: false,
        staleTime: 0,
        refetchInterval: API_HEALTH_POLL_INTERVAL_MS,
        refetchIntervalInBackground: false,
    });
    return data ?? 'checking';
}
