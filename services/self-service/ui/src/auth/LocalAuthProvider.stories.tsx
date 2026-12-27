import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, userEvent, waitFor, within } from 'storybook/test';

import { LocalAuthProvider } from './LocalAuthProvider';
import { useAuth } from './context';

/** Stands in for the app: the dev login dialog opens when something asks the auth client to log in. */
function LoginTrigger() {
    const { loginWithRedirect } = useAuth();
    return <button type="button" onClick={() => void loginWithRedirect()}>Open dev login</button>;
}

const meta = {
    title: 'Auth/LocalAuthProvider (dev login)',
    tags: ['autodocs'],
    render: () => (
        <LocalAuthProvider>
            <LoginTrigger />
        </LocalAuthProvider>
    ),
    beforeEach: () => {
        window.sessionStorage.removeItem('dev-auth.session');
    },
} satisfies Meta;

export default meta;
type Story = StoryObj<typeof meta>;

/** The white card (--on-solid), --ink text and role buttons on the dimmed backdrop. */
export const DevLoginDialog: Story = {
    play: async ({ canvasElement }) => {
        const body = within(canvasElement.ownerDocument.body);
        await userEvent.click(await within(canvasElement).findByRole('button', { name: 'Open dev login' }));
        const dialog = await body.findByRole('dialog', { name: 'Dev login' });
        await expect(within(dialog).getByRole('heading', { name: 'Dev login' })).toBeVisible();
        await expect(within(dialog).getAllByRole('button')).toHaveLength(4);
        await expect(getComputedStyle(dialog.querySelector('.dev-login__card')!).backgroundColor).toBe('rgb(255, 255, 255)');
        await expect(getComputedStyle(dialog.querySelector('p')!).color).toBe('rgb(17, 17, 17)');
        // The heading must not inherit the dark theme's near-white h2 colour (it was unreadable on the white card).
        await expect(getComputedStyle(within(dialog).getByRole('heading')).color).toBe('rgb(17, 17, 17)');
    },
};

/** The token issuer is unreachable: the error line renders in --error-on-light on the white card. */
export const DevLoginIssuerError: Story = {
    beforeEach: () => {
        const original = window.fetch;
        window.fetch = (async () => ({ ok: false, status: 503 }) as Response) as typeof window.fetch;
        return () => {
            window.fetch = original;
        };
    },
    play: async ({ canvasElement }) => {
        const body = within(canvasElement.ownerDocument.body);
        await userEvent.click(await within(canvasElement).findByRole('button', { name: 'Open dev login' }));
        const dialog = await body.findByRole('dialog', { name: 'Dev login' });
        await userEvent.click(within(dialog).getByRole('button', { name: 'Log in as customer' }));
        const alert = await within(dialog).findByRole('alert');
        await waitFor(() => expect(alert).toHaveTextContent('Local token issuer answered 503'));
        await expect(getComputedStyle(alert).color).toBe('rgb(176, 0, 32)');
    },
};
