import type { Meta, StoryObj } from '@storybook/react-vite';
import { AuthContext, fallbackAuthClient, type AuthClient } from '../../auth/context';
import { Sidebar } from './Sidebar';

const authenticated: AuthClient = {
    ...fallbackAuthClient,
    enabled: true,
    isAuthenticated: true,
    user: { name: 'Ada Lovelace', email: 'ada@example.com' },
};

const meta = {
    title: 'Components/Layout/Sidebar',
    component: Sidebar,
    parameters: { layout: 'fullscreen' },
    tags: ['autodocs'],
    args: { collapsed: false, mobileOpen: false, onToggleCollapse: () => {} },
    argTypes: { onToggleCollapse: { action: 'toggleCollapse' } },
    decorators: [
        (Story) => (
            <AuthContext.Provider value={authenticated}>
                <div style={{ height: '100vh', display: 'flex' }}>
                    <Story />
                </div>
            </AuthContext.Provider>
        ),
    ],
} satisfies Meta<typeof Sidebar>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Expanded: Story = {};

export const Collapsed: Story = { args: { collapsed: true } };

export const MobileOpen: Story = { args: { mobileOpen: true } };

export const Guest: Story = {
    decorators: [
        (Story) => (
            <AuthContext.Provider value={fallbackAuthClient}>
                <Story />
            </AuthContext.Provider>
        ),
    ],
};
