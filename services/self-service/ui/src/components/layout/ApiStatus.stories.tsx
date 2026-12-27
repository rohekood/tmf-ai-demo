import type { Meta, StoryObj } from '@storybook/react-vite';
import { ApiStatus } from './ApiStatus';

const meta = {
    title: 'Components/Layout/ApiStatus',
    component: ApiStatus,
    tags: ['autodocs'],
    args: { state: 'online', collapsed: false },
    decorators: [(Story) => <div style={{ width: 220, padding: 16 }}><Story /></div>],
} satisfies Meta<typeof ApiStatus>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Online: Story = {};

export const Offline: Story = { args: { state: 'offline' } };

export const Checking: Story = { args: { state: 'checking' } };

/** Collapsed sidebar: the dot stays, the text is visually hidden but still announced. */
export const OfflineCollapsed: Story = { args: { state: 'offline', collapsed: true } };
