import { describe, it, expect, afterEach, vi } from 'vitest';
import { devIssuerUrl } from './devAuth';

describe('devAuth', () => {
  afterEach(() => vi.unstubAllEnvs());

  it('defaults the issuer URL and trims trailing slashes', () => {
    expect(devIssuerUrl()).toBe('http://localhost:9000');
    vi.stubEnv('VITE_DEV_AUTH_ISSUER_URL', 'http://issuer.test:9000//');
    expect(devIssuerUrl()).toBe('http://issuer.test:9000');
  });
});
