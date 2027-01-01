import { useQuery } from '@tanstack/react-query';
import { apiClient } from '../../api/client';

export const MY_RECOMMENDATIONS_KEY = 'my-recommendations';

/** A TMF680 recommendation item as the BFF serves it (GET /api/me/recommendations). */
export interface Recommendation {
    id: string;
    priority: number;
    productOffering: { id: string; name: string };
    /** `up-sell` (a better version of what the customer has), `cross-sell` (something that goes with it) or `acquisition`. */
    recommendationType: string;
    reasonCode: string;
    /** The sentence to show the customer. */
    reason: string;
    recurringPrice?: { value: number; unit: string };
}

/**
 * The offers are advisory: the BFF already answers an empty list when the recommendation service
 * cannot answer, and a route that is off (404) or any other failure reads the same here, so a
 * recommendation problem never becomes an error on the page it sits on.
 */
export async function fetchMyRecommendations(): Promise<Recommendation[]> {
    try {
        const { data } = await apiClient.get<{ recommendations?: Recommendation[] }>('/api/me/recommendations');
        return data.recommendations ?? [];
    } catch {
        return [];
    }
}

/** The signed-in customer's recommended offers, best first. */
export function useMyRecommendations() {
    return useQuery({
        queryKey: [MY_RECOMMENDATIONS_KEY],
        queryFn: fetchMyRecommendations,
        staleTime: 60_000,
    });
}
