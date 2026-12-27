import { useState, useMemo, useEffect, useRef, useSyncExternalStore } from 'react';
import { useDebugWebSocket } from './useDebugWebSocket';
import { DebugFilters } from './components/DebugFilters';
import { MessageFeed } from './components/MessageFeed';
import { MessageDetail } from './components/MessageDetail';
import type { DebugFilterState } from './types';
import { findMessageElement } from './focusMessage';
import { useInertAppChrome } from '../../components/layout/appChromeInert';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { Wifi, WifiOff } from 'lucide-react';
import './DebugConsolePage.css';
import { Button } from '../../components/button/Button';

const NARROW_QUERY = '(max-width: 1024px)';

/** At <=1024px the detail pane is a drawer (see DebugConsolePage.css); above it, a column. */
function isNarrow(): boolean {
    return typeof window.matchMedia === 'function' && window.matchMedia(NARROW_QUERY).matches;
}

function subscribeNarrow(onChange: () => void): () => void {
    if (typeof window.matchMedia !== 'function') return () => {};
    const mql = window.matchMedia(NARROW_QUERY);
    mql.addEventListener('change', onChange);
    return () => mql.removeEventListener('change', onChange);
}

/** Reactive version of isNarrow(): re-renders when the viewport crosses the breakpoint. */
function useIsNarrow(): boolean {
    return useSyncExternalStore(subscribeNarrow, isNarrow);
}

export default function DebugConsolePage() {
    const { messages, isConnected, status, reconnectAttempt, clearMessages, reconnect } = useDebugWebSocket();
    const [selectedId, setSelectedId] = useState<string | null>(null);

    const [filter, setFilter] = useState<DebugFilterState>({
        search: '',
        services: [],
        types: [],
    });

    const filteredMessages = useMemo(() => {
        return messages.filter((msg) => {
            // Search filter
            if (filter.search) {
                const searchLower = filter.search.toLowerCase();
                const matchesTopic = msg.topic.toLowerCase().includes(searchLower);
                const matchesPayload = JSON.stringify(msg.payload).toLowerCase().includes(searchLower);
                if (!matchesTopic && !matchesPayload) return false;
            }

            // Service filter
            if (filter.services.length > 0) {
                const msgService = msg.service;
                // Map unknown services to what they likely are if possible, or just exact match
                // Our consumer sets service from topic prefix "tmf.{service}"
                if (!filter.services.some(s => msgService.includes(s))) return false;
            }

            // Type filter
            if (filter.types.length > 0) {
                if (!filter.types.includes(msg.type)) return false;
            }

            return true;
        });
    }, [messages, filter]);

    const selectedMessage = useMemo(
        () => messages.find((m) => m.id === selectedId) || null,
        [messages, selectedId]
    );

    const narrow = useIsNarrow();
    // While the drawer is open the rest of the page is inert (as Layout does for its mobile drawer).
    const pageInert = narrow && selectedMessage !== null;
    // ...and so is the app shell (skip link, sidebar, header), which is outside this page: ask Layout.
    useInertAppChrome(pageInert);

    const detailsRef = useRef<HTMLDivElement>(null);
    const returnIdRef = useRef<string | null>(null);

    // Focus management: on open, into the drawer (<=1024px only; the wide column must not steal focus);
    // on close, back to the selected message at any width.
    useEffect(() => {
        if (selectedId !== null) {
            returnIdRef.current = selectedId;
            if (isNarrow()) detailsRef.current?.focus();
        } else if (returnIdRef.current !== null) {
            const id = returnIdRef.current;
            returnIdRef.current = null;
            findMessageElement(document, id)?.focus();
        }
    }, [selectedId]);

    useEffect(() => {
        if (selectedId === null) return;
        const onKeyDown = (e: KeyboardEvent) => {
            if (e.key === 'Escape' && isNarrow()) setSelectedId(null);
        };
        document.addEventListener('keydown', onKeyDown);
        return () => document.removeEventListener('keydown', onKeyDown);
    }, [selectedId]);

    return (
        <div className="debug-console">
            <div className="console-header" inert={pageInert}>
                <PageHeader
                    title="Debug Console"
                    badges={
                        <div className={`connection-status ${isConnected ? 'connected' : 'disconnected'}`} role="status">
                            {isConnected ? <Wifi size={16} /> : <WifiOff size={16} />}
                            <span>
                                {isConnected
                                    ? 'Live'
                                    : status === 'reconnecting'
                                        ? `Reconnecting… (${reconnectAttempt})`
                                        : status === 'connecting'
                                            ? 'Connecting…'
                                            : 'Event stream offline'}
                            </span>
                            {status === 'offline' && (
                                <Button variant="link" size="sm" onClick={reconnect}>
                                    Retry
                                </Button>
                            )}
                        </div>
                    }
                    actions={<span className="message-count">{messages.length} events captured</span>}
                />
            </div>

            <div className="console-layout">
                {/* Left Sidebar: Filters */}
                <div className="console-sidebar" inert={pageInert}>
                    <DebugFilters
                        filter={filter}
                        onChange={setFilter}
                        onClear={clearMessages}
                        totalCount={messages.length}
                        filteredCount={filteredMessages.length}
                    />
                </div>

                {/* Middle: Feed */}
                <div className="console-feed" inert={pageInert}>
                    <MessageFeed
                        messages={filteredMessages}
                        selectedId={selectedId}
                        onSelect={(msg) => setSelectedId(msg.id)}
                    />
                </div>

                {/* Right: Details */}
                <div
                    className={`console-details-scrim${selectedMessage ? ' is-open' : ''}`}
                    aria-hidden="true"
                    onClick={() => setSelectedId(null)}
                />
                <div
                    ref={detailsRef}
                    className={`console-details${selectedMessage ? ' is-open' : ''}`}
                    role="region"
                    aria-label="Message details"
                    tabIndex={-1}
                >
                    <MessageDetail
                        message={selectedMessage}
                        onClose={() => setSelectedId(null)}
                    />
                </div>
            </div>
        </div>
    );
}
