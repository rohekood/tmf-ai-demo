import { render, screen } from '@testing-library/react';
import { MemoryRouter } from 'react-router-dom';
import { describe, expect, it } from 'vitest';
import { PageHeader } from './PageHeader';

const renderHeader = (props: Parameters<typeof PageHeader>[0]) =>
    render(<MemoryRouter><PageHeader {...props} /></MemoryRouter>);

describe('PageHeader', () => {
    it('renders the title as the level-1 heading and nothing optional by default', () => {
        const { container } = renderHeader({ title: 'Customers' });
        expect(screen.getByRole('heading', { level: 1, name: 'Customers' })).toBeInTheDocument();
        expect(screen.queryByRole('link')).toBeNull();
        expect(container.querySelector('.page-subtitle')).toBeNull();
        expect(container.querySelector('.page-actions')).toBeNull();
    });

    it('renders subtitle, badges and actions', () => {
        renderHeader({
            title: 'Offer',
            subtitle: 'Some text',
            badges: <span>Bundle</span>,
            actions: <button>Edit</button>,
        });
        expect(screen.getByText('Some text')).toHaveClass('page-subtitle');
        expect(screen.getByText('Bundle').parentElement).toHaveClass('page-header-title');
        expect(screen.getByRole('button', { name: 'Edit' }).parentElement).toHaveClass('page-actions');
    });

    it('renders a back link above the title', () => {
        renderHeader({ title: 'Detail', backTo: { to: '/catalog/catalogs', label: 'Back to Catalogs' } });
        const link = screen.getByRole('link', { name: 'Back to Catalogs' });
        expect(link).toHaveAttribute('href', '/catalog/catalogs');
        expect(link).toHaveClass('back-link');
    });
});
