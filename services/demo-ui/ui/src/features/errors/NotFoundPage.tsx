import { Link } from 'react-router-dom';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { EmptyState } from '../../components/state/EmptyState';
import './NotFoundPage.css';

/** Catch-all route: an unknown URL, for anonymous and authenticated visitors alike. */
export default function NotFoundPage() {
    return (
        <div className="not-found-page">
            <PageHeader title="Page not found" subtitle="The page you are looking for does not exist or has moved." />
            <EmptyState
                title="Nothing exists at this address."
                description="Check the URL, or continue from one of these pages."
                action={
                    <div className="not-found-actions">
                        <Link to="/" className="btn btn-secondary">
                            Go to the start page
                        </Link>
                        <Link to="/order/qualify" className="btn btn-primary">
                            Check Availability
                        </Link>
                    </div>
                }
            />
        </div>
    );
}
