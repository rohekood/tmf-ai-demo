import type { ApiHealthState } from '../../hooks/useApiHealth';

const LABELS: Record<ApiHealthState, string> = {
    online: 'API online',
    offline: 'API offline',
    checking: 'Checking API',
};

const TITLES: Record<ApiHealthState, string> = {
    online: 'API connection online',
    offline: 'API connection offline',
    checking: 'Checking API connection',
};

interface ApiStatusProps {
    state: ApiHealthState;
    collapsed: boolean;
}

/** The sidebar's API connection indicator: dot plus text (visually hidden when collapsed), never colour alone. */
export function ApiStatus({ state, collapsed }: ApiStatusProps) {
    return (
        <div
            className={`sidebar-status ${collapsed ? 'sidebar-status--center' : ''}`}
            role="status"
            title={TITLES[state]}
        >
            <span className={`sidebar-status-dot sidebar-status-dot--${state}`} aria-hidden="true"></span>
            <span className={collapsed ? 'sr-only' : 'sidebar-status-text'}>{LABELS[state]}</span>
        </div>
    );
}
