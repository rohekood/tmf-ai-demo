import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, it, expect, vi } from 'vitest'
import type { ReactNode } from 'react'
import { Footer } from './Footer'
import { TopBar } from './TopBar'
import { Sidebar, type SidebarProps } from './Sidebar'

describe('Footer', () => {
    it('renders defaults without links', () => {
        render(<Footer version="1.2.3" />)
        expect(screen.getByText(new RegExp(`${new Date().getFullYear()} TMF Demo`))).toBeInTheDocument()
        expect(screen.getByText('Version 1.2.3')).toBeInTheDocument()
        expect(screen.queryByRole('link')).not.toBeInTheDocument()
    })
    it('renders custom company and safe external links', () => {
        render(<Footer version="1" companyName="Acme" className="x" links={[{ label: 'Docs', href: 'http://d' }]} />)
        expect(screen.getByText(/Acme/)).toBeInTheDocument()
        const link = screen.getByRole('link', { name: 'Docs' })
        expect(link).toHaveAttribute('href', 'http://d')
        expect(link).toHaveAttribute('rel', 'noopener noreferrer')
        expect(screen.getByRole('contentinfo')).toHaveClass('x')
    })
})

describe('TopBar', () => {
    it('renders title only', () => {
        render(<TopBar title="T" />)
        expect(screen.getByRole('heading', { name: 'T' })).toBeInTheDocument()
        expect(screen.queryByRole('button')).not.toBeInTheDocument()
    })
    it('renders subtitle, actions and a working mobile toggle', async () => {
        const toggle = vi.fn()
        render(<TopBar title="T" subtitle="sub" actions={<span>act</span>} onToggleMobileMenu={toggle} className="c" />)
        expect(screen.getByText('sub')).toBeInTheDocument()
        expect(screen.getByText('act')).toBeInTheDocument()
        await userEvent.click(screen.getByRole('button', { name: 'Toggle menu' }))
        expect(toggle).toHaveBeenCalledTimes(1)
        expect(screen.getByRole('banner')).toHaveClass('c')
    })
    it('hides the toggle while the mobile menu is open', () => {
        render(<TopBar title="T" isMobileMenuOpen onToggleMobileMenu={() => {}} />)
        expect(screen.queryByRole('button')).not.toBeInTheDocument()
    })
})

describe('design-system Sidebar', () => {
    const renderLink: SidebarProps['renderLink'] = (item, children: ReactNode, cls) => <a href={item.path} className={cls}>{children}</a>
    const base: SidebarProps = {
        collapsed: false, onToggleCollapse: () => {}, renderLink,
        navGroups: [
            { title: 'Main', items: [{ path: '/a', label: 'Alpha', icon: <i />, isActive: true }, { path: '/b', label: 'Beta', icon: <i /> }] },
            { items: [{ path: '/c', label: 'Gamma', icon: <i /> }] },
        ],
    }

    it('renders groups, titles, active state and connected status', () => {
        const { container } = render(<Sidebar {...base} mobileOpen className="k" />)
        expect(screen.getByText('Main')).toBeInTheDocument()
        expect(screen.getByRole('link', { name: 'Alpha' })).toHaveClass('sidebar-nav-item--active')
        expect(screen.getByRole('link', { name: 'Beta' })).not.toHaveClass('sidebar-nav-item--active')
        expect(screen.getByText('Connected')).toBeInTheDocument()
        expect(container.querySelector('aside')).toHaveClass('sidebar--open', 'k')
        expect(screen.getByText('Demo UI')).toBeInTheDocument()
    })

    it('collapsed hides labels and titles, and the toggle fires', async () => {
        const toggle = vi.fn()
        render(<Sidebar {...base} collapsed onToggleCollapse={toggle} appName="App" />)
        expect(screen.queryByText('Main')).not.toBeInTheDocument()
        expect(screen.getByText('App')).toHaveClass('sr-only')
        expect(screen.queryByText('Connected')).not.toBeInTheDocument()
        expect(screen.getByTitle('Alpha')).toBeInTheDocument()
        await userEvent.click(screen.getByTitle('Expand Sidebar'))
        expect(toggle).toHaveBeenCalled()
    })

    it('shows a login prompt for anonymous users', async () => {
        const onLogin = vi.fn()
        render(<Sidebar {...base} onLogin={onLogin} />)
        await userEvent.click(screen.getByRole('button', { name: /log in/i }))
        expect(onLogin).toHaveBeenCalled()
    })
    it('anonymous without onLogin, collapsed, or loading shows no prompt', () => {
        const { rerender } = render(<Sidebar {...base} />)
        expect(screen.queryByText('Please login to continue')).not.toBeInTheDocument()
        rerender(<Sidebar {...base} collapsed onLogin={() => {}} />)
        expect(screen.queryByText('Please login to continue')).not.toBeInTheDocument()
        rerender(<Sidebar {...base} isLoading onLogin={() => {}} />)
        expect(screen.queryByText('Please login to continue')).not.toBeInTheDocument()
    })

    it('authenticated user with picture and logout', async () => {
        const onLogout = vi.fn()
        render(<Sidebar {...base} isAuthenticated onLogout={onLogout} user={{ name: 'Ann', email: 'a@x', picture: 'http://p' }} />)
        expect(screen.getByAltText('Ann')).toHaveAttribute('src', 'http://p')
        expect(screen.getByText('a@x')).toBeInTheDocument()
        await userEvent.click(screen.getByTitle('Log out'))
        expect(onLogout).toHaveBeenCalled()
    })
    it('authenticated without picture uses initial / U, and no logout button without handler', () => {
        const { rerender } = render(<Sidebar {...base} isAuthenticated user={{ name: 'Bob' }} />)
        expect(screen.getByText('B')).toBeInTheDocument()
        expect(screen.queryByTitle('Log out')).not.toBeInTheDocument()
        rerender(<Sidebar {...base} isAuthenticated />)
        expect(screen.getByText('U')).toBeInTheDocument()
    })
    it('authenticated and collapsed hides details', () => {
        render(<Sidebar {...base} collapsed isAuthenticated onLogout={() => {}} user={{ name: 'Cy', email: 'c@x' }} />)
        expect(screen.queryByText('c@x')).not.toBeInTheDocument()
        expect(screen.queryByTitle('Log out')).not.toBeInTheDocument()
    })
})
