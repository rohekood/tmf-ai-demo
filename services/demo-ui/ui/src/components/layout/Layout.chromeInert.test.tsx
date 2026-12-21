import { render, screen, act } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { useState } from 'react'
import { Layout } from './Layout'
import { useInertAppChrome } from './appChromeInert'

vi.mock('../../auth/context', () => ({
    useAuth: () => ({
        isAuthenticated: true, isLoading: false, user: { name: 'T' },
        logout: vi.fn(), loginWithRedirect: vi.fn(), }),
}))
vi.mock('../../features/ordering/CartBadge', () => ({ CartBadge: () => null }))

function Page({ id }: { id: string }) {
    const [on, setOn] = useState(false)
    useInertAppChrome(on)
    return <button onClick={() => setOn((v) => !v)}>{`toggle-${id}`}</button>
}

const renderLayout = () =>
    render(
        <MemoryRouter>
            <Routes>
                <Route element={<Layout />}>
                    <Route index element={<><Page id="a" /><Page id="b" /></>} />
                </Route>
            </Routes>
        </MemoryRouter>,
    )

const chrome = (c: HTMLElement) => ({
    skip: c.querySelector('.skip-link')!,
    aside: c.querySelector('aside')!,
    header: c.querySelector('header')!,
    main: c.querySelector('main')!,
    wrap: c.querySelector('.layout-main')!,
})

describe('useInertAppChrome', () => {
    it('inerts the skip link, sidebar and header but never <main> or its wrapper', () => {
        const { container } = renderLayout()
        const c = chrome(container)
        expect(c.skip).not.toHaveAttribute('inert')
        act(() => screen.getByText('toggle-a').click())
        expect(c.skip).toHaveAttribute('inert')
        expect(c.aside).toHaveAttribute('inert')
        expect(c.header).toHaveAttribute('inert')
        expect(c.main).not.toHaveAttribute('inert')
        expect(c.main.closest('[inert]')).toBeNull()
        act(() => screen.getByText('toggle-a').click())
        expect(container.querySelectorAll('[inert]')).toHaveLength(0)
    })

    it('stays inert until every requester has released', () => {
        const { container } = renderLayout()
        act(() => screen.getByText('toggle-a').click())
        act(() => screen.getByText('toggle-b').click())
        act(() => screen.getByText('toggle-a').click())
        expect(chrome(container).header).toHaveAttribute('inert')
        act(() => screen.getByText('toggle-b').click())
        expect(chrome(container).header).not.toHaveAttribute('inert')
    })

    it('releases when the requesting page unmounts', () => {
        const { container, unmount } = renderLayout()
        act(() => screen.getByText('toggle-a').click())
        expect(chrome(container).skip).toHaveAttribute('inert')
        unmount()
    })

    it('is a no-op outside a Layout', () => {
        function Lone() { useInertAppChrome(true); return <p>lone</p> }
        render(<Lone />)
        expect(screen.getByText('lone')).toBeInTheDocument()
    })
})
