import { Loader2 } from 'lucide-react';
import type { StateVariant } from './variants';
import { SPINNER_SIZE, stateClassName } from './variants';
import './State.css';

export interface LoadingStateProps {
    /** What is loading, e.g. "catalog"; rendered as "Loading catalog...". Omit for "Loading...". */
    subject?: string;
    /** `card` fills a list card; `page` fills a detail/edit page. */
    variant?: StateVariant;
}

export function LoadingState({ subject, variant = 'page' }: LoadingStateProps) {
    return (
        <div className={stateClassName('loading', variant)} role="status">
            <Loader2 className="state-spinner" size={SPINNER_SIZE[variant]} aria-hidden="true" />
            <p>{subject ? `Loading ${subject}...` : 'Loading...'}</p>
        </div>
    );
}
