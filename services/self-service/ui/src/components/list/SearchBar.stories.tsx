import { useState, type ReactNode } from 'react';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { SearchBar } from './SearchBar';

interface DemoProps {
    placeholder: string;
    /** Adds the submit button (URL-param variant). */
    submit?: boolean;
    children?: ReactNode;
}

function Demo({ placeholder, submit, children }: DemoProps) {
    const [value, setValue] = useState('');
    return (
        <SearchBar
            value={value}
            onChange={setValue}
            placeholder={placeholder}
            onSubmit={submit ? (e) => e.preventDefault() : undefined}
        >
            {children}
        </SearchBar>
    );
}

const meta = {
    title: 'Components/List/SearchBar',
    component: Demo,
    tags: ['autodocs'],
    decorators: [(Story) => <div style={{ maxWidth: 720 }}><Story /></div>],
} satisfies Meta<typeof Demo>;

export default meta;
type Story = StoryObj<typeof meta>;

/** Client-filter variant: applies as you type, no submit button. */
export const ClientFilter: Story = { args: { placeholder: 'Search by name or description...' } };

/** URL-param variant: a submit button applies the search. */
export const WithSubmit: Story = { args: { placeholder: 'Search by name, status, or party reference...', submit: true } };

/** URL-param variant with an extra filter control. */
export const WithExtraControl: Story = {
    args: {
        placeholder: 'Search by name, ID, or identification...',
        submit: true,
        children: (
            <label style={{ display: 'flex', alignItems: 'center', gap: '0.4rem', fontSize: '0.875rem' }}>
                <input type="checkbox" /> Show deleted
            </label>
        ),
    },
};
