import { describe, it, expect } from 'vitest';
import { formatSlot, formatSlotDay, formatSlotTime, groupSlotsByDay } from './slotFormat';

const monAm = { startDateTime: '2026-12-28T08:00:00Z', endDateTime: '2026-12-28T10:00:00Z' };
const monPm = { startDateTime: '2026-12-28T10:00:00Z', endDateTime: '2026-12-28T12:00:00Z' };
const tue = { startDateTime: '2026-12-29T08:00:00Z', endDateTime: '2026-12-29T10:00:00Z' };

describe('slotFormat', () => {
    it('shows slots in UTC, whatever the browser time zone', () => {
        expect(formatSlotDay(monAm.startDateTime)).toBe('Monday 28 December');
        expect(formatSlotTime(monAm)).toBe('08:00-10:00 UTC');
        expect(formatSlot(monPm)).toBe('Monday 28 December, 10:00-12:00 UTC');
        // 23:30 UTC is still the same UTC day, even where the local day has moved on.
        expect(formatSlotDay('2026-12-28T23:30:00Z')).toBe('Monday 28 December');
    });

    it('groups consecutive slots by day and keeps the order', () => {
        expect(groupSlotsByDay([monAm, monPm, tue])).toEqual([
            { day: 'Monday 28 December', slots: [monAm, monPm] },
            { day: 'Tuesday 29 December', slots: [tue] },
        ]);
        expect(groupSlotsByDay([])).toEqual([]);
    });
});
