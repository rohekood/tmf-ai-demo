import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { AuthContext, fallbackAuthClient, type AuthClient } from '../../auth/context';
import { NotificationProvider } from '../../design-system/components/common/ToastProvider';
import { Sidebar } from './Sidebar';

const authenticated: AuthClient = {
    ...fallbackAuthClient,
    enabled: true,
    isAuthenticated: true,
    user: { name: 'Ada Lovelace', email: 'ada@example.com' },
};

// The sidebar polls the BFF health route; stories have no BFF, so the probe fails and the indicator
// settles on offline (the ApiStatus stories show every state).
const storyQueryClient = new QueryClient();

const meta = {
    title: 'Components/Layout/Sidebar',
    component: Sidebar,
    parameters: { layout: 'fullscreen' },
    tags: ['autodocs'],
    args: { collapsed: false, mobileOpen: false, onToggleCollapse: () => {}, onClose: () => {} },
    argTypes: { onToggleCollapse: { action: 'toggleCollapse' }, onClose: { action: 'close' } },
    decorators: [
        (Story) => (
            <QueryClientProvider client={storyQueryClient}>
                <AuthContext.Provider value={authenticated}>
                    <div style={{ height: '100vh', display: 'flex' }}>
                        <Story />
                    </div>
                </AuthContext.Provider>
            </QueryClientProvider>
        ),
    ],
} satisfies Meta<typeof Sidebar>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Expanded: Story = {};

export const Collapsed: Story = { args: { collapsed: true } };

export const MobileOpen: Story = {
    args: { mobileOpen: true },
    // The off-canvas drawer only applies below the 768px breakpoint.
    globals: { viewport: { value: 'mobile1', isRotated: false } },
};

export const Guest: Story = {
    decorators: [
        (Story) => (
            <AuthContext.Provider value={fallbackAuthClient}>
                {/* The guest sidebar renders LoginButton, which needs useNotification(). */}
                <NotificationProvider>
                    <Story />
                </NotificationProvider>
            </AuthContext.Provider>
        ),
    ],
};
