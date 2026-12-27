import { fireEvent, render, screen } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { SearchBar } from './SearchBar';

describe('SearchBar', () => {
    it('renders a labelled input inside a search card without a form or button by default', () => {
        const { container } = render(<SearchBar value="abc" onChange={() => {}} placeholder="Search things..." />);
        const input = screen.getByRole('textbox', { name: 'Search things...' });
        expect(input).toHaveValue('abc');
        expect(input).toHaveAttribute('placeholder', 'Search things...');
        expect(container.firstElementChild).toHaveClass('search-bar', 'card');
        expect(container.querySelector('form')).toBeNull();
        expect(screen.queryByRole('button')).toBeNull();
    });

    it('reports typed text', () => {
        const onChange = vi.fn();
        render(<SearchBar value="" onChange={onChange} placeholder="Search" />);
        fireEvent.change(screen.getByRole('textbox'), { target: { value: 'xyz' } });
        expect(onChange).toHaveBeenCalledWith('xyz');
    });

    it('wraps the input in a form with a submit button when onSubmit is given', () => {
        const onSubmit = vi.fn((e: React.FormEvent) => e.preventDefault());
        const { container } = render(<SearchBar value="a" onChange={() => {}} onSubmit={onSubmit} placeholder="Search" />);
        expect(container.querySelector('form.search-bar-form')).not.toBeNull();
        fireEvent.click(screen.getByRole('button', { name: 'Search' }));
        expect(onSubmit).toHaveBeenCalledTimes(1);
    });

    it('allows a custom submit label and extra controls', () => {
        render(
            <SearchBar value="" onChange={() => {}} onSubmit={() => {}} submitLabel="Find" placeholder="Search">
                <label><input type="checkbox" /> Show deleted</label>
            </SearchBar>,
        );
        expect(screen.getByRole('button', { name: 'Find' })).toBeInTheDocument();
        expect(screen.getByLabelText('Show deleted')).toBeInTheDocument();
    });
});
