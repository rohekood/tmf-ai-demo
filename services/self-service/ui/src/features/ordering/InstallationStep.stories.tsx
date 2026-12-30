import type { Meta, StoryObj } from '@storybook/react-vite';
import { InstallationStepView } from './InstallationStep';

// The presentational view only: the container reads and books through the BFF, which Storybook
// does not have (its API mock answers GETs only).
const slots = [
    { startDateTime: '2026-12-28T08:00:00Z', endDateTime: '2026-12-28T10:00:00Z' },
    { startDateTime: '2026-12-28T10:00:00Z', endDateTime: '2026-12-28T12:00:00Z' },
    { startDateTime: '2026-12-29T08:00:00Z', endDateTime: '2026-12-29T10:00:00Z' },
    { startDateTime: '2026-12-29T14:00:00Z', endDateTime: '2026-12-29T16:00:00Z' },
];

const noop = () => undefined;

const meta = {
    title: 'Features/Ordering/InstallationStep',
    component: InstallationStepView,
    parameters: { layout: 'centered' },
    tags: ['autodocs'],
    args: {
        appointment: null,
        unavailable: false,
        area: { city: 'Tallinn', postcode: '' },
        onAreaChange: noop,
        slots: undefined,
        searching: false,
        selected: undefined,
        onSearch: noop,
        onSelect: noop,
        booking: false,
        onBook: noop,
    },
} satisfies Meta<typeof InstallationStepView>;

export default meta;
type Story = StoryObj<typeof meta>;

/** Before the first search: the area and the button that shows the free slots. */
export const Search: Story = {};

/** The free slots grouped by day; none is chosen yet, so booking is disabled. */
export const FreeSlots: Story = { args: { slots } };

/** A slot is chosen and ready to book. */
export const Selected: Story = { args: { slots, selected: slots[1] } };

/** The chosen slot was taken meanwhile: the reason, and the slots that are free now. */
export const SlotTaken: Story = {
    args: { slots: slots.slice(1), bookError: 'That time slot is no longer available. Choose another.' },
};

export const NoFreeSlots: Story = { args: { slots: [] } };

export const Booked: Story = {
    args: { appointment: { id: 'a1', status: 'confirmed', ...slots[1] } },
};

const change = {
    rescheduling: false,
    onStartReschedule: noop,
    onStopReschedule: noop,
    moving: false,
    onReschedule: noop,
    confirmingCancel: false,
    onAskCancel: noop,
    onKeepAppointment: noop,
    cancelling: false,
    onCancel: noop,
};

/** A confirmed appointment the customer can move or cancel. */
export const BookedChangeable: Story = {
    args: { appointment: { id: 'a1', status: 'confirmed', ...slots[1] }, change },
};

/** Asked to confirm before the cancel. */
export const ConfirmingCancel: Story = {
    args: { appointment: { id: 'a1', status: 'confirmed', ...slots[1] }, change: { ...change, confirmingCancel: true } },
};

/** The cancel was refused: the visit is under way or done. */
export const CancelRefused: Story = {
    args: {
        appointment: { id: 'a1', status: 'confirmed', ...slots[1] },
        change: { ...change, cancelError: 'This appointment can no longer be cancelled.' },
    },
};

/** Choosing a new slot for a booked appointment. */
export const Rescheduling: Story = {
    args: { appointment: { id: 'a1', status: 'confirmed', ...slots[1] }, slots, selected: slots[2], change: { ...change, rescheduling: true } },
};

export const Loading: Story = { args: { appointment: undefined } };

export const Unavailable: Story = { args: { unavailable: true } };
