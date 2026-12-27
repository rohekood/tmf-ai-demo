import { createContext, useContext } from 'react';

type AuthUser = {
  name?: string;
  email?: string;
  picture?: string;
};

type LoginOptions = {
  authorizationParams?: {
    screen_hint?: string;
  };
  /** Arbitrary state restored after the login redirect (e.g. returnTo path). */
  appState?: {
    returnTo?: string;
  };
};

type LogoutOptions = {
  logoutParams?: {
    returnTo?: string;
  };
};

export type AuthDisabledReason = 'insecure-origin' | 'not-configured' | null;

export type AuthClient = {
  enabled: boolean;
  /** When `enabled` is false, why auth is unavailable. */
  disabledReason?: AuthDisabledReason;
  isAuthenticated: boolean;
  isLoading: boolean;
  /** False while the signed-in user's ownership of the stored cart is still being checked: cart reads must wait. */
  ownerVerified: boolean;
  user?: AuthUser;
  loginWithRedirect: (options?: LoginOptions) => Promise<void>;
  logout: (options?: LogoutOptions) => void;
  /** `cacheMode: 'off'` forces a refresh instead of returning the cached token. */
  getAccessTokenSilently: (options?: { cacheMode?: 'on' | 'off' | 'cache-only' }) => Promise<string>;
};

const insecureOriginMessage = 'Auth0 is disabled on insecure origins. Use HTTPS or localhost.';

export const fallbackAuthClient: AuthClient = {
  enabled: false,
  isAuthenticated: false,
  isLoading: false,
  ownerVerified: true,
  user: undefined,
  loginWithRedirect: async () => {
    console.warn(insecureOriginMessage);
  },
  logout: () => {
    console.warn(insecureOriginMessage);
  },
  getAccessTokenSilently: async () => {
    throw new Error(insecureOriginMessage);
  },
};

export const AuthContext = createContext<AuthClient>(fallbackAuthClient);

export function useAuth() {
  return useContext(AuthContext);
}
