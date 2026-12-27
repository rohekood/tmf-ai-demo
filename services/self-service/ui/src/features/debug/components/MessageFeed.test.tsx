
import { render, screen, fireEvent } from '@testing-library/react';
import { MessageFeed } from './MessageFeed';
import { describe, it, expect, vi } from 'vitest';
import type { DebugMessage } from '../types';

describe('MessageFeed', () => {
    const mockMessages: DebugMessage[] = [
        {
            id: 'msg-1',
            type: 'command',
            topic: 'cmd.party.create',
            service: 'bff',
            timestamp: new Date().toISOString(),
            payload: {},
        },
        {
            id: 'msg-2',
            type: 'event',
            topic: 'evt.party.created',
            service: 'party-management',
            timestamp: new Date().toISOString(),
            payload: {},
        },
    ];
    const mockOnSelect = vi.fn();

    it('shows each message time as HH:mm:ss.SSS on a 24-hour clock', () => {
        const msg: DebugMessage = { ...mockMessages[0], timestamp: new Date(2026, 5, 14, 21, 3, 9, 45).toISOString() };
        render(<MessageFeed messages={[msg]} selectedId={null} onSelect={mockOnSelect} />);
        expect(screen.getByText('21:03:09.045')).toBeInTheDocument();
    });

    it('exposes a named listbox that is not itself a tab stop', () => {
        render(<MessageFeed messages={mockMessages} selectedId={null} onSelect={mockOnSelect} />);
        const list = screen.getByRole('listbox', { name: 'Captured messages' });
        expect(list).not.toHaveAttribute('tabindex');
        expect(screen.getAllByRole('option')).toHaveLength(2);
    });

    it('has exactly one tab stop (roving tabindex), on the first option by default', () => {
        render(<MessageFeed messages={mockMessages} selectedId={null} onSelect={mockOnSelect} />);
        const [a, b] = screen.getAllByRole('option');
        expect(a).toHaveAttribute('tabindex', '0');
        expect(b).toHaveAttribute('tabindex', '-1');
    });

    it('puts the tab stop on the selected option and marks it aria-selected', () => {
        render(<MessageFeed messages={mockMessages} selectedId="msg-2" onSelect={mockOnSelect} />);
        const [a, b] = screen.getAllByRole('option');
        expect(a).toHaveAttribute('tabindex', '-1');
        expect(a).toHaveAttribute('aria-selected', 'false');
        expect(b).toHaveAttribute('tabindex', '0');
        expect(b).toHaveAttribute('aria-selected', 'true');
    });

    it('moves focus and the tab stop with ArrowDown/ArrowUp, clamped at the ends', () => {
        render(<MessageFeed messages={mockMessages} selectedId={null} onSelect={mockOnSelect} />);
        const [a, b] = screen.getAllByRole('option');
        a.focus();
        fireEvent.keyDown(a, { key: 'ArrowUp' });
        expect(a).toHaveFocus();
        fireEvent.keyDown(a, { key: 'ArrowDown' });
        expect(b).toHaveFocus();
        expect(b).toHaveAttribute('tabindex', '0');
        expect(a).toHaveAttribute('tabindex', '-1');
        fireEvent.keyDown(b, { key: 'ArrowDown' });
        expect(b).toHaveFocus();
        fireEvent.keyDown(b, { key: 'ArrowUp' });
        expect(a).toHaveFocus();
    });

    it('Home and End jump to the first and last option', () => {
        render(<MessageFeed messages={mockMessages} selectedId={null} onSelect={mockOnSelect} />);
        const [a, b] = screen.getAllByRole('option');
        fireEvent.keyDown(a, { key: 'End' });
        expect(b).toHaveFocus();
        fireEvent.keyDown(b, { key: 'Home' });
        expect(a).toHaveFocus();
    });

    it('Enter and Space select the focused option; other keys do nothing', () => {
        const onSelect = vi.fn();
        render(<MessageFeed messages={mockMessages} selectedId={null} onSelect={onSelect} />);
        const [a, b] = screen.getAllByRole('option');
        fireEvent.keyDown(a, { key: 'Enter' });
        fireEvent.keyDown(b, { key: ' ' });
        fireEvent.keyDown(b, { key: 'x' });
        expect(onSelect).toHaveBeenCalledTimes(2);
        expect(onSelect).toHaveBeenNthCalledWith(1, mockMessages[0]);
        expect(onSelect).toHaveBeenNthCalledWith(2, mockMessages[1]);
    });

    it('clicking an option makes it the tab stop', () => {
        render(<MessageFeed messages={mockMessages} selectedId={null} onSelect={mockOnSelect} />);
        const [a, b] = screen.getAllByRole('option');
        fireEvent.click(b);
        expect(b).toHaveAttribute('tabindex', '0');
        expect(a).toHaveAttribute('tabindex', '-1');
    });

    it('falls back to the first option when the active message leaves the feed', () => {
        const { rerender } = render(<MessageFeed messages={mockMessages} selectedId={null} onSelect={mockOnSelect} />);
        fireEvent.keyDown(screen.getAllByRole('option')[0], { key: 'End' });
        rerender(<MessageFeed messages={[mockMessages[0]]} selectedId={null} onSelect={mockOnSelect} />);
        expect(screen.getAllByRole('option')[0]).toHaveAttribute('tabindex', '0');
    });

    it('renders empty state', () => {
        render(<MessageFeed messages={[]} selectedId={null} onSelect={mockOnSelect} />);
        expect(screen.getByText('No messages captured yet.')).toBeInTheDocument();
    });

    it('renders list of messages', () => {
        render(<MessageFeed messages={mockMessages} selectedId={null} onSelect={mockOnSelect} />);

        expect(screen.getByText('cmd.party.create')).toBeInTheDocument();
        expect(screen.getByText('evt.party.created')).toBeInTheDocument();
        expect(screen.getByText('bff')).toBeInTheDocument();
        expect(screen.getByText('party-management')).toBeInTheDocument();
    });

    it('highlights selected message', () => {
        const { container } = render(
            <MessageFeed messages={mockMessages} selectedId="msg-1" onSelect={mockOnSelect} />
        );

        // Check for 'selected' class
        const selectedItem = container.querySelector('.feed-item.selected');
        expect(selectedItem).toBeInTheDocument();
        expect(selectedItem).toHaveTextContent('cmd.party.create');
    });

    it('calls onSelect when message clicked', () => {
        render(<MessageFeed messages={mockMessages} selectedId={null} onSelect={mockOnSelect} />);

        fireEvent.click(screen.getByText('cmd.party.create'));
        expect(mockOnSelect).toHaveBeenCalledWith(mockMessages[0]);
    });

    it('renders query/unknown types and a truncated correlation id', () => {
        const messages: DebugMessage[] = [
            { id: 'q', type: 'query', topic: 'qry.get', service: 'svc', timestamp: new Date().toISOString(), payload: {}, correlationId: 'abcdef12345678' },
            { id: 'u', type: 'unknown', topic: 'unk', service: 'svc', timestamp: new Date().toISOString(), payload: {} },
        ];
        render(<MessageFeed messages={messages} selectedId={null} onSelect={mockOnSelect} />);

        expect(screen.getByText('qry.get')).toBeInTheDocument();
        expect(screen.getByText('unk')).toBeInTheDocument();
        // correlationId present -> last 8 chars shown
        expect(screen.getByText('CID: 12345678')).toBeInTheDocument();
    });
});
