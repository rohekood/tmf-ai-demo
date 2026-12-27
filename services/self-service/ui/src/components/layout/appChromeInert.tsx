import { createContext, useContext, useEffect } from 'react';

/**
 * Lets a page ask the app shell (Layout) to make its chrome (skip link, sidebar, header) inert while the
 * page shows its own modal surface, e.g. the debug console's detail drawer. The page content stays live:
 * the modal surface is inside <main>. Requests are counted, so overlapping requesters are safe.
 * `request()` returns the release function.
 */
export interface AppChromeInert {
    request: () => () => void;
}

/** Outside a Layout (tests, stories) there is no chrome to inert. */
export const AppChromeInertContext = createContext<AppChromeInert>({ request: () => () => {} });

/** While `active`, the app chrome is inert. */
export function useInertAppChrome(active: boolean): void {
    const { request } = useContext(AppChromeInertContext);
    useEffect(() => (active ? request() : undefined), [active, request]);
}
