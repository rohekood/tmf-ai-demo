import type { Meta, StoryObj } from '@storybook/react-vite';

import { Plus, Shield } from 'lucide-react';
import { DetailSection } from './DetailSection';
import { Button } from '../button/Button';

const meta = {
    title: 'Components/DetailSection',
    component: DetailSection,
    tags: ['autodocs'],
} satisfies Meta<typeof DetailSection>;

export default meta;
type Story = StoryObj<typeof meta>;

const rows = (
    <ul className="detail-list">
        <li>ada@example.com</li>
        <li>+44 20 7946 0958</li>
    </ul>
);

export const TitleOnly: Story = { args: { title: 'Basic Information', children: rows } };

export const WithCount: Story = { args: { title: 'Contact Mediums', count: 2, children: rows } };

export const WithCountLabel: Story = { args: { title: 'Pricing', count: 2, countLabel: 'Prices', children: rows } };

export const Empty: Story = {
    args: { title: 'Tax Exemptions', count: 0, emptyText: 'No tax exemptions', children: rows },
};

export const EmptyWithoutCount: Story = {
    args: { title: 'Credit Profile', isEmpty: true, emptyText: 'No credit profile', children: rows },
};

export const WithIcon: Story = {
    args: { title: 'Privacy Consents', icon: <Shield size={18} aria-hidden="true" />, count: 2, children: rows },
};

export const WithActions: Story = {
    args: {
        title: 'Interactions',
        children: rows,
        actions: (
            <Button variant="secondary" size="sm">
                <Plus size={16} aria-hidden="true" />
                <span>Log Interaction</span>
            </Button>
        ),
    },
};
