import { useEffect, useRef, useState, type MouseEvent } from 'react';
import { Outlet } from 'react-router-dom';
import { Sidebar } from './Sidebar';
import { Menu } from 'lucide-react';
import { useAuth } from '../../auth/context';
import './Layout.css';

export function Layout() {
    const { isLoading } = useAuth();
    const [isSidebarCollapsed, setIsSidebarCollapsed] = useState(false);
    const [isMobileMenuOpen, setIsMobileMenuOpen] = useState(false);

    const toggleRef = useRef<HTMLButtonElement>(null);
    const mainRef = useRef<HTMLElement>(null);
    const wasOpen = useRef(false);

    // Return focus to the toggle when the drawer closes (not on first render).
    useEffect(() => {
        if (wasOpen.current && !isMobileMenuOpen) toggleRef.current?.focus();
        wasOpen.current = isMobileMenuOpen;
    }, [isMobileMenuOpen]);

    useEffect(() => {
        if (!isMobileMenuOpen) return;
        const onKeyDown = (e: KeyboardEvent) => {
            if (e.key === 'Escape') setIsMobileMenuOpen(false);
        };
        document.addEventListener('keydown', onKeyDown);
        return () => document.removeEventListener('keydown', onKeyDown);
    }, [isMobileMenuOpen]);

    // The shell renders for both anonymous and authenticated users; per-route
    // <RequireAuth> guards protect non-public pages. We only wait here while the
    // session is still resolving.
    if (isLoading) {
        return (
            <div className="layout-loading">
                <div className="page-loader">
                    <div className="loader-spinner"></div>
                    <p>Loading session...</p>
                </div>
            </div>
        );
    }

    const toggleSidebarCollapse = () => {
        setIsSidebarCollapsed(!isSidebarCollapsed);
    };

    const toggleMobileMenu = () => {
        setIsMobileMenuOpen(!isMobileMenuOpen);
    };

    const closeMobileMenu = () => {
        setIsMobileMenuOpen(false);
    };

    // The skip link is the first focusable element. A plain "#main-content" href would change the
    // URL under the router, so move focus to <main> (tabIndex -1) ourselves.
    const skipToMain = (e: MouseEvent<HTMLAnchorElement>) => {
        e.preventDefault();
        mainRef.current?.focus();
    };

    return (
        <div className="layout">
            <a href="#main-content" className="skip-link" onClick={skipToMain}>
                Skip to main content
            </a>
            <Sidebar
                collapsed={isSidebarCollapsed}
                mobileOpen={isMobileMenuOpen}
                onToggleCollapse={toggleSidebarCollapse}
                onClose={closeMobileMenu}
            />
            <div className={`layout-main ${isSidebarCollapsed ? 'layout-main--collapsed' : ''}`}>
                <header className="layout-header">
                    <div className="layout-header-content">
                        <div className="layout-header-title">
                            {/* App branding, not the page heading — each page provides its own <h1>. */}
                            <div className="layout-header-brand">TMF Demo Dashboard</div>
                            <p className="layout-subtitle">Managed via Golang BFF & RabbitMQ</p>
                        </div>
                        <button
                            ref={toggleRef}
                            className="mobile-menu-toggle"
                            onClick={toggleMobileMenu}
                            aria-label="Toggle menu"
                            aria-expanded={isMobileMenuOpen}
                            aria-controls="app-sidebar"
                        >
                            <Menu size={24} />
                        </button>
                    </div>
                </header>
                <main id="main-content" ref={mainRef} tabIndex={-1} className="layout-content">
                    <Outlet />
                </main>
                {isMobileMenuOpen && (
                    <div
                        className="mobile-overlay"
                        onClick={closeMobileMenu}
                        aria-hidden="true"
                    />
                )}
            </div>
        </div>
    );
}
