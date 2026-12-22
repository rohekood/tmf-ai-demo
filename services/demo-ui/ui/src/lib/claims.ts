// Auth0 claims are untyped at runtime (custom claims and misconfigured rules can
// yield numbers or objects), so UI code reads them through these helpers.

/** Returns the claim trimmed when it is a non-empty string, otherwise undefined. */
export function claimString(value: unknown): string | undefined {
    if (typeof value !== 'string') return undefined;
    const trimmed = value.trim();
    return trimmed === '' ? undefined : trimmed;
}

/** The first character to show in an avatar: name, then email, then 'U'. */
export function claimInitial(name: unknown, email: unknown): string {
    const source = claimString(name) ?? claimString(email);
    return source ? Array.from(source)[0].toUpperCase() : 'U';
}

const LOCAL_HOSTS = new Set(['localhost', '127.0.0.1', '[::1]']);

/** Parses a trimmed claim/URL string as an absolute URL, or undefined when malformed. */
function parseAbsoluteUrl(value: unknown): { raw: string; url: URL } | undefined {
    const raw = claimString(value);
    if (raw === undefined) return undefined;
    try {
        return { raw, url: new URL(raw) };
    } catch {
        return undefined;
    }
}

/**
 * A claim usable as an <img src>: an absolute https: URL, or http: only for a loopback
 * host (local dev). Everything else (javascript:, data:, vbscript:, relative, malformed)
 * yields undefined so callers fall back to the initials avatar. Defence in depth: the
 * claim is user-controlled and browsers differ in how they treat script URLs.
 */
export function claimImageUrl(value: unknown): string | undefined {
    const parsed = parseAbsoluteUrl(value);
    if (parsed === undefined) return undefined;
    const { raw, url } = parsed;
    if (url.protocol === 'https:') return raw;
    if (url.protocol === 'http:' && LOCAL_HOSTS.has(url.hostname)) return raw;
    return undefined;
}

/**
 * A user-controlled URL (an attachment link) usable as an <a href>: an absolute http: or
 * https: URL with a host. javascript:, data:, vbscript:, mailto:, relative and malformed
 * values yield undefined, so callers render plain text instead of a link. Matches the
 * allow-list the party-management and product-catalog services enforce on write.
 */
export function safeHref(value: unknown): string | undefined {
    const parsed = parseAbsoluteUrl(value);
    if (parsed === undefined) return undefined;
    const { raw, url } = parsed;
    if ((url.protocol === 'https:' || url.protocol === 'http:') && url.hostname !== '') return raw;
    return undefined;
}
