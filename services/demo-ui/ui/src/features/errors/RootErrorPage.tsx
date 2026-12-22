import { useRouteError } from 'react-router-dom';
import { ErrorState } from '../../components/state/ErrorState';
import { describeRouteError } from './describeRouteError';
import './RootErrorPage.css';
import { Button } from '../../components/button/Button';

/**
 * `errorElement` for the top-level Layout route. It only renders when Layout itself failed,
 * so it deliberately uses no shell (no sidebar, header or auth hooks): a bare `<main>` with a
 * friendly message and a reload action. Details are shown in development only.
 */
export function RootErrorPage() {
    const error = useRouteError();
    return (
        <main className="route-error-page root-error-page">
            <h1>Something went wrong</h1>
            <ErrorState message="An unexpected error occurred while loading the application.">
                <Button variant="primary" onClick={() => window.location.reload()}>
                    Reload page
                </Button>
            </ErrorState>
            {import.meta.env.DEV && <pre className="route-error-details">{describeRouteError(error)}</pre>}
        </main>
    );
}
