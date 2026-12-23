import type { Meta, StoryObj } from '@storybook/react-vite';

import { LoadingState } from './LoadingState';
import { ErrorState } from './ErrorState';
import { EmptyState } from './EmptyState';
import { Package } from 'lucide-react';
import { ButtonLink } from '../button/Button';

const serverError = Object.assign(new Error('Request failed with status code 500'), { response: { status: 500 } });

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
        <ErrorState subject="catalog" error={serverError}>
            <ButtonLink variant="primary" to="/catalog/catalogs">Back to Catalogs</ButtonLink>
        </ErrorState>
    ),
};
export const ErrorWithRetry: Story = {
    render: () => (
        <ErrorState subject="cart" error={serverError} onRetry={() => undefined}>
            <ButtonLink variant="link" to="/order/qualify">Check Availability</ButtonLink>
        </ErrorState>
    ),
};
export const NotFoundPage: Story = {
    render: () => (
        <ErrorState subject="catalog">
            <ButtonLink variant="primary" to="/catalog/catalogs">Back to Catalogs</ButtonLink>
        </ErrorState>
    ),
};
export const ErrorCard: Story = {
    render: () => <ErrorState subject="customers" error={Object.assign(new Error('Network Error'), { code: 'ERR_NETWORK' })} variant="card" />,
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
            action={<ButtonLink variant="primary" to="/catalog/specifications/new">Create your first specification</ButtonLink>}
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
            <ButtonLink variant="primary" to="/catalog/catalogs">Back to Catalogs</ButtonLink>
        </ErrorState>
    ),
};
