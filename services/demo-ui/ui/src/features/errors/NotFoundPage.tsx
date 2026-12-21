import { Link } from 'react-router-dom';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { ErrorState } from '../../components/state/ErrorState';

/** Catch-all route: an unknown URL, for anonymous and authenticated visitors alike. */
export default function NotFoundPage() {
    return (
        <div className="not-found-page">
            <PageHeader title="Page not found" subtitle="The page you are looking for does not exist or has moved." />
            <ErrorState message="Nothing exists at this address. Check the URL, or continue from one of these pages.">
                <Link to="/" className="btn btn-secondary">
                    Go to the start page
                </Link>{' '}
                <Link to="/order/qualify" className="btn btn-primary">
                    Check Availability
                </Link>
            </ErrorState>
        </div>
    );
}
