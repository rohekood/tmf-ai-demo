import type { FormEvent, ReactNode } from 'react';
import { Search } from 'lucide-react';
import './SearchBar.css';
import { Button } from '../button/Button';

export interface SearchBarProps {
    value: string;
    onChange: (value: string) => void;
    placeholder: string;
    /**
     * When given, the input and a submit button are wrapped in a form and the
     * search only applies on submit (the URL-param variant). Without it the
     * search applies as the user types (the client-filter variant).
     */
    onSubmit?: (event: FormEvent<HTMLFormElement>) => void;
    /** Label of the submit button (only shown with `onSubmit`). */
    submitLabel?: string;
    /** Extra controls rendered after the input, e.g. a filter checkbox. */
    children?: ReactNode;
}

export function SearchBar({ value, onChange, placeholder, onSubmit, submitLabel = 'Search', children }: SearchBarProps) {
    const input = (
        <input
            type="text"
            placeholder={placeholder}
            aria-label={placeholder}
            className="search-input"
            value={value}
            onChange={(e) => onChange(e.target.value)}
        />
    );
    return (
        <div className="search-bar card">
            <Search size={20} className="search-icon" aria-hidden="true" />
            {onSubmit ? (
                <form className="search-bar-form" onSubmit={onSubmit}>
                    {input}
                    <Button variant="secondary" type="submit">
                        {submitLabel}
                    </Button>
                </form>
            ) : (
                input
            )}
            {children}
        </div>
    );
}
