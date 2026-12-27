import { useMemo, type ReactNode } from 'react';
import { Auth0Provider, useAuth0 } from '@auth0/auth0-react';
import { AuthContext, fallbackAuthClient, type AuthClient, type AuthDisabledReason } from './context';
import { getRuntimeConfig } from '../config/runtime';
import { LocalAuthProvider } from './LocalAuthProvider';
import { clearAllQualifiedServices } from '../features/ordering/storage';
import { useSessionCleanup } from './useSessionCleanup';
import { safeReturnTo } from './returnTo';

const isSecureOrigin = () => {
  const host = window.location.hostname;
  return window.isSecureContext || host === 'localhost' || host === '127.0.0.1';
};

const isAuthConfigured = () => {
  const cfg = getRuntimeConfig();
  return Boolean(cfg.auth0Domain && cfg.auth0ClientId && cfg.auth0Audience);
};

const getDisabledReason = (): AuthDisabledReason => {
  if (!isSecureOrigin()) return 'insecure-origin';
  if (!isAuthConfigured()) return 'not-configured';
  return null;
};

function AuthBridge({ children }: { children: ReactNode }) {
  const auth0 = useAuth0();
  const ownerVerified = useSessionCleanup(auth0.isAuthenticated, auth0.isLoading, auth0.user?.sub);

  const authClient = useMemo<AuthClient>(() => ({
    enabled: true,
    disabledReason: null,
    isAuthenticated: auth0.isAuthenticated,
    isLoading: auth0.isLoading,
    ownerVerified,
    user: auth0.user,
    loginWithRedirect: auth0.loginWithRedirect,
    logout: (options) => {
      clearAllQualifiedServices();
      return auth0.logout(options);
    },
    getAccessTokenSilently: auth0.getAccessTokenSilently,
  }), [auth0, ownerVerified]);

  return <AuthContext.Provider value={authClient}>{children}</AuthContext.Provider>;
}

export function AuthProvider({ children }: { children: ReactNode }) {
  // DEV ONLY. The condition is written inline on purpose: Vite replaces import.meta.env with
  // literals, so in a production build (or with the flag off) this branch and everything it
  // imports is dead code and is removed from the bundle. A shared helper would not be folded.
  // Not part of the runtime config (editable in the browser); see devAuth.ts.
  if (import.meta.env.VITE_DEV_LOCAL_AUTH === 'true' && import.meta.env.MODE !== 'production') return <LocalAuthProvider>{children}</LocalAuthProvider>;

  const cfg = getRuntimeConfig();
  const domain = cfg.auth0Domain;
  const clientId = cfg.auth0ClientId;
  const audience = cfg.auth0Audience;

  const disabledReason = getDisabledReason();
  if (disabledReason) {
    if (disabledReason === 'insecure-origin') {
      console.warn(`Auth0 disabled for origin ${window.location.origin}. Use HTTPS or localhost.`);
    } else {
      console.warn('Auth0 configuration missing, check AUTH0_* runtime env vars.');
    }

    return (
      <AuthContext.Provider value={{ ...fallbackAuthClient, disabledReason }}>
        {children}
      </AuthContext.Provider>
    );
  }

  return (
    <Auth0Provider
      domain={domain}
      clientId={clientId}
      authorizationParams={{
        redirect_uri: window.location.origin,
        audience,
      }}
      // Persist the session across full page reloads. Without this the default
      // in-memory cache drops the session on refresh and silent re-auth fails,
      // bouncing the user back to the login screen.
      cacheLocation="localstorage"
      useRefreshTokens={true}
      // Same as the SDK default (replaceState, no reload) but the destination is validated.
      onRedirectCallback={(appState) => {
        try {
          window.history.replaceState({}, document.title, safeReturnTo(appState?.returnTo));
        } catch {
          // A rejected destination must never break the login callback.
          window.history.replaceState({}, document.title, '/');
        }
      }}
    >
      <AuthBridge>{children}</AuthBridge>
    </Auth0Provider>
  );
}
