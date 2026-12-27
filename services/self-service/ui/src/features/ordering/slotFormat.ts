import type { InstallationSlot } from './installationApi';

// Slots are computed in UTC by the appointment service (no time zone model), so they are shown in UTC
// and say so: a browser-local rendering would move the same slot to a different hour per visitor.
const DAY = new Intl.DateTimeFormat('en-GB', { weekday: 'long', day: 'numeric', month: 'long', timeZone: 'UTC' });
const TIME = new Intl.DateTimeFormat('en-GB', { hour: '2-digit', minute: '2-digit', hour12: false, timeZone: 'UTC' });

/** "Monday 28 December" (UTC). */
export const formatSlotDay = (iso: string): string => DAY.format(new Date(iso));

/** "08:00-10:00 UTC". */
export const formatSlotTime = (slot: InstallationSlot): string =>
    `${TIME.format(new Date(slot.startDateTime))}-${TIME.format(new Date(slot.endDateTime))} UTC`;

/** "Monday 28 December, 08:00-10:00 UTC". */
export const formatSlot = (slot: InstallationSlot): string => `${formatSlotDay(slot.startDateTime)}, ${formatSlotTime(slot)}`;

export interface SlotDay {
    day: string;
    slots: InstallationSlot[];
}

/** The slots grouped by UTC day, in the order given (the service lists them by start). */
export function groupSlotsByDay(slots: InstallationSlot[]): SlotDay[] {
    const days: SlotDay[] = [];
    for (const slot of slots) {
        const day = formatSlotDay(slot.startDateTime);
        const last = days[days.length - 1];
        if (last?.day === day) last.slots.push(slot);
        else days.push({ day, slots: [slot] });
    }
    return days;
}
