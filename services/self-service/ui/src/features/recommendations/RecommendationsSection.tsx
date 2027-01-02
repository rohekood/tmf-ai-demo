import { useId } from 'react';
import { useNavigate } from 'react-router-dom';
import { useQueryClient } from '@tanstack/react-query';
import { isAxiosError } from 'axios';
import { Button } from '../../components/button/Button';
import { useNotification } from '../../design-system/components/common/Toast';
import { formatMoney } from '../../lib/format';
import { useAddCartItem } from '../ordering/api';
import { clearCartId, setCartId } from '../ordering/storage';
import { useCartId } from '../ordering/useCartId';
import { useProvisioning } from '../provisioning/useProvisioning';
import { useMyRecommendations, type Recommendation } from './api';
import './recommendations.css';

const TYPE_LABEL: Record<string, string> = { 'up-sell': 'Upgrade', 'cross-sell': 'Goes well with', acquisition: 'New for you' };

interface Props {
    /** Offerings not to suggest here (for example the ones already in the cart). */
    excludeOfferingIds?: readonly string[];
}

/**
 * "Recommended for you": the up-sell and cross-sell offers the recommendation service chose for the
 * signed-in customer, each with the reason and an add-to-cart action. Renders nothing while loading
 * and when there is nothing to recommend, so an unavailable service leaves the page as it was.
 */
export function RecommendationsSection({ excludeOfferingIds = [] }: Props) {
    const headingId = useId();
    const navigate = useNavigate();
    const queryClient = useQueryClient();
    const { showToast } = useNotification();
    const { data } = useMyRecommendations();
    const { customerId } = useProvisioning();
    const existingCartId = useCartId();
    const { mutate: addToCart, isPending, variables } = useAddCartItem();

    const items = (data ?? []).filter((r) => !excludeOfferingIds.includes(r.productOffering.id));
    if (items.length === 0) return null;

    const onAdd = (item: Recommendation) => {
        addToCart(
            { cartId: existingCartId, customerId, offeringId: item.productOffering.id, quantity: 1 },
            {
                onSuccess: (response) => {
                    if (response?.cartId) {
                        setCartId(response.cartId);
                        void queryClient.invalidateQueries({ queryKey: ['cart', response.cartId] });
                    }
                    navigate('/order/cart');
                },
                onError: (err) => {
                    if (isAxiosError(err) && err.response?.status === 422 && err.response.data?.code === 'CART_OF_OTHER_CUSTOMER') {
                        // The stored cart is another account's (a shared browser): forget it so the next add starts a new one.
                        clearCartId();
                        showToast('That cart belongs to another account, so it was reset. Add the service again to start a new cart.', 'error');
                        return;
                    }
                    showToast('Failed to add item – try again', 'error');
                },
            },
        );
    };

    return (
        <section className="recommendations" aria-labelledby={headingId}>
            <h2 id={headingId} className="recommendations__title">Recommended for you</h2>
            <ul className="recommendations__list">
                {items.map((item) => {
                    const offeringId = item.productOffering.id;
                    const price = item.recurringPrice;
                    return (
                        <li key={item.id} className="card card--hover recommendations__item" data-testid="recommendation">
                            <div>
                                <p className="recommendations__type">{TYPE_LABEL[item.recommendationType] ?? 'Suggested'}</p>
                                <h3 className="recommendations__name">{item.productOffering.name}</h3>
                                {price && <p className="recommendations__price">{formatMoney(price.value, price.unit)} per month</p>}
                                <p className="recommendations__reason">{item.reason}</p>
                            </div>
                            <Button
                                variant="success"
                                block
                                aria-label={`Add ${item.productOffering.name} to cart`}
                                loading={isPending && variables?.offeringId === offeringId}
                                disabled={isPending}
                                onClick={() => onAdd(item)}
                            >
                                Add to Cart
                            </Button>
                        </li>
                    );
                })}
            </ul>
        </section>
    );
}
