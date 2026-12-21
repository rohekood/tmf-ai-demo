/** Server body fields that carry a human-readable reason, in order of preference. */
const BODY_FIELDS = ['error', 'message', 'reason', 'detail'] as const;

const asText = (value: unknown): string | undefined =>
    typeof value === 'string' && value.trim() !== '' ? value.trim() : undefined;

/**
 * The text to show when a create/update fails: the server's own reason when the response body
 * carries one (a plain string, or an `error`/`message`/`reason`/`detail` field), otherwise the
 * caller's generic `fallback`. Axios' own "Request failed with status code 500" is not a reason.
 */
export function saveErrorMessage(err: unknown, fallback: string): string {
    const data = (err as { response?: { data?: unknown } } | null)?.response?.data;
    const direct = asText(data);
    if (direct) return direct;
    if (data && typeof data === 'object') {
        for (const field of BODY_FIELDS) {
            const text = asText((data as Record<string, unknown>)[field]);
            if (text) return text;
        }
    }
    return fallback;
}
