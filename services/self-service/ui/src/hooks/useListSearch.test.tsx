import type { ReactNode } from 'react';
import { act, renderHook } from '@testing-library/react';
import { MemoryRouter, useLocation } from 'react-router-dom';
import { describe, expect, it, vi } from 'vitest';
import { useListSearch } from './useListSearch';

interface Item { name: string; note?: string }
const items: Item[] = [{ name: 'Alpha', note: 'first' }, { name: 'Bravo' }, { name: 'Charlie', note: 'ALPHA-ish' }];
const getSearchText = (i: Item) => [i.name, i.note];

const wrapper = (initial = '/') => ({ children }: { children: ReactNode }) => (
    <MemoryRouter initialEntries={[initial]}>{children}</MemoryRouter>
);
const submitEvent = () => ({ preventDefault: vi.fn() }) as unknown as React.FormEvent<HTMLFormElement>;

describe('useListSearch (client filter)', () => {
    it('returns every item for an empty term', () => {
        const { result } = renderHook(() => useListSearch({ items, getSearchText }), { wrapper: wrapper() });
        expect(result.current.filtered).toBe(items);
        expect(result.current.query).toBe('');
    });

    it('filters case-insensitively across the searchable fields, skipping missing ones', () => {
        const { result } = renderHook(() => useListSearch({ items, getSearchText }), { wrapper: wrapper() });
        act(() => result.current.setTerm('alpha'));
        expect(result.current.filtered.map((i) => i.name)).toEqual(['Alpha', 'Charlie']);
        expect(result.current.query).toBe('alpha');
        act(() => result.current.setTerm('zzz'));
        expect(result.current.filtered).toEqual([]);
    });

    it('returns all items when no getSearchText is given', () => {
        const { result } = renderHook(() => useListSearch({ items }), { wrapper: wrapper() });
        act(() => result.current.setTerm('bravo'));
        expect(result.current.filtered).toBe(items);
    });

    it('works with no options at all', () => {
        const { result } = renderHook(() => useListSearch(), { wrapper: wrapper() });
        expect(result.current.filtered).toEqual([]);
    });

    it('submit prevents the default and leaves the URL alone', () => {
        const { result } = renderHook(() => ({ s: useListSearch({ items, getSearchText }), loc: useLocation() }), { wrapper: wrapper() });
        const event = submitEvent();
        act(() => result.current.s.onSubmit(event));
        expect(event.preventDefault).toHaveBeenCalled();
        expect(result.current.loc.search).toBe('');
    });
});

describe('useListSearch (URL param)', () => {
    const useUrl = () => ({ s: useListSearch<Item>({ urlParam: 'q' }), loc: useLocation() });

    it('reads the applied query from the URL and does not filter items', () => {
        const { result } = renderHook(useUrl, { wrapper: wrapper('/?q=acme') });
        expect(result.current.s.query).toBe('acme');
        expect(result.current.s.term).toBe('');
        expect(result.current.s.filtered).toEqual([]);
    });

    it('does not filter provided items', () => {
        const { result } = renderHook(() => useListSearch({ items, getSearchText, urlParam: 'q' }), { wrapper: wrapper() });
        act(() => result.current.setTerm('bravo'));
        expect(result.current.filtered).toBe(items);
        expect(result.current.query).toBe('');
    });

    it('applies the typed term to the URL only on submit', () => {
        const { result } = renderHook(useUrl, { wrapper: wrapper() });
        act(() => result.current.s.setTerm('acme'));
        expect(result.current.loc.search).toBe('');
        const event = submitEvent();
        act(() => result.current.s.onSubmit(event));
        expect(event.preventDefault).toHaveBeenCalled();
        expect(result.current.loc.search).toBe('?q=acme');
        expect(result.current.s.query).toBe('acme');
    });

    it('clears the URL when submitting an empty term', () => {
        const { result } = renderHook(useUrl, { wrapper: wrapper('/?q=acme&x=1') });
        act(() => result.current.s.onSubmit(submitEvent()));
        expect(result.current.loc.search).toBe('');
        expect(result.current.s.query).toBe('');
    });
});
