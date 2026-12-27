import { describe, it, expect, vi, beforeEach } from 'vitest';
import { renderHook, waitFor, act } from '@testing-library/react';
import { createQueryWrapper } from '../../test/queryWrapper';

vi.mock('../../api/client', () => ({
    apiClient: { get: vi.fn(), post: vi.fn() },
}));

import { apiClient } from '../../api/client';
import * as api from './installationApi';

const slot = { startDateTime: '2026-12-28T08:00:00Z', endDateTime: '2026-12-28T10:00:00Z' };
const appointment = { id: 'a1', status: 'confirmed', ...slot };
const area = { city: 'Tallinn', postcode: '10111' };

beforeEach(() => {
    vi.mocked(apiClient.get).mockReset();
    vi.mocked(apiClient.post).mockReset();
});

describe('installation api functions', () => {
    it('reads the order appointment, null when there is none', async () => {
        vi.mocked(apiClient.get).mockResolvedValueOnce({ data: { appointment } });
        await expect(api.getInstallationAppointment('o/1')).resolves.toEqual(appointment);
        expect(apiClient.get).toHaveBeenCalledWith('/api/me/orders/o%2F1/appointment');
        vi.mocked(apiClient.get).mockResolvedValueOnce({ data: { appointment: null } });
        await expect(api.getInstallationAppointment('o1')).resolves.toBeNull();
        vi.mocked(apiClient.get).mockResolvedValueOnce({ data: {} });
        await expect(api.getInstallationAppointment('o1')).resolves.toBeNull();
    });

    it('searches the free slots with the area', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { slots: [slot] } });
        await expect(api.searchInstallationSlots('o1', area)).resolves.toEqual([slot]);
        expect(apiClient.post).toHaveBeenCalledWith('/api/me/orders/o1/appointment/slots', area);
    });

    it('books a slot with the area', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { appointment } });
        await expect(api.bookInstallationSlot('o1', slot, area)).resolves.toEqual(appointment);
        expect(apiClient.post).toHaveBeenCalledWith('/api/me/orders/o1/appointment', { ...slot, ...area });
    });
});

describe('installation hooks', () => {
    it('the appointment query is off without an order id', () => {
        const { wrapper } = createQueryWrapper();
        renderHook(() => api.useInstallationAppointment(), { wrapper });
        expect(apiClient.get).not.toHaveBeenCalled();
    });

    it('the appointment query reads the appointment of the order', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: { appointment } });
        const { wrapper } = createQueryWrapper();
        const { result } = renderHook(() => api.useInstallationAppointment('o1'), { wrapper });
        await waitFor(() => expect(result.current.data).toEqual(appointment));
    });

    it('a failed read is not retried', async () => {
        vi.mocked(apiClient.get).mockRejectedValue(new Error('404'));
        const { wrapper } = createQueryWrapper();
        const { result } = renderHook(() => api.useInstallationAppointment('o1'), { wrapper });
        await waitFor(() => expect(result.current.isError).toBe(true));
        expect(apiClient.get).toHaveBeenCalledTimes(1);
    });

    it('searching returns the slots', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { slots: [slot] } });
        const { wrapper } = createQueryWrapper();
        const { result } = renderHook(() => api.useInstallationSlots('o1'), { wrapper });
        await act(async () => {
            await result.current.mutateAsync(area);
        });
        await waitFor(() => expect(result.current.data).toEqual([slot]));
    });

    it('a booking puts the appointment into the cache', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { appointment } });
        const { wrapper, queryClient } = createQueryWrapper();
        const { result } = renderHook(() => api.useBookInstallation('o1'), { wrapper });
        await act(async () => {
            await result.current.mutateAsync({ slot, area });
        });
        expect(queryClient.getQueryData(['installation-appointment', 'o1'])).toEqual(appointment);
    });

    it('a failed booking reads the appointment again', async () => {
        vi.mocked(apiClient.post).mockRejectedValue(new Error('409'));
        const { wrapper, queryClient } = createQueryWrapper();
        const invalidate = vi.spyOn(queryClient, 'invalidateQueries');
        const { result } = renderHook(() => api.useBookInstallation('o1'), { wrapper });
        await act(async () => {
            await result.current.mutateAsync({ slot, area }).catch(() => undefined);
        });
        expect(invalidate).toHaveBeenCalledWith({ queryKey: ['installation-appointment', 'o1'] });
    });
});
