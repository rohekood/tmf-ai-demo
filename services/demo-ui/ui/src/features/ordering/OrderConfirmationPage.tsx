import { useParams } from 'react-router-dom';
import './ordering.css';
import { ButtonLink } from '../../components/button/Button';

export default function OrderConfirmationPage() {
    const { orderId } = useParams<{ orderId: string }>();

    return (
        <div className="page page--narrow confirm">
            <div className="confirm__check">✓</div>
            <h1 className="page-title page-title--lg">Order Confirmed!</h1>
            <p className="page-subtitle page-subtitle--lg">Thank you for your purchase.</p>

            <div className="card confirm__id-card">
                <p className="muted confirm__label">Your Order ID is</p>
                <p className="confirm__id">{orderId}</p>
            </div>

            <div className="pt-4">
                <ButtonLink variant="link" to="/order/qualify">Check availability for another address</ButtonLink>
            </div>
        </div>
    );
}
