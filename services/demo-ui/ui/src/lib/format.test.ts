import { describe, it, expect } from 'vitest';
import { APP_LOCALE, formatDate, formatDateTime, formatMoney, formatTime } from './format';

describe('formatDate', () => {
    it('uses one fixed locale for the whole UI', () => {
        expect(APP_LOCALE).toBe('en-IE');
    });

    it('formats a Date as a date (d MMM yyyy)', () => {
        // Local constructor keeps the assertion timezone-independent.
        expect(formatDate(new Date(2026, 5, 14))).toBe('14 Jun 2026');
        expect(formatDate(new Date(2026, 0, 31))).toBe('31 Jan 2026');
    });

    it('formats a local ISO string', () => {
        expect(formatDate('2026-06-14T12:00:00')).toBe('14 Jun 2026');
    });

    it('returns the fallback for empty/invalid input', () => {
        expect(formatDate(new Date(NaN), 'n/a')).toBe('n/a');
        expect(formatDate(undefined)).toBe('');
        expect(formatDate(null)).toBe('');
        expect(formatDate('')).toBe('');
        expect(formatDate('not-a-date')).toBe('');
        expect(formatDate(undefined, 'Start')).toBe('Start');
    });
});

describe('formatDateTime', () => {
    it('formats a Date as a date-time (d MMM yyyy HH:mm:ss, no comma)', () => {
        expect(formatDateTime(new Date(2026, 5, 14, 9, 25, 4))).toBe('14 Jun 2026 09:25:04');
    });

    it('uses a 00 hour at midnight, never 24', () => {
        expect(formatDateTime(new Date(2026, 5, 14, 0, 5, 4))).toBe('14 Jun 2026 00:05:04');
    });

    it('returns the fallback for missing input', () => {
        expect(formatDateTime(null)).toBe('');
        expect(formatDateTime(undefined, '—')).toBe('—');
    });
});

describe('formatTime', () => {
    it('formats the time of day with milliseconds on a 24-hour clock', () => {
        expect(formatTime(new Date(2026, 5, 14, 9, 25, 4, 7))).toBe('09:25:04.007');
        expect(formatTime(new Date(2026, 5, 14, 21, 3, 59, 120))).toBe('21:03:59.120');
    });

    it('uses a 00 hour at midnight, never 24', () => {
        expect(formatTime(new Date(2026, 5, 14, 0, 0, 0, 0))).toBe('00:00:00.000');
    });

    it('accepts an ISO string', () => {
        expect(formatTime('2026-06-14T09:25:04.007')).toBe('09:25:04.007');
    });

    it('returns the fallback for missing or invalid input', () => {
        expect(formatTime(undefined)).toBe('');
        expect(formatTime(null, '—')).toBe('—');
        expect(formatTime('not-a-time', 'n/a')).toBe('n/a');
    });
});

// Intl may separate a code from the amount with a no-break space; normalise it (and the true minus sign) so the
// assertions stay readable and independent of which space the runtime's ICU picks.
const plain = (text: string) => text.replace(/[\u00a0\u202f]/g, ' ').replace(/\u2212/g, '-');

describe('formatMoney', () => {
    it('formats EUR with two decimals and the euro sign before the amount', () => {
        expect(formatMoney(29.9, 'EUR')).toBe('€29.90');
        expect(formatMoney(49.99, 'EUR')).toBe('€49.99');
    });

    it('formats zero as a price, not as an empty string', () => {
        expect(formatMoney(0, 'EUR')).toBe('€0.00');
    });

    it('rounds to the currency fraction digits', () => {
        expect(formatMoney(1.005 + 0.0049, 'EUR')).toBe('€1.01');
        expect(formatMoney(1234.5, 'JPY')).toBe('JP¥1,235');
    });

    it('groups large numbers with commas, including four-digit amounts', () => {
        expect(formatMoney(1234567.5, 'EUR')).toBe('€1,234,567.50');
        expect(formatMoney(1234.5, 'EUR')).toBe('€1,234.50');
    });

    it('formats negative amounts', () => {
        expect(plain(formatMoney(-5, 'EUR'))).toBe('-€5.00');
    });

    it('accepts a lower-case or padded currency code', () => {
        expect(formatMoney(5, ' eur ')).toBe('€5.00');
        expect(formatMoney(5, 'eur')).toBe('€5.00');
        expect(plain(formatMoney(5, 'euro'))).toBe('5.00 euro');
    });

    it('formats another currency by its own symbol', () => {
        expect(formatMoney(10, 'USD')).toBe('US$10.00');
    });

    it('renders the bare number, without guessing a currency, when none is given', () => {
        expect(formatMoney(10, undefined)).toBe('10.00');
        expect(formatMoney(10, null)).toBe('10.00');
        expect(formatMoney(10, '')).toBe('10.00');
        expect(formatMoney(10, '   ')).toBe('10.00');
        expect(formatMoney(10)).toBe('10.00');
    });

    it('pins the decimals of the bare number: always two, rounded, never more or fewer', () => {
        expect(formatMoney(10.5)).toBe('10.50');
        expect(formatMoney(1.234)).toBe('1.23');
        expect(formatMoney(1.239)).toBe('1.24');
        expect(formatMoney(1234.5)).toBe('1,234.50');
    });

    it('keeps an unknown but well-formed code and shows a malformed one as given', () => {
        expect(plain(formatMoney(5, 'XYZ'))).toBe('XYZ 5.00');
        expect(plain(formatMoney(5, 'EURO'))).toBe('5.00 EURO');
        expect(plain(formatMoney(5, 'E$'))).toBe('5.00 E$');
    });

    it('formats repeated calls for the same currency consistently (cached formatter)', () => {
        expect(formatMoney(1, 'GBP')).toBe(formatMoney(1, 'GBP'));
    });

    it('returns the fallback for a missing or non-finite amount', () => {
        expect(formatMoney(undefined, 'EUR')).toBe('');
        expect(formatMoney(null, 'EUR', '—')).toBe('—');
        expect(formatMoney(NaN, 'EUR', 'n/a')).toBe('n/a');
        expect(formatMoney(Infinity, 'EUR')).toBe('');
    });
});
