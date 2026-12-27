/**
 * Defence in depth for the post-login destination (`appState.returnTo`): only a
 * same-origin path is followed. The value is resolved the way the browser would
 * (which strips tab/CR/LF, normalises `/\host` and collapses dot segments), and the
 * OUTPUT is validated, not just the input: dot segments can turn `/.//evil.com` into
 * the protocol-relative `//evil.com`. The resolved path is accepted only if
 *  (a) it starts with a single `/` (second char neither `/` nor `\`),
 *  (b) it resolves to this origin, and
 *  (c) resolving it again changes nothing (a fixed point).
 * Anything else goes to `/` (rejected, not rewritten).
 */
export const safeReturnTo = (returnTo: unknown): string => {
  if (typeof returnTo !== 'string' || !returnTo.startsWith('/')) return '/';
  try {
    const { origin } = window.location;
    const resolved = new URL(returnTo, origin);
    if (resolved.origin !== origin) return '/';
    const candidate = resolved.pathname + resolved.search + resolved.hash;
    if (!candidate.startsWith('/') || candidate[1] === '/' || candidate[1] === '\\') return '/';
    // Defence in depth: with a conforming URL parser the checks below cannot fail (the
    // serialised pathname/search/hash of a same-origin URL re-resolves to itself on the
    // same origin; fuzzing found no counter-example). They stay because this is a security
    // boundary: they cost nothing and keep the guarantee if a parser quirk or a future
    // change to the steps above ever breaks that assumption. They are only exercisable by
    // stubbing URL (see returnTo.test.ts); do not remove them as dead code.
    const again = new URL(candidate, origin);
    if (again.origin !== origin) return '/';
    if (again.pathname + again.search + again.hash !== candidate) return '/';
    return candidate;
  } catch {
    return '/';
  }
};
