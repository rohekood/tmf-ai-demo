import { lazy } from 'react'
import { act, render, screen } from '@testing-library/react'
import { describe, it, expect } from 'vitest'
import { LazyRoute } from './LazyRoute'

describe('LazyRoute', () => {
    it('shows the PageLoader while the lazy page is pending, then the page', async () => {
        let resolve!: (m: { default: () => React.ReactNode }) => void
        const Page = lazy(() => new Promise<{ default: () => React.ReactNode }>(r => { resolve = r }))
        const { container } = render(<LazyRoute><Page /></LazyRoute>)

        expect(container.querySelector('.page-loader')).not.toBeNull()
        expect(screen.queryByText('loaded page')).toBeNull()

        await act(async () => { resolve({ default: () => <p>loaded page</p> }) })

        expect(screen.getByText('loaded page')).toBeInTheDocument()
        expect(container.querySelector('.page-loader')).toBeNull()
    })

    it('renders non-suspending children directly', () => {
        const { container } = render(<LazyRoute><p>ready</p></LazyRoute>)
        expect(screen.getByText('ready')).toBeInTheDocument()
        expect(container.querySelector('.page-loader')).toBeNull()
    })
})
