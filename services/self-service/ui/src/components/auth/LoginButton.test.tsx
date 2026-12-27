import { render, screen, fireEvent } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach } from 'vitest';
import { LoginButton } from './LoginButton';
import { NotificationProvider } from '../../design-system/components/common/ToastProvider';

const mockLoginWithRedirect = vi.fn();

vi.mock('../../auth/context', () => ({
    useAuth: () => ({
        enabled: true,
        loginWithRedirect: mockLoginWithRedirect,
    }),
}));

const renderButton = () => render(<NotificationProvider><LoginButton /></NotificationProvider>);

describe('LoginButton', () => {
    beforeEach(() => {
        mockLoginWithRedirect.mockReset();
        mockLoginWithRedirect.mockResolvedValue(undefined);
    });

    it('renders login button', () => {
        renderButton();
        expect(screen.getByRole('button', { name: /log in/i })).toBeInTheDocument();
    });

    it('calls loginWithRedirect on click', () => {
        renderButton();
        fireEvent.click(screen.getByRole('button', { name: /log in/i }));
        expect(mockLoginWithRedirect).toHaveBeenCalledWith(expect.objectContaining({
            authorizationParams: { screen_hint: 'login' }
        }));
    });

    it('logs and shows an error toast when loginWithRedirect rejects', async () => {
        const err = new Error('authorize failed');
        const spy = vi.spyOn(console, 'error').mockImplementation(() => {});
        mockLoginWithRedirect.mockRejectedValueOnce(err);
        renderButton();
        fireEvent.click(screen.getByRole('button', { name: /log in/i }));
        expect(await screen.findByRole('alert')).toHaveTextContent('Could not start sign in – try again');
        expect(spy).toHaveBeenCalledWith('Error starting sign in', err);
        spy.mockRestore();
    });
});
