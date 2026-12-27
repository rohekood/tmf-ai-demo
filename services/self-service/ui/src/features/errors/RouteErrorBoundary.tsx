import { useRouteError } from 'react-router-dom';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { ErrorState } from '../../components/state/ErrorState';
import { describeRouteError } from './describeRouteError';
import { Button } from '../../components/button/Button';

/**
 * `errorElement` for the routes inside the app shell: a friendly message and a reload
 * action; the technical details are shown in development only.
 */
export function RouteErrorBoundary() {
    const error = useRouteError();
    return (
        <div className="route-error-page">
            <PageHeader title="Something went wrong" />
            <ErrorState message="An unexpected error occurred while showing this page.">
                <Button variant="primary" onClick={() => window.location.reload()}>
                    Reload page
                </Button>
            </ErrorState>
            {import.meta.env.DEV && <pre className="route-error-details">{describeRouteError(error)}</pre>}
        </div>
    );
}
