import { render, screen } from '@testing-library/react';
import { describe, it, expect, vi } from 'vitest';
import { MemoryRouter } from 'react-router-dom';
import CatalogEditForm from './CatalogEditForm';
import * as api from './api';
import type { Catalog } from './types';

// The real CategoryPicker is rendered here (not stubbed) to check the heading outline.
vi.mock('./api', async () => {
    const actual = await vi.importActual('./api');
    return { ...actual, useCreateCatalog: vi.fn(), useCatalogUpdate: vi.fn(), useCategories: vi.fn(), useUpdateCategory: vi.fn() };
});

const catalog: Catalog = { id: 'c1', name: 'Consumer', validFor: {}, lastUpdate: '', lifecycleStatus: 'Active' };

describe('CatalogEditForm heading order', () => {
    it('keeps h1 > h2 sections > h3 picker title with no skipped level', () => {
        vi.mocked(api.useCreateCatalog).mockReturnValue({ mutateAsync: vi.fn(), isPending: false } as never);
        vi.mocked(api.useCatalogUpdate).mockReturnValue({ mutateAsync: vi.fn(), isPending: false } as never);
        vi.mocked(api.useCategories).mockReturnValue({ data: [], isLoading: false } as never);
        vi.mocked(api.useUpdateCategory).mockReturnValue({ mutateAsync: vi.fn() } as never);
        render(<MemoryRouter><CatalogEditForm catalog={catalog} isNew={false} /></MemoryRouter>);
        const levels = screen.getAllByRole('heading').map((h) => Number(h.tagName[1]));
        expect(levels).toEqual([1, 2, 2, 3]);
        expect(screen.getByRole('heading', { level: 3, name: 'Categories' })).toBeInTheDocument();
    });
});
