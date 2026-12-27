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

/** The longest attachment url the services accept, in characters (code points). */
export const MAX_ATTACHMENT_URL_LENGTH = 2048;

// An http(s) scheme followed by "//" and a first authority character that is not a path,
// query, fragment or backslash delimiter: rejects https:///x, https:example.com and
// https://\example.com, which the WHATWG URL parser (unlike the services) would repair.
const HTTP_AUTHORITY = /^https?:\/\/[^/?#\\]/i;
const SPACE_OR_CONTROL = /[\p{White_Space}\p{Cc}]/u;

/**
 * A user-controlled URL (an attachment link) usable as an <a href>: an absolute http: or
 * https: URL with a host, at most 2048 characters, without whitespace or control characters
 * (the value is not trimmed). javascript:, data:, vbscript:, mailto:, relative and malformed
 * values yield undefined, so callers render plain text instead of a link. Mirrors
 * ValidateAttachmentURL in party-management and product-catalog-management; the shared cases
 * are in testdata/attachment-url/cases.json.
 */
export function safeHref(value: unknown): string | undefined {
    if (typeof value !== 'string' || value === '') return undefined;
    if (Array.from(value).length > MAX_ATTACHMENT_URL_LENGTH) return undefined;
    if (SPACE_OR_CONTROL.test(value) || !HTTP_AUTHORITY.test(value)) return undefined;
    try {
        new URL(value); // a pattern match is not enough: https://:80/x and https://[::1 throw
        return value;
    } catch {
        return undefined;
    }
}
