import { useMemo, useState, type FormEvent } from 'react';
import { useSearchParams } from 'react-router-dom';

export interface ListSearchOptions<T> {
    /** Rows to filter (client variant). */
    items?: T[];
    /**
     * The searchable text of a row (client variant). Declare it at module level
     * so the filtered list stays memoized.
     */
    getSearchText?: (item: T) => Array<string | undefined>;
    /**
     * Name of the URL query parameter (e.g. `q`) that carries the applied
     * search. When set, the search applies on submit and the server filters;
     * `filtered` is then `items` untouched.
     */
    urlParam?: string;
}

export interface ListSearch<T> {
    /** The text in the input. */
    term: string;
    setTerm: (term: string) => void;
    /** The applied search: the typed term (client) or the URL param (url variant). */
    query: string;
    /** `items` narrowed by a case-insensitive match of `query` (client variant). */
    filtered: T[];
    /** Form submit handler applying `term` to the URL (url variant). */
    onSubmit: (event: FormEvent<HTMLFormElement>) => void;
}

const NO_ITEMS: never[] = [];

/**
 * Search state shared by the list pages, in two variants:
 * - client filter: `useListSearch({ items, getSearchText })`, applied as you type;
 * - URL param: `useListSearch({ urlParam: 'q' })`, applied on submit.
 */
export function useListSearch<T>({ items = NO_ITEMS, getSearchText, urlParam }: ListSearchOptions<T> = {}): ListSearch<T> {
    const [searchParams, setSearchParams] = useSearchParams();
    const [term, setTerm] = useState('');

    const query = urlParam ? (searchParams.get(urlParam) || '') : term;

    const filtered = useMemo(() => {
        if (urlParam || !term || !getSearchText) return items;
        const needle = term.toLowerCase();
        return items.filter((item) => getSearchText(item).some((text) => text?.toLowerCase().includes(needle)));
    }, [items, getSearchText, term, urlParam]);

    const onSubmit = (event: FormEvent<HTMLFormElement>) => {
        event.preventDefault();
        if (!urlParam) return;
        setSearchParams(term ? { [urlParam]: term } : {});
    };

    return { term, setTerm, query, filtered, onSubmit };
}
