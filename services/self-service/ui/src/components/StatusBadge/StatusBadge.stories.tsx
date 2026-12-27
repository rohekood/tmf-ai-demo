import type { Meta, StoryObj } from '@storybook/react-vite';
import { StatusBadge } from './StatusBadge';
import { STATUS_TONES, type BadgeTone } from './tones';

const meta = {
    title: 'Components/StatusBadge',
    component: StatusBadge,
    tags: ['autodocs'],
    args: { status: 'active' },
    argTypes: {
        tone: { control: 'select', options: [undefined, 'neutral', 'primary', 'info', 'success', 'warning', 'danger'] },
    },
} satisfies Meta<typeof StatusBadge>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Default: Story = {};

export const Neutral: Story = { args: { status: 'draft' } };
export const Warning: Story = { args: { status: 'initialized' } };
export const Danger: Story = { args: { status: 'retired' } };
export const Success: Story = { args: { status: 'Published' } };
export const Pending: Story = { args: { status: 'PENDING' } };
export const Failed: Story = { args: { status: 'FAILED' } };
export const Inactive: Story = { args: { status: 'inactive' } };
export const Primary: Story = { args: { status: 'individual' } };
export const Info: Story = { args: { status: 'organization' } };
export const ToneOverride: Story = { args: { status: 'custom', tone: 'warning' } };
export const TypeChipUppercase: Story = { args: { status: 'command', uppercase: true } };
export const UnmappedFallsBackToNeutral: Story = { args: { status: 'something else' } };

export const AllMappedStatuses: Story = {
    render: () => {
        const byTone = Object.entries(STATUS_TONES) as [string, BadgeTone][];
        return (
            <div style={{ display: 'flex', flexWrap: 'wrap', gap: '0.5rem' }}>
                {byTone.map(([status]) => (
                    <StatusBadge key={status} status={status} />
                ))}
            </div>
        );
    },
};
