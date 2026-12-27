
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { EmptyState } from '../../components/state/EmptyState';
import './NotFoundPage.css';
import { ButtonLink } from '../../components/button/Button';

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
                        <ButtonLink variant="secondary" to="/">
                            Go to the start page
                        </ButtonLink>
                        <ButtonLink variant="primary" to="/order/qualify">
                            Check Availability
                        </ButtonLink>
                    </div>
                }
            />
        </div>
    );
}
