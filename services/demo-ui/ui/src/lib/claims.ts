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
