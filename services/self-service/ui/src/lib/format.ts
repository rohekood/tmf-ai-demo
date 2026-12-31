/**
 * Centralised display formatting helpers (dates, date-times, times, money).
 *
 * The whole UI formats dates, times AND amounts in one fixed locale, `en-IE` (`APP_LOCALE`): the
 * copy is English and the service bills in EUR, and en-IE is the English locale that keeps the euro
 * natural, so dates read `14 Jun 2026`, date-times `14 Jun 2026 09:25:04` (24-hour clock) and
 * amounts `€1,234.50`. The month is spelled out so a date is never ambiguous (`04/06/2026`
 * is 4 June or 6 April?). The locale is fixed rather than taken from the browser so every viewer,
 * test run and screenshot sees the same text, and dates and prices never come from two different
 * locales. Always format through these helpers.
 */

export const APP_LOCALE = 'en-IE';

type DateInput = string | number | Date | null | undefined;

// Explicit options pin the field widths and a 24-hour clock (`h23`: midnight is `00`, never `24`), so
// the output is the same whatever the runtime's ICU defaults are.
const dateFormatter = new Intl.DateTimeFormat(APP_LOCALE, {
    day: 'numeric',
    month: 'short',
    year: 'numeric',
});

const dateTimeFormatter = new Intl.DateTimeFormat(APP_LOCALE, {
    day: 'numeric',
    month: 'short',
    year: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hourCycle: 'h23',
});

const timeFormatter = new Intl.DateTimeFormat(APP_LOCALE, {
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    fractionalSecondDigits: 3,
    hourCycle: 'h23',
});

function toDate(value: DateInput): Date | null {
    if (value === null || value === undefined || value === '') return null;
    const date = value instanceof Date ? value : new Date(value);
    return Number.isNaN(date.getTime()) ? null : date;
}

/**
 * Format a value as a date: `d MMM yyyy` (e.g. `14 Jun 2026`).
 * Returns `fallback` (default empty string) for missing/invalid input.
 */
export function formatDate(value: DateInput, fallback = ''): string {
    const date = toDate(value);
    return date ? dateFormatter.format(date) : fallback;
}

/**
 * Format a value as a date-time: `d MMM yyyy HH:mm:ss`.
 * The locale's literal comma separator (`14 Jun 2026, 12:25:04`) is dropped so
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

/**
 * Format a value as a time of day with milliseconds: `HH:mm:ss.SSS` (24-hour, e.g. `09:25:04.007`).
 * Returns `fallback` (default empty string) for missing/invalid input.
 */
export function formatTime(value: DateInput, fallback = ''): string {
    const date = toDate(value);
    return date ? timeFormatter.format(date) : fallback;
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
 * Format an amount in a currency: `formatMoney(1234.5, 'EUR')` is `€1,234.50`. The currency's own
 * fraction digits apply (two for EUR, none for JPY).
 *
 * Never guesses a currency: a missing code renders the bare number (`1,234.50`), and a code Intl
 * rejects renders the number followed by the code as given (`1,234.50 EURO`). A missing or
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
    const formatter = currencyFormatter(code);
    return formatter ? formatter.format(amount) : `${plainNumberFormatter.format(amount)} ${code}`;
}
