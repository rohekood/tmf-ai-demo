import type { Meta, StoryObj } from '@storybook/react-vite';
import { FormField } from './FormField';

const meta = {
    title: 'Components/FormField',
    component: FormField,
    tags: ['autodocs'],
    decorators: [
        (Story) => (
            <div style={{ maxWidth: 360 }}>
                <Story />
            </div>
        ),
    ],
} satisfies Meta<typeof FormField>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Default: Story = {
    args: { label: 'Given name', htmlFor: 'ff-default', children: <input id="ff-default" type="text" placeholder="John" /> },
};

export const Required: Story = {
    args: { label: 'Family name', htmlFor: 'ff-required', required: true, children: <input id="ff-required" type="text" required /> },
};

export const WithHint: Story = {
    args: {
        label: 'URL',
        htmlFor: 'ff-hint',
        hint: 'The reference of a stored attachment cannot be changed.',
        children: <input id="ff-hint" type="text" defaultValue="https://example.com/a.pdf" readOnly className="input--fixed" />,
    },
};

export const WithError: Story = {
    args: {
        label: 'URL',
        htmlFor: 'ff-error',
        required: true,
        error: 'Enter a URL for this attachment.',
        children: <input id="ff-error" type="text" required />,
    },
};

export const HintAndError: Story = {
    args: {
        label: 'Credit score',
        htmlFor: 'ff-both',
        hint: 'A number between 300 and 850.',
        error: 'The score is out of range.',
        children: <input id="ff-both" type="number" defaultValue={900} />,
    },
};

export const SelectControl: Story = {
    args: {
        label: 'Lifecycle status',
        htmlFor: 'ff-select',
        children: (
            <select id="ff-select">
                <option>Draft</option>
                <option>Active</option>
            </select>
        ),
    },
};

export const TextareaFullWidth: Story = {
    args: {
        label: 'Description',
        htmlFor: 'ff-textarea',
        full: true,
        children: <textarea id="ff-textarea" rows={3} />,
    },
};
