import { render, screen, fireEvent } from '@testing-library/react';
import { describe, it, expect, vi } from 'vitest';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import PartyFormPage from './PartyFormPage';
import * as api from './api';

vi.mock('./components/PartyPicker', () => ({
    default: ({ onChange }: { onChange: (p: unknown) => void }) => (
        <button type="button" onClick={() => onChange({ id: 'rel-1', '@type': 'Organization', tradingName: 'RelOrg' })}>rp-pick</button>
    ),
}));

vi.mock('./api', async () => {
    const actual = await vi.importActual('./api');
    return { ...actual, useParty: vi.fn(), useCreateParty: vi.fn(), useUpdateParty: vi.fn() };
});

describe('PartyFormPage icon-button accessible names', () => {
    it('names every row remove button, numbered per row', () => {
        vi.mocked(api.useParty).mockReturnValue({ data: undefined, isLoading: false } as never);
        vi.mocked(api.useCreateParty).mockReturnValue({ mutateAsync: vi.fn(), isPending: false } as never);
        vi.mocked(api.useUpdateParty).mockReturnValue({ mutateAsync: vi.fn(), isPending: false } as never);
        render(
            <MemoryRouter initialEntries={['/parties/new']}>
                <Routes><Route path="/parties/new" element={<PartyFormPage />} /></Routes>
            </MemoryRouter>
        );

        for (const add of [/add contact/i, /add id/i, /add exemption/i, /add reference/i, /add attachment/i, /add relationship/i]) {
            fireEvent.click(screen.getByRole('button', { name: add }));
            fireEvent.click(screen.getByRole('button', { name: add }));
        }

        for (const what of ['contact medium', 'identification', 'tax exemption', 'external reference', 'attachment', 'related party']) {
            expect(screen.getByRole('button', { name: `Remove ${what} 1` })).toBeInTheDocument();
            expect(screen.getByRole('button', { name: `Remove ${what} 2` })).toBeInTheDocument();
        }
        fireEvent.click(screen.getByRole('button', { name: 'Remove contact medium 1' }));
        expect(screen.queryByRole('button', { name: 'Remove contact medium 2' })).not.toBeInTheDocument();
    });
});
