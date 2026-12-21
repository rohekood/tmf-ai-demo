import { useParams, Link } from 'react-router-dom';
import { ArrowLeft } from 'lucide-react';
import { useOffering } from './api';
import OfferingEditForm from './OfferingEditForm';
import '../parties/PartyFormPage.css';
import { LoadingState } from '../../components/state/LoadingState';
import { ErrorState } from '../../components/state/ErrorState';

export default function OfferingEditPage() {
    const { id } = useParams<{ id: string }>();
    const isNew = !id || id === 'new';
    const { data: offering, isLoading } = useOffering(isNew ? undefined : id);

    if (!isNew && isLoading) {
        return (
            <div className="offering-edit-page">
                <LoadingState subject="offering" />
            </div>
        );
    }

    if (!isNew && !offering) {
        return (
            <div className="offering-edit-page">
                <ErrorState subject="offering">
                    <Link to="/catalog/offerings" className="btn btn-primary">
                        Back to Offerings
                    </Link>
                </ErrorState>
            </div>
        );
    }

    return (
        <div className="offering-edit-page">
            <Link to={isNew ? "/catalog/offerings" : `/catalog/offerings/${id}`} className="back-link" style={{ marginBottom: '1rem', display: 'inline-flex' }}>
                <ArrowLeft size={18} />
                <span>Back to {isNew ? 'Offerings' : 'Details'}</span>
            </Link>

            <OfferingEditForm offering={offering} isNew={isNew} />
        </div>
    );
}
