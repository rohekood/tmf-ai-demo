/// <reference types="node" />
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, it, expect, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import { createQueryWrapper } from '../../test/queryWrapper';
import { ConfirmProvider } from '../../components/dialogs/ConfirmProvider';
import OrderStatusPage from './OrderStatusPage';
import OrderConfirmationPage from './OrderConfirmationPage';
import type { SagaStatusResponse } from './types';
// The body POCV returns for a COMPLETED saga and the BFF forwards unchanged. The same file is
// asserted by the POCV reply test and the BFF handler test (testdata/contracts/saga).

vi.mock('../../api/client', () => ({
    apiClient: { get: vi.fn(), post: vi.fn(), delete: vi.fn() },
}));

import { apiClient } from '../../api/client';

const completedSaga = JSON.parse(
    readFileSync(resolve(process.cwd(), '../../../testdata/contracts/saga/reply.pocv.saga.status.completed.json'), 'utf-8')
) as SagaStatusResponse;

function renderStatusPage() {
    const { wrapper: Wrapper } = createQueryWrapper();
    return render(
        <Wrapper><ConfirmProvider>
            <MemoryRouter initialEntries={[`/order/status/${completedSaga.id}`]}>
                <Routes>
                    <Route path="/order/status/:sagaId" element={<OrderStatusPage />} />
                    <Route path="/order/confirmation/:orderId" element={<OrderConfirmationPage />} />
                </Routes>
            </MemoryRouter>
        </ConfirmProvider></Wrapper>
    );
}

describe('order status redirect (saga response contract)', () => {
    it('the shared fixture is a COMPLETED saga that carries an orderId', () => {
        expect(completedSaga.status).toBe('COMPLETED');
        expect(completedSaga.orderId).toBeTruthy();
    });

    it('redirects to the confirmation page of the orderId the BFF returns', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: completedSaga });

        renderStatusPage();

        expect(await screen.findByText('COMPLETED')).toBeInTheDocument();
        // OrderStatusPage shows the completed state for 2 seconds before it navigates.
        expect(await screen.findByText('Order Confirmed!', {}, { timeout: 4000 })).toBeInTheDocument();
        expect(screen.getByText(completedSaga.orderId!)).toBeInTheDocument();
        expect(apiClient.get).toHaveBeenCalledWith(`/api/orders/saga/${completedSaga.id}`);
    });

    it('stays on the status page when a COMPLETED saga carries no orderId', async () => {
        const withoutOrder: Partial<SagaStatusResponse> = { ...completedSaga };
        delete withoutOrder.orderId;
        vi.mocked(apiClient.get).mockResolvedValue({ data: withoutOrder });

        renderStatusPage();

        expect(await screen.findByText('COMPLETED')).toBeInTheDocument();
        await new Promise((resolve) => setTimeout(resolve, 2500));
        expect(screen.queryByText('Order Confirmed!')).not.toBeInTheDocument();
    });
});
