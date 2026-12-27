import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { createMemoryRouter, RouterProvider } from 'react-router-dom'
import { RootErrorPage } from './RootErrorPage'

function renderWithLoaderError(thrown: unknown) {
    const router = createMemoryRouter(
        [{ path: '/', loader: () => { throw thrown }, element: <div />, errorElement: <RootErrorPage /> }],
        { initialEntries: ['/'] },
    )
    render(<RouterProvider router={router} />)
}

describe('RootErrorPage', () => {
    afterEach(() => {
        vi.restoreAllMocks()
        vi.unstubAllEnvs()
    })

    it('renders a bare main landmark with the heading, message and details in development', async () => {
        renderWithLoaderError(new Response('', { status: 500, statusText: 'Boom' }))
        expect(await screen.findByRole('heading', { level: 1, name: /something went wrong/i })).toBeInTheDocument()
        expect(screen.getByRole('main')).toContainElement(screen.getByRole('alert'))
        expect(screen.getByText('500 Boom')).toBeInTheDocument()
    })

    it('hides the details outside development', async () => {
        vi.stubEnv('DEV', false)
        renderWithLoaderError(new Error('secret'))
        await screen.findByRole('heading', { level: 1 })
        expect(screen.queryByText(/secret/)).not.toBeInTheDocument()
    })

    it('reloads the page from the reload button', async () => {
        const reload = vi.fn()
        vi.spyOn(window, 'location', 'get').mockReturnValue({ reload } as unknown as Location)
        renderWithLoaderError('x')
        await userEvent.click(await screen.findByRole('button', { name: /reload/i }))
        expect(reload).toHaveBeenCalledOnce()
    })
})
