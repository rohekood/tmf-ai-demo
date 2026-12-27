import { act, fireEvent, screen, within } from '@testing-library/react';
import { expect } from 'vitest';

// These helpers use fireEvent inside act() and no timers, so they also work in tests that run
// under vi.useFakeTimers() (the deletion-polling tests), where waitFor/findBy would hang.

/** The open confirm dialog. Call right after the click that triggers useConfirm()'s promise. */
export const findConfirmDialog = async () => {
    await act(async () => {});
    return screen.getByRole('dialog');
};

async function press(name: string | RegExp) {
    const dialog = await findConfirmDialog();
    await act(async () => { fireEvent.click(within(dialog).getByRole('button', { name })); });
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
}

/** Click the dialog's confirm button (named by the call site's confirmLabel, e.g. "Delete"). */
export const acceptConfirm = (name: string | RegExp = 'Delete') => press(name);

/** Click the dialog's Cancel button. */
export const cancelConfirm = () => press('Cancel');
