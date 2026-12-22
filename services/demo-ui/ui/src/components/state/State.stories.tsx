import type { Meta, StoryObj } from '@storybook/react-vite';
import { Link } from 'react-router-dom';
import { LoadingState } from './LoadingState';
import { ErrorState } from './ErrorState';
import { EmptyState } from './EmptyState';
import { Package } from 'lucide-react';

const meta = {
    title: 'Components/State',
    tags: ['autodocs'],
    decorators: [(Story) => <div style={{ maxWidth: 640 }}><Story /></div>],
} satisfies Meta;

export default meta;
type Story = StoryObj<typeof meta>;

export const LoadingPage: Story = { render: () => <LoadingState subject="catalog" /> };
export const LoadingCard: Story = { render: () => <LoadingState subject="customers" variant="card" /> };

export const LoadingBare: Story = { render: () => <LoadingState variant="bare" /> };

export const ErrorPage: Story = {
    render: () => (
        <ErrorState subject="catalog" error={new Error('Request failed with status code 500')}>
            <Link to="/catalog/catalogs" className="btn btn-primary">Back to Catalogs</Link>
        </ErrorState>
    ),
};
export const ErrorWithRetry: Story = {
    render: () => (
        <ErrorState subject="cart" error={new Error('Request failed with status code 500')} onRetry={() => undefined}>
            <Link to="/order/qualify" className="btn-link">Check Availability</Link>
        </ErrorState>
    ),
};
export const NotFoundPage: Story = {
    render: () => (
        <ErrorState subject="catalog">
            <Link to="/catalog/catalogs" className="btn btn-primary">Back to Catalogs</Link>
        </ErrorState>
    ),
};
export const ErrorCard: Story = {
    render: () => <ErrorState subject="customers" error={new Error('Network Error')} variant="card" />,
};
export const CustomMessageCard: Story = {
    render: () => <ErrorState message="Name is required" variant="card" />,
};

export const EmptyCard: Story = {
    render: () => (
        <EmptyState
            icon={<Package size={48} />}
            title="No product specifications found."
            description="Create a specification to get started."
            action={<Link to="/catalog/specifications/new" className="btn btn-primary">Create your first specification</Link>}
        />
    ),
};

export const EmptyBare: Story = {
    render: () => (
        <div className="card">
            <EmptyState bare icon={<Package size={48} />} title="No categories found." />
        </div>
    ),
};

export const Api404Page: Story = {
    render: () => (
        <ErrorState subject="catalog" error={{ message: 'Request failed with status code 404', response: { status: 404 } }}>
            <Link to="/catalog/catalogs" className="btn btn-primary">Back to Catalogs</Link>
        </ErrorState>
    ),
};
