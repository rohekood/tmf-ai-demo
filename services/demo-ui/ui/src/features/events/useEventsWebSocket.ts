import { useState, useEffect, useRef, useCallback } from 'react';
import { useAuth } from '../../auth/context';
import { getReconnectDelay, getWebSocketProtocols, getWebSocketUrl, MAX_RECONNECT_ATTEMPTS } from '../debug/useDebugWebSocket';

export type EventsConnectionStatus = 'connecting' | 'live' | 'reconnecting' | 'offline';

export interface LiveEvent {
    [key: string]: unknown;
}

// Live per-user events from the BFF (/ws/events). The BFF authenticates the
// socket with the JWT sent as the Sec-WebSocket-Protocol subprotocol
// ("access_token.<JWT>", never a query parameter; offered next to the fixed
// "tmf.v1", which the server selects so the JWT is not echoed back) and keys the connection by
// the token's subject, so no client id is sent.
//
// onEvent, when given, is called once for every event received (the latest callback is used; it
// need not be memoized). The returned events list only keeps the newest 100.
export function useEventsWebSocket(onEvent?: (event: LiveEvent) => void) {
    const { getAccessTokenSilently, isAuthenticated } = useAuth();
    const [events, setEvents] = useState<LiveEvent[]>([]);
    const [status, setStatus] = useState<EventsConnectionStatus>('connecting');
    const wsRef = useRef<WebSocket | null>(null);
    const attemptRef = useRef(0);
    const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
    const connectRef = useRef<() => void>(undefined);
    const onEventRef = useRef(onEvent);
    useEffect(() => {
        onEventRef.current = onEvent;
    }, [onEvent]);

    const scheduleReconnect = useCallback(() => {
        if (timerRef.current) return;
        if (attemptRef.current >= MAX_RECONNECT_ATTEMPTS) {
            setStatus('offline');
            return;
        }
        const delay = getReconnectDelay(attemptRef.current);
        attemptRef.current += 1;
        setStatus('reconnecting');
        timerRef.current = setTimeout(() => {
            timerRef.current = null;
            connectRef.current?.();
        }, delay);
    }, []);

    const connect = useCallback(async () => {
        if (!isAuthenticated) return;
        try {
            const token = await getAccessTokenSilently();
            const ws = new WebSocket(getWebSocketUrl('/ws/events'), getWebSocketProtocols(token));
            ws.onopen = () => {
                attemptRef.current = 0;
                setStatus('live');
            };
            ws.onmessage = (e) => {
                try {
                    const event: LiveEvent = JSON.parse(e.data);
                    setEvents((prev) => [event, ...prev].slice(0, 100));
                    onEventRef.current?.(event);
                } catch (err) {
                    console.error('Failed to parse event message:', err);
                }
            };
            ws.onclose = () => scheduleReconnect();
            ws.onerror = () => ws.close();
            wsRef.current = ws;
        } catch {
            scheduleReconnect();
        }
    }, [getAccessTokenSilently, isAuthenticated, scheduleReconnect]);

    useEffect(() => {
        connectRef.current = connect;
    }, [connect]);

    useEffect(() => {
        const timer = setTimeout(() => connect(), 0);
        return () => {
            clearTimeout(timer);
            if (timerRef.current) {
                clearTimeout(timerRef.current);
                timerRef.current = null;
            }
            const ws = wsRef.current;
            if (ws) {
                ws.onclose = null; // closing on unmount must not reconnect
                ws.close();
            }
        };
    }, [connect]);

    return { events, status, isConnected: status === 'live' };
}
