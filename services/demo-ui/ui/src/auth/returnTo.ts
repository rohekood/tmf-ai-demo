/**
 * Defence in depth for the post-login destination (`appState.returnTo`): only a
 * same-origin path is followed. Anything else (an absolute URL, a protocol-relative
 * `//host`, or `/\host` which browsers normalise to `//host`) goes to `/`.
 */
export const safeReturnTo = (returnTo: unknown): string =>
  typeof returnTo === 'string' && returnTo.startsWith('/') && !returnTo.startsWith('//') && !returnTo.startsWith('/\\')
    ? returnTo
    : '/';
