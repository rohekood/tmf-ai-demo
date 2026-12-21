import { isRouteErrorResponse, useRouteError } from 'react-router-dom';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { ErrorState } from '../../components/state/ErrorState';

function describe(error: unknown): string {
    if (isRouteErrorResponse(error)) return `${error.status} ${error.statusText}`;
    if (error instanceof Error) return error.stack ?? error.message;
    return String(error);
}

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
                <button type="button" className="btn btn-primary" onClick={() => window.location.reload()}>
                    Reload page
                </button>
            </ErrorState>
            {import.meta.env.DEV && <pre className="route-error-details">{describe(error)}</pre>}
        </div>
    );
}
