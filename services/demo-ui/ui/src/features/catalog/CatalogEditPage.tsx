import { useParams, Link } from 'react-router-dom';
import { ArrowLeft } from 'lucide-react';
import { useCatalog } from './api';
import CatalogEditForm from './CatalogEditForm';
import '../parties/PartyFormPage.css';
import { LoadingState } from '../../components/state/LoadingState';
import { ErrorState } from '../../components/state/ErrorState';
import { ButtonLink } from '../../components/button/Button';

export default function CatalogEditPage() {
    const { id } = useParams<{ id: string }>();
    const isNew = !id || id === 'new';
    const { data: catalog, isLoading } = useCatalog(isNew ? undefined : id);

    if (!isNew && isLoading) {
        return (
            <div className="catalog-edit-page">
                <LoadingState subject="catalog" />
            </div>
        );
    }

    if (!isNew && !catalog) {
        return (
            <div className="catalog-edit-page">
                <ErrorState subject="catalog">
                    <ButtonLink variant="primary" to="/catalog/catalogs">
                        Back to Catalogs
                    </ButtonLink>
                </ErrorState>
            </div>
        );
    }

    return (
        <div className="catalog-edit-page">
            <Link to={isNew ? "/catalog/catalogs" : `/catalog/catalogs/${id}`} className="back-link" style={{ marginBottom: '1rem', display: 'inline-flex' }}>
                <ArrowLeft size={18} />
                <span>Back to {isNew ? 'Catalogs' : 'Details'}</span>
            </Link>

            <CatalogEditForm catalog={catalog} isNew={isNew} />
        </div>
    );
}
