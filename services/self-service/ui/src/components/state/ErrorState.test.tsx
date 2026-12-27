import type { ReactElement } from 'react';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import { ErrorState } from './ErrorState';
import { AuthContext, fallbackAuthClient } from '../../auth/context';
import { actionErrorMessage, errorMessage } from './variants';

describe('ErrorState', () => {
    it('renders an alert with the load error message', () => {
        render(<ErrorState subject="catalog" error={new Error('boom')} />);
        const el = screen.getByRole('alert');
        expect(el).toHaveTextContent('Could not load catalog. Please try again.');
        expect(el).not.toHaveTextContent('boom');
        expect(el.parentElement).toHaveClass('card', 'state', 'state-error', 'state-page');
    });

    it('reads "<Subject> not found" as a status, not an alert, when there is no error', () => {
        render(<ErrorState subject="customer" />);
        expect(screen.getByRole('status')).toHaveTextContent('Customer not found');
        expect(screen.queryByRole('alert')).toBeNull();
    });

    it('maps an HTTP 404 error to the not-found message', () => {
        render(<ErrorState subject="catalog" error={{ message: 'Request failed with status code 404', response: { status: 404 } }} />);
        expect(screen.getByRole('status')).toHaveTextContent('Catalog not found');
    });

    it('keeps an HTTP 404 as a load failure when mapNotFound is false', () => {
        render(<ErrorState subject="things" variant="card" mapNotFound={false} error={{ message: 'gone', response: { status: 404 } }} />);
        expect(screen.getByRole('alert')).toHaveTextContent('Could not load things. The requested data was not found.');
        expect(screen.getByRole('alert')).not.toHaveTextContent('gone');
    });

    it('keeps other HTTP errors as load failures', () => {
        render(<ErrorState subject="catalog" error={{ message: 'bad gateway', response: { status: 502 } }} />);
        expect(screen.getByRole('alert')).toHaveTextContent('Could not load catalog because of a server problem. Please try again in a moment.');
        expect(screen.getByRole('alert')).not.toHaveTextContent('bad gateway');
    });

    it('needs no subject when an explicit message is given', () => {
        render(<ErrorState message="Could not save" variant="card" />);
        expect(screen.getByRole('alert')).toHaveTextContent('Could not save');
    });

    it('shows an icon only on the page variant', () => {
        const page = render(<ErrorState subject="x" />);
        expect(page.container.querySelector('svg')).not.toBeNull();
        page.unmount();
        const card = render(<ErrorState subject="x" variant="card" />);
        expect(card.container.querySelector('svg')).toBeNull();
        expect(screen.getByRole('status').parentElement).toHaveClass('state-card');
    });

    it('renders a recovery action outside the live region', () => {
        render(<ErrorState subject="x" error={new Error('boom')}><a href="/back">Back</a></ErrorState>);
        const link = screen.getByRole('link', { name: 'Back' });
        expect(link).toBeInTheDocument();
        expect(screen.getByRole('alert')).not.toContainElement(link);
    });

    it('offers a Retry button outside the live region only when onRetry is given', async () => {
        const onRetry = vi.fn();
        const { rerender } = render(<ErrorState subject="x" error={new Error('boom')} onRetry={onRetry} />);
        const button = screen.getByRole('button', { name: 'Retry' });
        expect(screen.getByRole('alert')).not.toContainElement(button);
        await userEvent.click(button);
        expect(onRetry).toHaveBeenCalledTimes(1);
        rerender(<ErrorState subject="x" error={new Error('boom')} />);
        expect(screen.queryByRole('button')).toBeNull();
    });

    it.each([
        ['a network error', { message: 'Network Error', code: 'ERR_NETWORK' }, 'Could not load things. Check your internet connection and try again.'],
        ['an error with no response or code', { message: 'boom' }, 'Could not load things. Please try again.'],
        ['an axios Network Error message', { message: 'Network Error' }, 'Could not load things. Check your internet connection and try again.'],
        ['a timeout', { message: 'timeout of 5000ms exceeded', code: 'ECONNABORTED' }, 'Loading things took too long. Please try again.'],
        ['an ETIMEDOUT', { message: 'connect ETIMEDOUT', code: 'ETIMEDOUT' }, 'Loading things took too long. Please try again.'],
        ['a 401', { message: 'Request failed with status code 401', response: { status: 401 } }, 'You are not signed in, or your session has expired. Please sign in again to view things.'],
        ['a 403', { message: 'Request failed with status code 403', response: { status: 403 } }, 'You are not allowed to view things.'],
        ['a 404 on a list', { message: 'Request failed with status code 404', response: { status: 404 } }, 'Could not load things. The requested data was not found.'],
        ['a 500', { message: 'Request failed with status code 500', response: { status: 500 } }, 'Could not load things because of a server problem. Please try again in a moment.'],
        ['a 503', { message: 'Request failed with status code 503', response: { status: 503 } }, 'Could not load things because of a server problem. Please try again in a moment.'],
        ['another status', { message: 'Request failed with status code 400', response: { status: 400 } }, 'Could not load things. Please try again.'],
        ['a response without a status', { message: 'weird', response: {} }, 'Could not load things. Please try again.'],
    ])('errorMessage maps %s to friendly text without the technical message', (_name, error, expected) => {
        const text = errorMessage('things', error, false);
        expect(text).toBe(expected);
        expect(text).not.toContain(error.message);
    });

    it('errorMessage treats a null error as not found', () => {
        expect(errorMessage('offering', null)).toBe('Offering not found');
    });

    it.each([
        ['a timeout', { message: 'RAW-TECH', code: 'ECONNABORTED' }, 'Could not delete the party: the request took too long. Please try again.'],
        ['a network error', { message: 'Network Error', code: 'ERR_NETWORK' }, 'Could not delete the party. Check your internet connection and try again.'],
        ['a 401', { message: 'RAW-TECH', response: { status: 401 } }, 'Could not delete the party: you are not signed in, or your session has expired. Sign in and try again.'],
        ['a 403', { message: 'RAW-TECH', response: { status: 403 } }, 'You are not allowed to delete the party.'],
        ['a 404', { message: 'RAW-TECH', response: { status: 404 } }, 'Could not delete the party. The item was not found.'],
        ['a 500', { message: 'RAW-TECH', response: { status: 500 } }, 'Could not delete the party because of a server problem. Please try again in a moment.'],
        ['another status', { message: 'RAW-TECH', response: { status: 400 } }, 'Could not delete the party. Please try again.'],
        ['no error', null, 'Could not delete the party. Please try again.'],
    ])('actionErrorMessage maps %s to friendly text', (_name, error, expected) => {
        const text = actionErrorMessage('delete the party', error);
        expect(text).toBe(expected);
        if (error) expect(text).not.toContain(error.message);
    });

    describe('sign-in action on a 401', () => {
        const unauthorized = { message: 'Request failed with status code 401', response: { status: 401 } };
        const withAuth = (auth: Partial<typeof fallbackAuthClient>, ui: ReactElement) =>
            render(<AuthContext.Provider value={{ ...fallbackAuthClient, ...auth }}>{ui}</AuthContext.Provider>);

        it('with auth enabled, offers a Sign in button outside the live region that restarts login on the current page', async () => {
            const loginWithRedirect = vi.fn().mockResolvedValue(undefined);
            window.history.pushState({}, '', '/things?x=1#h');
            withAuth({ enabled: true, loginWithRedirect }, <ErrorState subject="customers" variant="card" error={unauthorized} />);
            const button = screen.getByRole('button', { name: 'Sign in' });
            expect(screen.getByRole('alert')).not.toContainElement(button);
            await userEvent.click(button);
            expect(loginWithRedirect).toHaveBeenCalledWith({ appState: { returnTo: '/things?x=1#h' } });
        });

        it('logs, rather than throws, when sign-in cannot start', async () => {
            const spy = vi.spyOn(console, 'error').mockImplementation(() => {});
            withAuth({ enabled: true, loginWithRedirect: vi.fn().mockRejectedValue(new Error('nope')) }, <ErrorState subject="customers" error={unauthorized} />);
            await userEvent.click(screen.getByRole('button', { name: 'Sign in' }));
            expect(spy).toHaveBeenCalledWith('Error starting sign in', expect.any(Error));
            spy.mockRestore();
        });

        it('tells the user inline when sign-in cannot start, and clears it on the next attempt', async () => {
            const spy = vi.spyOn(console, 'error').mockImplementation(() => {});
            const loginWithRedirect = vi.fn().mockRejectedValueOnce(new Error('nope')).mockReturnValueOnce(new Promise(() => {}));
            withAuth({ enabled: true, loginWithRedirect }, <ErrorState subject="customers" error={unauthorized} />);
            expect(screen.getAllByRole('alert')).toHaveLength(1);
            await userEvent.click(screen.getByRole('button', { name: 'Sign in' }));
            expect(await screen.findByText('Could not start sign in. Please try again.')).toHaveAttribute('role', 'alert');
            const failure = screen.getByText('Could not start sign in. Please try again.');
            // The Sign in button keeps focus, so the failure is linked to it (aria-describedby) rather than stealing focus.
            expect(screen.getByRole('button', { name: 'Sign in' })).toHaveAttribute('aria-describedby', failure.id);
            expect(screen.getByRole('button', { name: 'Sign in' })).toHaveAccessibleDescription('Could not start sign in. Please try again.');
            expect(screen.getByRole('button', { name: 'Sign in' })).toHaveFocus();
            await userEvent.click(screen.getByRole('button', { name: 'Sign in' }));
            expect(screen.queryByText('Could not start sign in. Please try again.')).toBeNull();
            expect(screen.getByRole('button', { name: 'Sign in' })).not.toHaveAttribute('aria-describedby');
            spy.mockRestore();
        });

        it.each(['offering', 'category', 'catalog', 'specification', 'customer', 'party', 'cart', 'order status'])(
            'a %s detail page (no handler passed) with auth enabled says to sign in again',
            (subject) => {
                withAuth({ enabled: true }, <ErrorState subject={subject} error={unauthorized} mapNotFound={false} onRetry={() => undefined} />);
                expect(screen.getByRole('alert')).toHaveTextContent(`You are not signed in, or your session has expired. Please sign in again to view ${subject}.`);
                expect(screen.getByRole('alert')).not.toHaveTextContent(/not available|administrator/i);
                expect(screen.getByRole('button', { name: 'Sign in' })).toBeInTheDocument();
            },
        );

        it('with auth disabled (not configured, or no provider), words the 401 as sign-in unavailable and offers no button', () => {
            const a = withAuth({ enabled: false, disabledReason: 'not-configured' }, <ErrorState subject="customers" variant="card" error={unauthorized} />);
            const text = screen.getByRole('alert').textContent ?? '';
            expect(text).toBe('You are not signed in, so customers could not be loaded. Sign-in is not available on this page; contact an administrator.');
            expect(text).not.toMatch(/session|expired|reload|please sign in/i);
            expect(screen.queryByRole('button', { name: 'Sign in' })).toBeNull();
            a.unmount();
            render(<ErrorState subject="customers" variant="card" error={unauthorized} />);
            expect(screen.getByRole('alert')).toHaveTextContent('Sign-in is not available on this page');
            expect(errorMessage('customers', unauthorized, false, false)).toContain('Sign-in is not available');
            expect(errorMessage('customers', unauthorized, false)).toContain('Please sign in again');
        });

        it('with auth disabled on an insecure origin, says sign-in needs a secure address', () => {
            withAuth({ enabled: false, disabledReason: 'insecure-origin' }, <ErrorState subject="customers" variant="card" error={unauthorized} />);
            const text = screen.getByRole('alert').textContent ?? '';
            expect(text).toBe('You are not signed in, so customers could not be loaded. Sign-in needs a secure (HTTPS) address; open this app over HTTPS or contact an administrator.');
            expect(text).not.toMatch(/session|expired|reload/i);
            expect(screen.queryByRole('button', { name: 'Sign in' })).toBeNull();
        });

        it('offers no sign-in for a 403, other errors or explicit messages, even with auth enabled', () => {
            const forbidden = { message: 'x', response: { status: 403 } };
            const a = withAuth({ enabled: true }, <ErrorState subject="things" error={forbidden} />);
            expect(a.container).not.toHaveTextContent('Sign in');
            a.unmount();
            withAuth({ enabled: true }, <ErrorState message="Could not save" />);
            expect(screen.queryByRole('button', { name: 'Sign in' })).toBeNull();
        });
    });
});
