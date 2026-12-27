import { render, screen } from '@testing-library/react';
import { describe, it, expect, vi } from 'vitest';
import { DateInput } from './DateInput';

vi.mock('../../../lib/format', async (importOriginal) => ({
    ...(await importOriginal<typeof import('../../../lib/format')>()),
    APP_LOCALE: 'et-EE',
}));

describe('DateInput locale link', () => {
    it('follows APP_LOCALE when it changes', () => {
        render(<DateInput aria-label="date" />);
        expect(screen.getByLabelText('date')).toHaveAttribute('lang', 'et-EE');
    });
});
