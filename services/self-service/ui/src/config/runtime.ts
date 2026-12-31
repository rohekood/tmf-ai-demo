// Product name shown in the title, header and sidebar when none is configured (neutral on purpose).
export const DEFAULT_APP_NAME = 'TMF Self-Service';

type RuntimeConfig = {
  auth0Domain: string;
  auth0ClientId: string;
  auth0Audience: string;
  apiUrl: string;
  appName: string;
};

type WindowWithConfig = Window & {
  __APP_CONFIG__?: {
    AUTH0_DOMAIN?: string;
    AUTH0_CLIENT_ID?: string;
    AUTH0_AUDIENCE?: string;
    API_URL?: string;
    APP_NAME?: string;
  };
};

// API_URL is the origin that serves the `/api/...` and `/ws/...` paths the client requests
// (empty = the page's own origin, where nginx proxies both to the BFF). Request paths already
// start with `/api`, so a trailing slash or `/api` suffix is dropped here: the base URL can
// never double-prefix them.
const toApiOrigin = (raw: string): string => raw.replace(/\/+$/, '').replace(/\/api$/, '');

export const getRuntimeConfig = (): RuntimeConfig => {
  const w = (typeof window !== 'undefined' ? window : undefined) as WindowWithConfig | undefined;
  const cfg = w?.__APP_CONFIG__;

  return {
    auth0Domain: cfg?.AUTH0_DOMAIN || import.meta.env.VITE_AUTH0_DOMAIN || '',
    auth0ClientId: cfg?.AUTH0_CLIENT_ID || import.meta.env.VITE_AUTH0_CLIENT_ID || '',
    auth0Audience: cfg?.AUTH0_AUDIENCE || import.meta.env.VITE_AUTH0_AUDIENCE || '',
    apiUrl: toApiOrigin(cfg?.API_URL || import.meta.env.VITE_API_URL || ''),
    appName: cfg?.APP_NAME || import.meta.env.VITE_APP_NAME || DEFAULT_APP_NAME,
  };
};