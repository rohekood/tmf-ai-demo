import type { Meta, StoryObj } from '@storybook/react-vite';
import { Eye, Plus, Trash2 } from 'lucide-react';
import { Button, ButtonLink } from './Button';

const meta = {
    title: 'Components/Button',
    component: Button,
    tags: ['autodocs'],
    args: { children: 'Save changes' },
} satisfies Meta<typeof Button>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Primary: Story = { args: { variant: 'primary' } };
export const Secondary: Story = { args: { variant: 'secondary' } };
export const Ghost: Story = { args: { variant: 'ghost' } };
export const Success: Story = { args: { variant: 'success', children: 'Add to Cart' } };
export const Danger: Story = { args: { variant: 'danger', children: 'Delete' } };
export const LinkVariant: Story = { args: { variant: 'link', children: 'Back to Cart' } };

export const Small: Story = { args: { size: 'sm', variant: 'secondary', children: 'Add contact' } };
export const Large: Story = { args: { size: 'lg', children: 'Place order' } };
export const Block: Story = {
    args: { block: true, variant: 'success', children: 'Add to Cart' },
    decorators: [(Story) => <div style={{ maxWidth: 280 }}><Story /></div>],
};

export const Disabled: Story = { args: { disabled: true } };
export const Loading: Story = { args: { loading: true, children: 'Saving' } };
export const WithIcon: Story = { args: { icon: <Plus size={16} aria-hidden="true" />, variant: 'secondary', children: 'Add account' } };

export const IconOnly: Story = {
    args: { variant: 'icon', 'aria-label': 'Close', children: <Plus size={18} aria-hidden="true" /> },
};
export const IconDanger: Story = {
    args: { variant: 'icon-danger', 'aria-label': 'Remove row', children: <Trash2 size={18} aria-hidden="true" /> },
};
export const IconOutline: Story = {
    args: { variant: 'icon-outline', 'aria-label': 'View', children: <Eye size={14} aria-hidden="true" /> },
};
export const IconOutlineDanger: Story = {
    args: { variant: 'icon-outline-danger', 'aria-label': 'Delete', children: <Trash2 size={14} aria-hidden="true" /> },
};

export const AllVariants: Story = {
    render: () => (
        <div style={{ display: 'flex', gap: '0.75rem', flexWrap: 'wrap', alignItems: 'center' }}>
            {(['primary', 'secondary', 'ghost', 'success', 'danger', 'link'] as const).map((variant) => (
                <Button key={variant} variant={variant}>{variant}</Button>
            ))}
            <Button variant="icon" aria-label="Add"><Plus size={18} aria-hidden="true" /></Button>
            <Button variant="icon-danger" aria-label="Remove"><Trash2 size={18} aria-hidden="true" /></Button>
            <Button variant="icon-outline" aria-label="View"><Eye size={14} aria-hidden="true" /></Button>
            <Button variant="icon-outline-danger" aria-label="Delete"><Trash2 size={14} aria-hidden="true" /></Button>
        </div>
    ),
};

export const AsLink: Story = {
    // The router comes from the global decorator in .storybook/preview.ts.
    render: () => <ButtonLink to="/catalog/catalogs/new">Create catalog</ButtonLink>,
};
