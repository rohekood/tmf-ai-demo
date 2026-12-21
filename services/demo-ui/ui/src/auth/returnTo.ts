/**
 * Defence in depth for the post-login destination (`appState.returnTo`): only a
 * same-origin path is followed. The value is resolved the way the browser would
 * (which strips tab/CR/LF and normalises `/\host`), and anything that does not stay
 * on this origin (an absolute URL, `//host`, `/<TAB>/host`, ...) goes to `/`.
 */
export const safeReturnTo = (returnTo: unknown): string => {
  if (typeof returnTo !== 'string' || !returnTo.startsWith('/')) return '/';
  try {
    const resolved = new URL(returnTo, window.location.origin);
    if (resolved.origin !== window.location.origin) return '/';
    return resolved.pathname + resolved.search + resolved.hash;
  } catch {
    return '/';
  }
};
