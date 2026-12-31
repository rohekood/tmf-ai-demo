import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { apiClient } from '../../api/client';

/** One free installation slot as the BFF offers it (RFC 3339 instants, UTC). */
export interface InstallationSlot {
    startDateTime: string;
    endDateTime: string;
}

/** The order's installation appointment: the slot and its status, nothing about the technician or the place. */
export interface InstallationAppointment extends InstallationSlot {
    id: string;
    status: string;
}

/** The area a technician must cover (both optional: an unrestricted crew covers everywhere). */
export interface InstallationArea {
    city: string;
    postcode: string;
}

const base = (orderId: string) => `/api/me/orders/${encodeURIComponent(orderId)}/appointment`;

/** The caller's live appointment of one of their own orders, null when there is none (404: not their order). */
export const getInstallationAppointment = async (orderId: string): Promise<InstallationAppointment | null> => {
    const { data } = await apiClient.get<{ appointment: InstallationAppointment | null }>(base(orderId));
    return data.appointment ?? null;
};

/** The free slots for the area (the next two weeks). */
export const searchInstallationSlots = async (orderId: string, area: InstallationArea): Promise<InstallationSlot[]> => {
    const { data } = await apiClient.post<{ slots: InstallationSlot[] }>(`${base(orderId)}/slots`, area);
    return data.slots;
};

/** Books one offered slot; the BFF answers 409 when it was taken meanwhile or the order has an appointment. */
export const bookInstallationSlot = async (
    orderId: string,
    slot: InstallationSlot,
    area: InstallationArea,
): Promise<InstallationAppointment> => {
    const { data } = await apiClient.post<{ appointment: InstallationAppointment }>(base(orderId), { ...slot, ...area });
    return data.appointment;
};

/** Moves the order's live appointment to another offered slot; 409 when the slot is gone or the visit can no longer move. */
export const rescheduleInstallation = async (orderId: string, slot: InstallationSlot): Promise<InstallationAppointment> => {
    const { data } = await apiClient.post<{ appointment: InstallationAppointment }>(`${base(orderId)}/reschedule`, slot);
    return data.appointment;
};

/** Cancels the order's live appointment, which frees the slot; 409 when the visit has started or is done. */
export const cancelInstallation = async (orderId: string): Promise<void> => {
    await apiClient.post(`${base(orderId)}/cancel`);
};

const appointmentKey = (orderId?: string) => ['installation-appointment', orderId];

export const useInstallationAppointment = (orderId?: string) =>
    useQuery({
        queryKey: appointmentKey(orderId),
        queryFn: () => getInstallationAppointment(orderId!),
        enabled: !!orderId,
        // 404 (not your order, or the route is off) and the like are not worth retrying: the step just stays out of the way.
        retry: false,
    });

export const useInstallationSlots = (orderId: string) =>
    useMutation({ mutationFn: (area: InstallationArea) => searchInstallationSlots(orderId, area) });

export const useBookInstallation = (orderId: string) => {
    const queryClient = useQueryClient();
    return useMutation({
        mutationFn: ({ slot, area }: { slot: InstallationSlot; area: InstallationArea }) => bookInstallationSlot(orderId, slot, area),
        onSuccess: (appointment) => queryClient.setQueryData(appointmentKey(orderId), appointment),
        // A 409 may mean the order has an appointment already: read it again so the step shows it.
        onError: () => queryClient.invalidateQueries({ queryKey: appointmentKey(orderId) }),
    });
};

export const useRescheduleInstallation = (orderId: string) => {
    const queryClient = useQueryClient();
    return useMutation({
        mutationFn: (slot: InstallationSlot) => rescheduleInstallation(orderId, slot),
        onSuccess: (appointment) => queryClient.setQueryData(appointmentKey(orderId), appointment),
    });
};

export const useCancelInstallation = (orderId: string) => {
    const queryClient = useQueryClient();
    return useMutation({
        mutationFn: () => cancelInstallation(orderId),
        // No live appointment is left: the step shows the booking form again.
        onSuccess: () => queryClient.setQueryData(appointmentKey(orderId), null),
        // A 409 may mean the visit started or is done: read the appointment again so the card shows its status.
        onError: () => queryClient.invalidateQueries({ queryKey: appointmentKey(orderId) }),
    });
};
