import type { Meta, StoryObj } from '@storybook/react-vite';
import { Link } from 'react-router-dom';
import { Edit, Plus } from 'lucide-react';
import { PageHeader } from './PageHeader';
import { StatusBadge } from '../StatusBadge/StatusBadge';

const meta = {
    title: 'Components/PageHeader',
    component: PageHeader,
    tags: ['autodocs'],
} satisfies Meta<typeof PageHeader>;

export default meta;
type Story = StoryObj<typeof meta>;

export const TitleOnly: Story = { args: { title: 'Categories' } };

export const ListPage: Story = {
    args: {
        title: 'Product Catalogs',
        subtitle: 'Organizational collections of product offerings',
        actions: (
            <Link to="/catalog/catalogs/new" className="btn btn-primary">
                <Plus size={18} />
                <span>New Catalog</span>
            </Link>
        ),
    },
};

export const DetailPage: Story = {
    args: {
        title: 'Fibre 500',
        subtitle: 'FIB-500',
        backTo: { to: '/catalog/offerings', label: 'Back to Offerings' },
        badges: (
            <>
                <StatusBadge status="Bundle" tone="info" />
                <StatusBadge status="Sellable" tone="success" />
            </>
        ),
        actions: (
            <Link to="/catalog/offerings/1/edit" className="btn btn-secondary">
                <Edit size={18} />
                <span>Edit Offering</span>
            </Link>
        ),
    },
};

export const WithBackLinkOnly: Story = {
    args: { title: 'Onboard Customer', backTo: { to: '/customers', label: 'Back to Customers' } },
};
