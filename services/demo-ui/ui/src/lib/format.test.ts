import { describe, it, expect } from 'vitest';
import { APP_LOCALE, formatDate, formatDateTime, formatMoney } from './format';

describe('formatDate', () => {
    it('uses one fixed locale for the whole UI', () => {
        expect(APP_LOCALE).toBe('et-EE');
    });

    it('formats a Date as an Estonian date (dd.MM.yyyy)', () => {
        // Local constructor keeps the assertion timezone-independent.
        expect(formatDate(new Date(2026, 5, 14))).toBe('14.06.2026');
        expect(formatDate(new Date(2026, 0, 31))).toBe('31.01.2026');
    });

    it('formats a local ISO string', () => {
        expect(formatDate('2026-06-14T12:00:00')).toBe('14.06.2026');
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
    it('formats a Date as an Estonian date-time (dd.MM.yyyy HH:mm:ss, no comma)', () => {
        expect(formatDateTime(new Date(2026, 5, 14, 9, 25, 4))).toBe('14.06.2026 09:25:04');
    });

    it('returns the fallback for missing input', () => {
        expect(formatDateTime(null)).toBe('');
        expect(formatDateTime(undefined, '—')).toBe('—');
    });
});

// Intl separates groups and the currency symbol with (narrow) no-break spaces; normalise them (and the true minus sign Estonian uses) so the
// assertions stay readable and independent of which space the runtime's ICU picks.
const plain = (text: string) => text.replace(/[\u00a0\u202f]/g, ' ').replace(/\u2212/g, '-');

describe('formatMoney', () => {
    it('formats EUR with two decimals and the euro sign after the amount', () => {
        expect(plain(formatMoney(29.9, 'EUR'))).toBe('29,90 €');
        expect(plain(formatMoney(49.99, 'EUR'))).toBe('49,99 €');
    });

    it('formats zero as a price, not as an empty string', () => {
        expect(plain(formatMoney(0, 'EUR'))).toBe('0,00 €');
    });

    it('rounds to the currency fraction digits', () => {
        expect(plain(formatMoney(1.005 + 0.0049, 'EUR'))).toBe('1,01 €');
        expect(plain(formatMoney(1234.5, 'JPY'))).toBe('1235 ¥');
    });

    it('groups large numbers', () => {
        expect(plain(formatMoney(1234567.5, 'EUR'))).toBe('1 234 567,50 €');
    });

    it('formats negative amounts', () => {
        expect(plain(formatMoney(-5, 'EUR'))).toBe('-5,00 €');
    });

    it('accepts a lower-case or padded currency code', () => {
        expect(plain(formatMoney(5, ' eur '))).toBe('5,00 €');
        expect(plain(formatMoney(5, 'eur'))).toBe('5,00 €');
        expect(plain(formatMoney(5, 'euro'))).toBe('5,00 euro');
    });

    it('formats another currency by its own symbol', () => {
        expect(plain(formatMoney(10, 'USD'))).toBe('10,00 $');
    });

    it('renders the bare number, without guessing a currency, when none is given', () => {
        expect(formatMoney(10, undefined)).toBe('10,00');
        expect(formatMoney(10, null)).toBe('10,00');
        expect(formatMoney(10, '')).toBe('10,00');
        expect(formatMoney(10, '   ')).toBe('10,00');
        expect(formatMoney(10)).toBe('10,00');
    });

    it('keeps an unknown but well-formed code and shows a malformed one as given', () => {
        expect(plain(formatMoney(5, 'XYZ'))).toBe('5,00 XYZ');
        expect(plain(formatMoney(5, 'EURO'))).toBe('5,00 EURO');
        expect(plain(formatMoney(5, 'E$'))).toBe('5,00 E$');
    });

    it('formats repeated calls for the same currency consistently (cached formatter)', () => {
        expect(plain(formatMoney(1, 'GBP'))).toBe(plain(formatMoney(1, 'GBP')));
    });

    it('returns the fallback for a missing or non-finite amount', () => {
        expect(formatMoney(undefined, 'EUR')).toBe('');
        expect(formatMoney(null, 'EUR', '—')).toBe('—');
        expect(formatMoney(NaN, 'EUR', 'n/a')).toBe('n/a');
        expect(formatMoney(Infinity, 'EUR')).toBe('');
    });
});
