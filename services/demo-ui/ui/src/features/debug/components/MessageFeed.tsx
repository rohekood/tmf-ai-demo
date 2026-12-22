import { useLayoutEffect, useRef, useState } from 'react';
import type { DebugMessage } from '../types';
import { ArrowRight, Activity, Database, Terminal } from 'lucide-react';
import { findMessageElement } from '../focusMessage';
import { APP_LOCALE } from '../../../lib/format';
import './MessageFeed.css';

interface MessageFeedProps {
    messages: DebugMessage[];
    selectedId: string | null;
    onSelect: (message: DebugMessage) => void;
}

/**
 * A listbox with a roving tabindex: exactly one option is a tab stop (the active one), the arrow keys,
 * Home and End move it, Enter/Space select. The listbox itself is not focusable; the tabbable option
 * inside the scroll container also satisfies axe's scrollable-region-focusable.
 */
export function MessageFeed({ messages, selectedId, onSelect }: MessageFeedProps) {
    const [activeId, setActiveId] = useState<string | null>(null);
    const feedRef = useRef<HTMLDivElement>(null);
    // The option that has focus, and the ids as of the last commit, so that when it is evicted or
    // filtered out we know where it was and can hand focus to its nearest surviving neighbour.
    const focusedId = useRef<string | null>(null);
    const prevIds = useRef<string[]>([]);

    // A blur is also fired for the option being removed (Chromium after disconnecting it, other engines
    // possibly before). Decide after the current task's synchronous work, i.e. after React has committed
    // the eviction: only an option still in the document, and not superseded by a focus elsewhere in the
    // feed, was really left by the user.
    const forgetFocus = (id: string) => {
        queueMicrotask(() => {
            if (focusedId.current === id && feedRef.current !== null && findMessageElement(feedRef.current, id)?.isConnected) {
                focusedId.current = null;
            }
        });
    };

    // Removing the focused node leaves focus on <body>; focus that sits on some other element was moved
    // there by the user (its blur may not have been processed yet), so it must not be taken back.
    const focusWasDropped = () => document.activeElement === document.body;

    useLayoutEffect(() => {
        const ids = messages.map((m) => m.id);
        const lost = focusedId.current;
        if (lost !== null && !ids.includes(lost) && focusWasDropped()) {
            const at = prevIds.current.indexOf(lost);
            const alive = new Set(ids);
            let next: string | undefined;
            for (let d = 1; next === undefined && d < prevIds.current.length; d++) {
                next = [prevIds.current[at - d], prevIds.current[at + d]].find((id) => id !== undefined && alive.has(id));
            }
            // Nothing from before survived (a burst replaced the whole list): keep the same position.
            next ??= ids[Math.min(at, ids.length - 1)];
            if (next === undefined) {
                focusedId.current = null;
            } else {
                focusedId.current = next;
                setActiveId(next);
                findMessageElement(feedRef.current as HTMLElement, next)?.focus();
            }
        }
        prevIds.current = ids;
    }, [messages]);

    if (messages.length === 0) {
        return (
            <div className="message-feed empty">
                <p>No messages captured yet.</p>
                <span>Perform actions in the app to see events here.</span>
            </div>
        );
    }

    // The tab stop: the last item the user moved to, else the selection, else the first message.
    const tabStopId = [activeId, selectedId].find((id) => messages.some((m) => m.id === id)) ?? messages[0].id;

    const moveTo = (index: number, list: HTMLElement) => {
        const target = messages[index];
        setActiveId(target.id);
        findMessageElement(list, target.id)?.focus();
    };

    const onKeyDown = (e: React.KeyboardEvent<HTMLDivElement>, msg: DebugMessage, index: number) => {
        const list = e.currentTarget.parentElement as HTMLElement;
        const last = messages.length - 1;
        switch (e.key) {
            case 'Enter':
            case ' ':
                e.preventDefault();
                onSelect(msg);
                break;
            case 'ArrowDown':
                e.preventDefault();
                moveTo(Math.min(index + 1, last), list);
                break;
            case 'ArrowUp':
                e.preventDefault();
                moveTo(Math.max(index - 1, 0), list);
                break;
            case 'Home':
                e.preventDefault();
                moveTo(0, list);
                break;
            case 'End':
                e.preventDefault();
                moveTo(last, list);
                break;
        }
    };

    return (
        <div className="message-feed" role="listbox" aria-label="Captured messages" ref={feedRef}>
            {messages.map((msg, index) => (
                <div
                    key={msg.id}
                    className={`feed-item ${msg.type} ${selectedId === msg.id ? 'selected' : ''}`}
                    data-message-id={msg.id}
                    tabIndex={msg.id === tabStopId ? 0 : -1}
                    onClick={() => {
                        setActiveId(msg.id);
                        onSelect(msg);
                    }}
                    onFocus={() => { focusedId.current = msg.id; }}
                    onBlur={() => forgetFocus(msg.id)}
                    onKeyDown={(e) => onKeyDown(e, msg, index)}
                    role="option"
                    aria-selected={selectedId === msg.id}
                >
                    <div className="feed-item-icon">
                        {msg.type === 'command' && <Terminal size={16} />}
                        {msg.type === 'event' && <Activity size={16} />}
                        {msg.type === 'query' && <Database size={16} />}
                        {msg.type === 'unknown' && <ArrowRight size={16} />}
                    </div>
                    <div className="feed-item-content">
                        <div className="feed-item-header">
                            <span className="feed-topic">{msg.topic}</span>
                            <span className="feed-time">
                                {new Date(msg.timestamp).toLocaleTimeString(APP_LOCALE, { hour12: false, hour: '2-digit', minute: '2-digit', second: '2-digit', fractionalSecondDigits: 3 })}
                            </span>
                        </div>
                        <div className="feed-item-meta">
                            <span className="feed-service">{msg.service}</span>
                            {msg.correlationId && <span className="feed-correl">CID: {msg.correlationId.slice(-8)}</span>}
                        </div>
                    </div>
                </div>
            ))}
        </div>
    );
}
