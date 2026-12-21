/** Server body fields that carry a human-readable reason, in order of preference. */
const BODY_FIELDS = ['error', 'message', 'reason', 'detail'] as const;

const MAX_LENGTH = 200;

const looksLikeHtml = (text: string): boolean => {
    const lower = text.toLowerCase();
    return lower.startsWith('<') || lower.includes('<html') || lower.includes('<!doctype');
};

/** Trimmed text when it is a short, non-HTML string; anything else is not a usable reason. */
const asText = (value: unknown): string | undefined => {
    if (typeof value !== 'string') return undefined;
    const text = value.trim();
    return text !== '' && text.length <= MAX_LENGTH && !looksLikeHtml(text) ? text : undefined;
};

/**
 * The text to show when a create/update fails: the server's own reason when the response body
 * carries one (a plain string, or an `error`/`message`/`reason`/`detail` field), otherwise the
 * caller's generic `fallback`. HTML (proxy error pages) and overlong strings are not shown. Axios' own "Request failed with status code 500" is not a reason.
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
