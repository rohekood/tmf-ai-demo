import { useParams, Link } from 'react-router-dom';
import { ArrowLeft } from 'lucide-react';
import { useSpecification } from './api';
import SpecificationEditForm from './SpecificationEditForm.tsx';
import '../parties/PartyFormPage.css';
import { LoadingState } from '../../components/state/LoadingState';
import { ErrorState } from '../../components/state/ErrorState';
import { ButtonLink } from '../../components/button/Button';

export default function SpecificationEditPage() {
    const { id } = useParams<{ id: string }>();
    const isNew = !id || id === 'new';
    const { data: spec, isLoading } = useSpecification(isNew ? undefined : id);

    if (!isNew && isLoading) {
        return (
            <div className="specification-edit-page">
                <LoadingState subject="specification" />
            </div>
        );
    }

    if (!isNew && !spec) {
        return (
            <div className="specification-edit-page">
                <ErrorState subject="specification">
                    <ButtonLink variant="primary" to="/catalog/specifications">
                        Back to Specifications
                    </ButtonLink>
                </ErrorState>
            </div>
        );
    }

    return (
        <div className="specification-edit-page">
            <Link to={isNew ? "/catalog/specifications" : `/catalog/specifications/${id}`} className="back-link" style={{ marginBottom: '1rem', display: 'inline-flex' }}>
                <ArrowLeft size={18} />
                <span>Back to {isNew ? 'Specifications' : 'Details'}</span>
            </Link>

            <SpecificationEditForm specification={spec} isNew={isNew} />
        </div>
    );
}
