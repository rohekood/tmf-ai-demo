import { useParams, Link } from 'react-router-dom';
import { ArrowLeft } from 'lucide-react';
import { useCustomer } from './api';
import CustomerEditForm from './CustomerEditForm';
import '../parties/PartyFormPage.css';
import { LoadingState } from '../../components/state/LoadingState';
import { ErrorState } from '../../components/state/ErrorState';
import { ButtonLink } from '../../components/button/Button';

export default function CustomerEditPage() {
    const { id } = useParams<{ id: string }>();
    const { data: customer, isLoading } = useCustomer(id);

    if (isLoading) {
        return (
            <div className="customer-edit-page">
                <LoadingState subject="customer" />
            </div>
        );
    }

    if (!customer) {
        return (
            <div className="customer-edit-page">
                <ErrorState subject="customer">
                    <ButtonLink variant="primary" to="/customers">
                        Back to Customers
                    </ButtonLink>
                </ErrorState>
            </div>
        );
    }

    return (
        <div className="customer-edit-page">
            <Link to={`/customers/${id}`} className="back-link" style={{ marginBottom: '1rem', display: 'inline-flex' }}>
                <ArrowLeft size={18} />
                <span>Back to Details</span>
            </Link>

            <CustomerEditForm customer={customer} />
        </div>
    );
}
