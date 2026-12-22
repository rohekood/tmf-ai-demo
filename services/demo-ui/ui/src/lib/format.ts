/**
 * Centralised display formatting helpers (dates, date-times, money).
 *
 * The whole UI formats dates AND amounts in one fixed locale, `et-EE` (`APP_LOCALE`): the demo
 * operator is Estonian and bills in EUR, so dates read `dd.MM.yyyy`, date-times
 * `dd.MM.yyyy HH:mm:ss` (24-hour) and amounts `1 234,50 €`. The locale is fixed rather than taken
 * from the browser so every viewer, test run and screenshot sees the same text, and dates and
 * prices never come from two different locales. Always format through these helpers.
 */

export const APP_LOCALE = 'et-EE';

type DateInput = string | number | Date | null | undefined;

// Explicit options force zero-padded day/month and a 24-hour clock, so the
// output is `dd.MM.yyyy` regardless of the runtime's ICU defaults (Node's CLDR
// for `et` is non-padded; browsers pad — explicit options make both agree).
const dateFormatter = new Intl.DateTimeFormat(APP_LOCALE, {
    day: '2-digit',
    month: '2-digit',
    year: 'numeric',
});

const dateTimeFormatter = new Intl.DateTimeFormat(APP_LOCALE, {
    day: '2-digit',
    month: '2-digit',
    year: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
});

function toDate(value: DateInput): Date | null {
    if (value === null || value === undefined || value === '') return null;
    const date = value instanceof Date ? value : new Date(value);
    return Number.isNaN(date.getTime()) ? null : date;
}

/**
 * Format a value as an Estonian date: `dd.MM.yyyy` (e.g. `14.06.2026`).
 * Returns `fallback` (default empty string) for missing/invalid input.
 */
export function formatDate(value: DateInput, fallback = ''): string {
    const date = toDate(value);
    return date ? dateFormatter.format(date) : fallback;
}

/**
 * Format a value as an Estonian date-time: `dd.MM.yyyy HH:mm:ss`.
 * The locale's literal comma separator (`14.06.2026, 12:25:04`) is dropped so
 * the date and time are separated by a single space.
 * Returns `fallback` (default empty string) for missing/invalid input.
 */
export function formatDateTime(value: DateInput, fallback = ''): string {
    const date = toDate(value);
    if (!date) return fallback;
    return dateTimeFormatter
        .formatToParts(date)
        .map((part) => (part.type === 'literal' ? part.value.replace(/,\s*/g, ' ') : part.value))
        .join('');
}

const moneyFormatters = new Map<string, Intl.NumberFormat>();
const plainNumberFormatter = new Intl.NumberFormat(APP_LOCALE, {
    minimumFractionDigits: 2,
    maximumFractionDigits: 2,
});

function currencyFormatter(code: string): Intl.NumberFormat | null {
    const cached = moneyFormatters.get(code);
    if (cached) return cached;
    try {
        const formatter = new Intl.NumberFormat(APP_LOCALE, { style: 'currency', currency: code });
        moneyFormatters.set(code, formatter);
        return formatter;
    } catch {
        // Intl throws a RangeError for anything that is not a well-formed ISO 4217 code.
        return null;
    }
}

/**
 * Format an amount in a currency: `formatMoney(1234.5, 'EUR')` is `1 234,50 €`. The currency's own
 * fraction digits apply (two for EUR, none for JPY).
 *
 * Never guesses a currency: a missing code renders the bare number (`1 234,50`), and a code Intl
 * rejects renders the number followed by the code as given (`1 234,50 EURO`). A missing or
 * non-finite amount returns `fallback` (default empty string).
 */
export function formatMoney(
    amount: number | null | undefined,
    currency?: string | null,
    fallback = '',
): string {
    if (amount === null || amount === undefined || !Number.isFinite(amount)) return fallback;
    const code = (currency ?? '').trim();
    if (code === '') return plainNumberFormatter.format(amount);
    const formatter = currencyFormatter(code.toUpperCase());
    return formatter ? formatter.format(amount) : `${plainNumberFormatter.format(amount)} ${code}`;
}
