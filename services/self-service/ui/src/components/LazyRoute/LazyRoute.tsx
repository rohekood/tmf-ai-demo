import { Suspense, type ReactNode } from 'react';
import { PageLoader } from '../../design-system/components/common/PageLoader';

/**
 * Route element wrapper: suspends on a lazy() page and shows the full-viewport PageLoader
 * until its chunk has loaded. Defines the route fallback once for src/router.tsx.
 */
export function LazyRoute({ children }: { children: ReactNode }): ReactNode {
    return <Suspense fallback={<PageLoader />}>{children}</Suspense>;
}
