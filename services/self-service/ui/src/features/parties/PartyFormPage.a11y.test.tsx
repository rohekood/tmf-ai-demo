import { render, screen, fireEvent } from '@testing-library/react';
import { describe, it, expect, vi } from 'vitest';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import PartyFormPage from './PartyFormPage';
import * as api from './api';

vi.mock('./components/PartyPicker', () => ({ default: () => <div>party-picker</div> }));
vi.mock('./api', async () => {
    const actual = await vi.importActual('./api');
    return { ...actual, useParty: vi.fn(), useCreateParty: vi.fn(), useUpdateParty: vi.fn() };
});

function renderForm() {
    vi.mocked(api.useParty).mockReturnValue({ data: undefined, isLoading: false } as never);
    vi.mocked(api.useCreateParty).mockReturnValue({ mutateAsync: vi.fn(), isPending: false } as never);
    vi.mocked(api.useUpdateParty).mockReturnValue({ mutateAsync: vi.fn(), isPending: false } as never);
    render(
        <MemoryRouter initialEntries={['/parties/new']}>
            <Routes><Route path="/parties/new" element={<PartyFormPage />} /></Routes>
        </MemoryRouter>
    );
}

describe('PartyFormPage axe fixes', () => {
    it('names every repeated contact type select and tax-exemption start date through its label', () => {
        renderForm();
        for (const add of [/add contact/i, /add exemption/i]) {
            fireEvent.click(screen.getByRole('button', { name: add }));
            fireEvent.click(screen.getByRole('button', { name: add }));
        }
        const types = screen.getAllByRole('combobox', { name: 'Type' });
        expect(types).toHaveLength(2);
        expect(new Set(types.map((t) => t.id)).size).toBe(2);
        const dates = screen.getAllByLabelText('Start Date');
        expect(dates).toHaveLength(2);
        expect(new Set(dates.map((d) => d.id)).size).toBe(2);
    });

    it('uses h2 section headings directly under the page h1 (no skipped level)', () => {
        renderForm();
        expect(screen.getAllByRole('heading', { level: 1 })).toHaveLength(1);
        expect(screen.getByRole('heading', { level: 2, name: 'Party Type' })).toBeInTheDocument();
        expect(screen.queryAllByRole('heading', { level: 3 })).toHaveLength(0);
    });

    it('exposes the submit button by role and ties it to the party form', () => {
        renderForm();
        const submit = screen.getByRole('button', { name: 'Create Party' });
        expect(submit).toHaveAttribute('type', 'submit');
        expect(submit).toHaveAttribute('form', 'party-form');
    });

    it('names every text input through a label, not the placeholder alone', () => {
        renderForm();
        const adds = screen.getAllByRole('button', { name: /^add /i });
        expect(adds.length).toBeGreaterThanOrEqual(6);
        for (const add of adds) fireEvent.click(add);
        const inputs = Array.from(document.querySelectorAll<HTMLInputElement>('input[type="text"]'));
        expect(inputs.length).toBeGreaterThan(10);
        for (const input of inputs) {
            expect(input.labels?.length, input.placeholder).toBeGreaterThan(0);
        }
        expect(new Set(inputs.map((i) => i.id)).size).toBe(inputs.length);
        expect(screen.getByLabelText('Given Name *')).toBeInTheDocument();
        expect(screen.getByLabelText('Role')).toHaveAttribute('placeholder', 'e.g. Employee, Next of Kin');
        expect(screen.getByRole('group', { name: 'Party' })).toBeInTheDocument();
    });
});
