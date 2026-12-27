import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { createMemoryRouter, RouterProvider } from 'react-router-dom'
import { RouteErrorBoundary } from './RouteErrorBoundary'

function renderWithLoaderError(thrown: unknown) {
    const router = createMemoryRouter(
        [{ path: '/', loader: () => { throw thrown }, element: <div />, errorElement: <RouteErrorBoundary /> }],
        { initialEntries: ['/'] },
    )
    render(<RouterProvider router={router} />)
}

describe('RouteErrorBoundary', () => {
    afterEach(() => vi.restoreAllMocks())

    it('shows the status of a thrown route response', async () => {
        renderWithLoaderError(new Response('', { status: 503, statusText: 'Unavailable' }))
        expect(await screen.findByText('503 Unavailable')).toBeInTheDocument()
    })

    it('shows the stack of a thrown Error, or its message when it has no stack', async () => {
        const error = new Error('no stack here')
        error.stack = undefined
        renderWithLoaderError(error)
        expect(await screen.findByText('no stack here')).toBeInTheDocument()
    })

    it('stringifies a thrown non-error value', async () => {
        renderWithLoaderError('plain string')
        expect(await screen.findByText('plain string')).toBeInTheDocument()
    })

    it('reloads the page from the reload button', async () => {
        const reload = vi.fn()
        vi.spyOn(window, 'location', 'get').mockReturnValue({ reload } as unknown as Location)
        renderWithLoaderError('x')
        await userEvent.click(await screen.findByRole('button', { name: /reload/i }))
        expect(reload).toHaveBeenCalledOnce()
    })
})
