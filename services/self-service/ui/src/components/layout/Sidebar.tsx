import { useEffect, useRef } from 'react';
import { NavLink } from 'react-router-dom';
import { Users, Building2, Bug, ChevronRight, ChevronsLeft, ChevronsRight, X, BookOpen, Package, ShoppingCart, FolderTree, ShoppingBag, MapPin, PackageCheck, Bell } from 'lucide-react';
import { LoginButton } from '../auth/LoginButton';
import { LogoutButton } from '../auth/LogoutButton';
import { useAuth } from '../../auth/context';
import { claimImageUrl, claimInitial, claimString } from '../../lib/claims';
import { CartBadge } from '../../features/ordering/CartBadge';
import { useApiHealth } from '../../hooks/useApiHealth';
import { useMyProductsAvailable } from '../../features/products/api';
import { useMyNotificationsAvailable } from '../../features/engagement/api';
import { ApiStatus } from './ApiStatus';
import { getRuntimeConfig } from '../../config/runtime';
import './Sidebar.css';

interface NavItemProps {
    to: string;
    icon: React.ReactNode;
    label: string;
    title?: string;
    badge?: React.ReactNode;
    onNavigate: () => void;
}

function NavItem({ to, icon, label, title, badge, onNavigate }: NavItemProps) {
    return (
        <NavLink
            to={to}
            title={title}
            onClick={onNavigate}
            className={({ isActive }) =>
                `sidebar-nav-item ${isActive ? 'sidebar-nav-item--active' : ''}`
            }
        >
            <span className="sidebar-nav-icon" aria-hidden="true">{icon}</span>
            {label && <span className="sidebar-nav-label">{label}</span>}
            {badge}
            {label && <ChevronRight className="sidebar-nav-arrow" size={16} aria-hidden="true" />}
        </NavLink>
    );
}

interface SidebarProps {
    collapsed: boolean;
    mobileOpen: boolean;
    onToggleCollapse: () => void;
    /** Closes the mobile drawer; called when a nav link is activated or the close control is used. */
    onClose: () => void;
    /** The app chrome is inert while a page shows its own modal surface (appChromeInert.tsx). */
    inert?: boolean;
}

export function Sidebar({ collapsed, mobileOpen, onToggleCollapse, onClose, inert }: SidebarProps) {
  const { appName } = getRuntimeConfig();
    const { user, isAuthenticated, isLoading } = useAuth();
    const userName = claimString(user?.name);
    const userEmail = claimString(user?.email);
    const userPicture = claimImageUrl(user?.picture);
    const apiHealth = useApiHealth();
    // Hidden once the BFF answers 404 for the route (product inventory not deployed).
    const hasMyProducts = useMyProductsAvailable(isAuthenticated);
    // Hidden once the BFF answers 404 for the route (customer engagement not deployed).
    const hasMyNotifications = useMyNotificationsAvailable(isAuthenticated);
    const closeRef = useRef<HTMLButtonElement>(null);

    // Move focus into the drawer when it opens so keyboard users land in it.
    useEffect(() => {
        if (mobileOpen) closeRef.current?.focus();
    }, [mobileOpen]);

    return (
        <aside id="app-sidebar" inert={inert} className={`sidebar ${collapsed ? 'sidebar--collapsed' : ''} ${mobileOpen ? 'sidebar--open' : ''}`}>
            {mobileOpen && (
                <button
                    ref={closeRef}
                    type="button"
                    className="sidebar-close"
                    onClick={onClose}
                    aria-label="Close menu"
                >
                    <X size={20} aria-hidden="true" />
                </button>
            )}
            <div className="sidebar-brand">
                <div className="sidebar-logo">
                    <span className="sidebar-logo-text">TMF</span>
                </div>
                {!collapsed && <span className="sidebar-brand-name">{appName}</span>}
                {collapsed && <span className="sidebar-brand-name sr-only">{appName}</span>}
            </div>

            <nav className="sidebar-nav">
                {/* Management & Product Catalog are authenticated-only. Anonymous
                    visitors only see the public Check Availability entry. */}
                {isAuthenticated && (
                    <>
                        <div className="sidebar-nav-section" role="group" aria-labelledby={collapsed ? undefined : "sidebar-section-management"} aria-label={collapsed ? "Management" : undefined}>
                            {!collapsed && <div id="sidebar-section-management" className="sidebar-nav-title">Management</div>}
                            <NavItem
                                onNavigate={onClose}
                                to="/parties"
                                icon={<Users size={20} />}
                                label={collapsed ? "" : "Parties"}
                                title={collapsed ? "Parties" : undefined}
                            />
                            <NavItem
                                onNavigate={onClose}
                                to="/customers"
                                icon={<Building2 size={20} />}
                                label={collapsed ? "" : "Customers"}
                                title={collapsed ? "Customers" : undefined}
                            />
                        </div>

                        <div className="sidebar-nav-section" role="group" aria-labelledby={collapsed ? undefined : "sidebar-section-catalog"} aria-label={collapsed ? "Product Catalog" : undefined}>
                            {!collapsed && <div id="sidebar-section-catalog" className="sidebar-nav-title">Product Catalog</div>}
                            <NavItem
                                onNavigate={onClose}
                                to="/catalog/catalogs"
                                icon={<BookOpen size={20} />}
                                label={collapsed ? "" : "Catalogs"}
                                title={collapsed ? "Catalogs" : undefined}
                            />
                            <NavItem
                                onNavigate={onClose}
                                to="/catalog/categories"
                                icon={<FolderTree size={20} />}
                                label={collapsed ? "" : "Categories"}
                                title={collapsed ? "Categories" : undefined}
                            />
                            <NavItem
                                onNavigate={onClose}
                                to="/catalog/specifications"
                                icon={<Package size={20} />}
                                label={collapsed ? "" : "Specifications"}
                                title={collapsed ? "Specifications" : undefined}
                            />
                            <NavItem
                                onNavigate={onClose}
                                to="/catalog/offerings"
                                icon={<ShoppingCart size={20} />}
                                label={collapsed ? "" : "Offerings"}
                                title={collapsed ? "Offerings" : undefined}
                            />
                        </div>
                    </>
                )}

                <div className="sidebar-nav-section" role="group" aria-labelledby={collapsed ? undefined : "sidebar-section-ordering"} aria-label={collapsed ? "Ordering" : undefined}>
                    {!collapsed && <div id="sidebar-section-ordering" className="sidebar-nav-title">Ordering</div>}
                    <NavItem
                        onNavigate={onClose}
                        to="/order/qualify"
                        icon={<MapPin size={20} />}
                        label={collapsed ? "" : "Check Availability"}
                        title={collapsed ? "Check Availability" : undefined}
                    />
                    {isAuthenticated && (
                        <>
                        <NavItem
                            onNavigate={onClose}
                            to="/order/cart"
                            icon={<ShoppingBag size={20} />}
                            label={collapsed ? "" : "Shopping Cart"}
                            title={collapsed ? "Shopping Cart" : undefined}
                            badge={!collapsed && <CartBadge />}
                        />
                        {hasMyProducts && (
                            <NavItem
                                onNavigate={onClose}
                                to="/my-products"
                                icon={<PackageCheck size={20} />}
                                label={collapsed ? "" : "My products"}
                                title={collapsed ? "My products" : undefined}
                            />
                        )}
                        {hasMyNotifications && (
                            <NavItem
                                onNavigate={onClose}
                                to="/my-notifications"
                                icon={<Bell size={20} />}
                                label={collapsed ? "" : "Notifications"}
                                title={collapsed ? "Notifications" : undefined}
                            />
                        )}
                        </>
                    )}
                </div>

                {isAuthenticated && (
                    <div className="sidebar-nav-section" role="group" aria-labelledby={collapsed ? undefined : "sidebar-section-developer"} aria-label={collapsed ? "Developer" : undefined}>
                        {!collapsed && <div id="sidebar-section-developer" className="sidebar-nav-title">Developer</div>}
                        <NavItem
                            onNavigate={onClose}
                            to="/debug"
                            icon={<Bug size={20} />}
                            label={collapsed ? "" : "Debug Console"}
                            title={collapsed ? "Debug Console" : undefined}
                        />
                    </div>
                )}
            </nav>

            <div className="sidebar-footer">
                <div className="sidebar-user-section">
                    {!isLoading && (
                        isAuthenticated ? (
                            <div className="sidebar-user-card">
                                <div className="sidebar-user-avatar-wrapper">
                                    <div className="sidebar-user-avatar">
                                        {userPicture ? (
                                            <img src={userPicture} alt={userName || 'User'} className="sidebar-user-avatar-img" />
                                        ) : (
                                            <span className="sidebar-user-avatar-fallback">
                                                {claimInitial(user?.name, user?.email)}
                                            </span>
                                        )}
                                    </div>
                                </div>
                                {!collapsed && (
                                    <>
                                        <div className="sidebar-user-info" role="group" aria-label="User details">
                                            <span className="sidebar-user-name" title={userName}>{userName}</span>
                                            <span className="sidebar-user-email" title={userEmail}>{userEmail}</span>
                                        </div>
                                        <LogoutButton />
                                    </>
                                )}
                            </div>
                        ) : (
                            !collapsed && (
                                <div className="sidebar-login-prompt">
                                    <p className="sidebar-login-text">Please login to continue</p>
                                    <LoginButton />
                                </div>
                            )
                        )
                    )}
                </div>

                <ApiStatus state={apiHealth} collapsed={collapsed} />

                <button
                    className="sidebar-collapse-toggle"
                    onClick={onToggleCollapse}
                    title={collapsed ? "Expand Sidebar" : "Collapse Sidebar"}
                >
                    {collapsed ? (
                        <ChevronsRight size={20} />
                    ) : (
                        <ChevronsLeft size={20} />
                    )}
                </button>
            </div>


        </aside>
    );
}
