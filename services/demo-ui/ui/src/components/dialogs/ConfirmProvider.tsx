import { useCallback, useEffect, useRef, useState, type ReactNode } from 'react';
import { ConfirmContext, type ConfirmFn, type ConfirmOptions } from './Confirm';
import { ConfirmDialog } from './ConfirmDialog';

interface Pending {
    options: ConfirmOptions;
    resolve: (confirmed: boolean) => void;
}

/** Hosts the single ConfirmDialog behind useConfirm(). Mount once, inside the app providers. */
export function ConfirmProvider({ children }: { children: ReactNode }) {
    const [pending, setPending] = useState<Pending | null>(null);
    // The open request's resolver, also reachable from the callbacks below without a re-render.
    const pendingRef = useRef<Pending | null>(null);

    const settle = useCallback((confirmed: boolean) => {
        pendingRef.current?.resolve(confirmed);
        pendingRef.current = null;
        setPending(null);
    }, []);

    const confirm = useCallback<ConfirmFn>((options) => new Promise<boolean>((resolve) => {
        // A second request while one is open cancels the first rather than leaving it hanging.
        pendingRef.current?.resolve(false);
        const next = { options, resolve };
        pendingRef.current = next;
        setPending(next);
    }), []);

    // A page unmounting with a dialog open must not leave its awaiting handler hanging.
    useEffect(() => () => { pendingRef.current?.resolve(false); }, []);

    const options = pending?.options;
    return (
        <ConfirmContext.Provider value={confirm}>
            {children}
            <ConfirmDialog
                open={pending !== null}
                title={options?.title ?? ''}
                message={options?.message ?? ''}
                confirmLabel={options?.confirmLabel}
                cancelLabel={options?.cancelLabel}
                tone={options?.tone}
                onConfirm={() => settle(true)}
                onCancel={() => settle(false)}
            />
        </ConfirmContext.Provider>
    );
}
