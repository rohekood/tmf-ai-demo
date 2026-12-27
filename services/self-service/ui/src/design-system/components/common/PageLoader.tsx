import { type ReactNode } from 'react';
import { LoadingState } from '../../../components/state/LoadingState';
import './PageLoader.css';

/** Full-viewport loading indicator (route Suspense fallback, auth gates); wraps LoadingState. */
export function PageLoader(): ReactNode {
    return (
        <div className="page-loader">
            <LoadingState variant="bare" />
        </div>
    );
}
