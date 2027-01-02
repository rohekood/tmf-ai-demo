import type { Meta, StoryObj } from '@storybook/react-vite';
import { NotificationProvider } from '../../design-system/components/common/ToastProvider';
import CartPage from './CartPage';
import CheckoutPage from './CheckoutPage';
import { setCartId } from './storage';

// Each story points the cart id at a fixture in .storybook/mockApi.ts (the cart service's reply
// shape), so the pages go through the real useCart and normalizeCart.
const withCart = (cartId: string) => (Story: () => React.JSX.Element) => {
    setCartId(cartId);
    return (
        <NotificationProvider>
            <Story />
        </NotificationProvider>
    );
};

const meta = {
    title: 'Features/Ordering/Cart',
    component: CartPage,
    parameters: { layout: 'fullscreen' },
    tags: ['autodocs'],
} satisfies Meta<typeof CartPage>;

export default meta;
type Story = StoryObj<typeof meta>;

/** Priced by Pricing: net, tax (with the rate) and the gross total, which is what checkout pays. */
export const Priced: Story = { decorators: [withCart('story-priced')] };

/** A mixed-rate cart: each line shows its own VAT rate (standard and reduced); the total's rate is the effective one. */
export const MixedRates: Story = { decorators: [withCart('story-mixed-rates')] };

/** Inline pricing reports tax 0: the tax lines are hidden and only the total shows. */
export const NoTax: Story = { decorators: [withCart('story-no-tax')] };

/** Waiting for Pricing: a pricing notice instead of amounts, and checkout is disabled. */
export const Pricing: Story = { decorators: [withCart('story-pricing')] };

export const CheckoutPriced: Story = { render: () => <CheckoutPage />, decorators: [withCart('story-priced')] };
export const CheckoutPricing: Story = { render: () => <CheckoutPage />, decorators: [withCart('story-pricing')] };
