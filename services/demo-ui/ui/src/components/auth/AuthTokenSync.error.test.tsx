import { render, waitFor } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import { AuthTokenSync } from './AuthTokenSync'
import * as clientApi from '../../api/client'

vi.mock('../../auth/context', () => ({
    useAuth: () => ({
        isAuthenticated: true,
        isLoading: false,
        loginWithRedirect: vi.fn(),
        getAccessTokenSilently: () => Promise.reject(new Error('expired')),
    }),
}))

describe('AuthTokenSync failure path', () => {
    it('logs and clears the token when silent token retrieval fails', async () => {
        const setToken = vi.spyOn(clientApi, 'setAuthToken')
        const markReady = vi.spyOn(clientApi, 'markAuthReady')
        const err = vi.spyOn(console, 'error').mockImplementation(() => {})
        render(<AuthTokenSync />)
        await waitFor(() => expect(setToken).toHaveBeenCalledWith(null))
        expect(markReady).toHaveBeenCalled()
        expect(err).toHaveBeenCalledWith('Error getting auth token', expect.any(Error))
        err.mockRestore()
    })
})
