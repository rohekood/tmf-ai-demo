import { describe, it, expect, vi, afterEach } from 'vitest'
import { renderHook, waitFor, act } from '@testing-library/react'
import { createQueryWrapper } from '../../test/queryWrapper'

vi.mock('../../api/client', () => ({
    apiClient: { get: vi.fn(), post: vi.fn(), delete: vi.fn() },
}))

import { apiClient } from '../../api/client'
import * as api from './api'

describe('ordering api functions', () => {
    it('checkQualification POSTs the address', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { available: true } })
        await expect(api.checkQualification({ address: {} } as never)).resolves.toEqual({ available: true })
        expect(apiClient.post).toHaveBeenCalledWith('/api/qualification/check', { address: {} })
    })
    it('addCartItem POSTs the item', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { cartId: 'c1' } })
        await expect(api.addCartItem({ offeringId: 'o' } as never)).resolves.toEqual({ cartId: 'c1' })
        expect(apiClient.post).toHaveBeenCalledWith('/api/cart/items', { offeringId: 'o' })
    })
    it('getCart and removeCartItem hit cart endpoints', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: { id: 'c1' } })
        await expect(api.getCart('c1')).resolves.toMatchObject({ id: 'c1', items: [], totalPrice: 0 })
        expect(apiClient.get).toHaveBeenCalledWith('/api/cart/c1')
        vi.mocked(apiClient.delete).mockResolvedValue({})
        await api.removeCartItem('c1', 'i1')
        expect(apiClient.delete).toHaveBeenCalledWith('/api/cart/c1/items/i1')
    })
    it('checkout POSTs and getSagaStatus GETs', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { sagaId: 'sg' } })
        await expect(api.checkout({ cartId: 'c' } as never)).resolves.toEqual({ sagaId: 'sg' })
        expect(apiClient.post).toHaveBeenCalledWith('/api/orders/checkout', { cartId: 'c' })
        vi.mocked(apiClient.get).mockResolvedValue({ data: { status: 'COMPLETED' } })
        await expect(api.getSagaStatus('sg')).resolves.toEqual({ status: 'COMPLETED' })
        expect(apiClient.get).toHaveBeenCalledWith('/api/orders/saga/sg')
    })
})

describe('payment capture config', () => {
    it('getPaymentConfig GETs the BFF config', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: { provider: 'mock', publishableKey: '', mock: true } })
        await expect(api.getPaymentConfig()).resolves.toEqual({ provider: 'mock', publishableKey: '', mock: true })
        expect(apiClient.get).toHaveBeenCalledWith('/api/payment/config')
    })

    it('usePaymentConfig loads it once and keeps it for the life of the page', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: { provider: 'stripe', publishableKey: 'pk_live_x', mock: false } })
        const { wrapper, queryClient } = createQueryWrapper()
        const q = renderHook(() => api.usePaymentConfig(), { wrapper })
        await waitFor(() => expect(q.result.current.data).toEqual({ provider: 'stripe', publishableKey: 'pk_live_x', mock: false }))
        const options = queryClient.getQueryCache().find({ queryKey: ['payment-config'] })!.options as unknown as { staleTime: unknown }
        expect(options.staleTime).toBe(Infinity)
    })
})

describe('ordering hooks', () => {
    it('queries are disabled without an id', () => {
        vi.mocked(apiClient.get).mockClear()
        const { wrapper } = createQueryWrapper()
        renderHook(() => api.useCart(), { wrapper })
        renderHook(() => api.useSagaStatus(), { wrapper })
        expect(apiClient.get).not.toHaveBeenCalled()
    })

    it('queries fetch with an id', async () => {
        vi.mocked(apiClient.get).mockImplementation(async (url: string) => ({ data: { url } }))
        const { wrapper } = createQueryWrapper()
        const c = renderHook(() => api.useCart('c1'), { wrapper })
        await waitFor(() => expect(c.result.current.data).toMatchObject({ id: undefined, items: [] }))
    })

    it('mutations call through', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { ok: 1 } })
        vi.mocked(apiClient.delete).mockResolvedValue({})
        const { wrapper } = createQueryWrapper()
        const a = renderHook(() => api.useCheckQualification(), { wrapper })
        const b = renderHook(() => api.useAddCartItem(), { wrapper })
        const d = renderHook(() => api.useRemoveCartItem(), { wrapper })
        const e = renderHook(() => api.useCheckout(), { wrapper })
        await act(async () => {
            await a.result.current.mutateAsync({} as never)
            await b.result.current.mutateAsync({} as never)
            await d.result.current.mutateAsync({ cartId: 'c', itemId: 'i' })
            await e.result.current.mutateAsync({} as never)
        })
        expect(apiClient.delete).toHaveBeenCalledWith('/api/cart/c/items/i')
        expect(apiClient.post).toHaveBeenCalledTimes(3)
    })

    it('saga status polls every 3s until COMPLETED, FAILED or TIMED_OUT', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: { status: 'RUNNING' } })
        const { wrapper, queryClient } = createQueryWrapper()
        renderHook(() => api.useSagaStatus('sg'), { wrapper })
        await waitFor(() => expect(apiClient.get).toHaveBeenCalled())
        const options = queryClient.getQueryCache().find({ queryKey: ['sagaStatus', 'sg'] })!.options as unknown as { refetchInterval: unknown }
        const interval = options.refetchInterval as (q: { state: { data?: { status: string } } }) => number | false
        expect(api.SAGA_POLL_INTERVAL_MS).toBe(3000)
        expect(interval({ state: { data: undefined } })).toBe(api.SAGA_POLL_INTERVAL_MS)
        expect(interval({ state: { data: { status: 'RUNNING' } } })).toBe(api.SAGA_POLL_INTERVAL_MS)
        expect(interval({ state: { data: { status: 'COMPLETED' } } })).toBe(false)
        expect(interval({ state: { data: { status: 'FAILED' } } })).toBe(false)
        expect(interval({ state: { data: { status: 'TIMED_OUT' } } })).toBe(false)
    })

    it('retries saga status 404s (saga not created yet) longer than other errors', () => {
        const notFound = { response: { status: 404 } }
        expect(api.shouldRetrySagaStatus(9, notFound)).toBe(true)
        expect(api.shouldRetrySagaStatus(10, notFound)).toBe(false)
        expect(api.shouldRetrySagaStatus(2, { response: { status: 500 } })).toBe(true)
        expect(api.shouldRetrySagaStatus(3, { response: { status: 500 } })).toBe(false)
        expect(api.shouldRetrySagaStatus(1, new Error('network'))).toBe(true)
        expect(api.shouldRetrySagaStatus(3, new Error('network'))).toBe(false)
        // A refused (non-uuid) saga id is not retried.
        expect(api.shouldRetrySagaStatus(0, { response: { status: 400 } })).toBe(false)
    })
})

describe('normalizeCart', () => {
    const wire = {
        id: 'c1',
        status: 'Active',
        totalPrice: 0,
        totalPriceAmount: 95.88,
        totalNetAmount: 79.9,
        totalTaxAmount: 15.98,
        taxRate: 0.2,
        totalPriceCurrency: 'EUR',
        items: [{ id: 'i1', offeringId: 'o1', quantity: 2, price: { amount: 49.95, currency: 'EUR' } }],
    }

    it('takes the gross total from totalPriceAmount, never the unset totalPrice', () => {
        expect(api.normalizeCart(wire)).toEqual({
            id: 'c1', status: 'Active', currency: 'EUR', totalPrice: 95.88, netAmount: 79.9, taxAmount: 15.98, taxRate: 0.2,
            items: [{ id: 'i1', offeringId: 'o1', quantity: 2, name: undefined, price: 49.95, currency: 'EUR' }],
        })
    })

    it('keeps missing net, tax and rate undefined and defaults a missing status to Active', () => {
        const cart = api.normalizeCart({ id: 'c2', totalPriceAmount: 10, totalPriceCurrency: 'EUR' })
        expect(cart).toMatchObject({ status: 'Active', totalPrice: 10, items: [] })
        expect(cart.netAmount).toBeUndefined()
        expect(cart.taxAmount).toBeUndefined()
        expect(cart.taxRate).toBeUndefined()
    })

    it('ignores the unset totalPrice and any flat item shape: only the real reply shape counts', () => {
        const cart = api.normalizeCart({
            id: 'c3', totalPrice: 79.9, currency: 'EUR',
            items: [{ id: 'i', offeringId: 'o', quantity: 1, price: 29.95, unitAmount: 5, currency: 'USD' }],
        } as never)
        expect(cart.totalPrice).toBe(0)
        expect(cart.currency).toBe('')
        expect(cart.items[0]).toMatchObject({ price: 0, currency: '' })
    })

    it('defaults an item without a price to 0 in the cart currency', () => {
        const cart = api.normalizeCart({
            id: 'c4', totalPriceCurrency: 'EUR',
            items: [{ id: 'b', offeringId: 'o', quantity: 1 }],
        })
        expect(cart.totalPrice).toBe(0)
        expect(cart.items.map((i) => [i.price, i.currency])).toEqual([[0, 'EUR']])
        expect(api.normalizeCart({ id: 'c5' }).currency).toBe('')
    })

    describe('one-time fee', () => {
        const fee = { priceType: 'oneTime', amount: 59.99, netAmount: 49.99, taxAmount: 10, taxRate: 0.2, currency: 'EUR' }
        const recurring = { priceType: 'recurring', amount: 95.88, currency: 'EUR' }

        it('reads the oneTime entry of cartTotalPrice and the item fee of itemPrice', () => {
            const cart = api.normalizeCart({
                ...wire,
                cartTotalPrice: [recurring, fee],
                items: [{
                    id: 'i1', offeringId: 'o1', quantity: 2, price: { amount: 49.95, currency: 'EUR' },
                    itemPrice: [
                        { priceType: 'recurring', unitPrice: 49.95, currency: 'EUR' },
                        { priceType: 'oneTime', unitPrice: 25, currency: 'EUR', taxRate: 0.2, netAmount: 50, taxAmount: 10 },
                    ],
                }],
            })
            expect(cart.totalPrice).toBe(95.88)
            expect(cart.oneTime).toEqual({ amount: 59.99, netAmount: 49.99, taxAmount: 10, taxRate: 0.2, currency: 'EUR' })
            expect(cart.items[0].oneTime).toEqual({ amount: 60, netAmount: 50, taxAmount: 10, taxRate: 0.2, currency: 'EUR' })
        })

        it('keeps the fee in its own currency and falls back to the cart currency', () => {
            const other = api.normalizeCart({ ...wire, cartTotalPrice: [recurring, { ...fee, currency: 'USD' }] })
            expect(other.oneTime?.currency).toBe('USD')
            const bare = api.normalizeCart({ ...wire, cartTotalPrice: [recurring, { priceType: 'oneTime', amount: 5 }] })
            expect(bare.oneTime).toMatchObject({ amount: 5, currency: 'EUR' })
        })

        it('derives an item fee gross from unitPrice when no net amount is given and tax is missing', () => {
            const cart = api.normalizeCart({
                ...wire,
                items: [{ id: 'i', offeringId: 'o', quantity: 1, itemPrice: [{ priceType: 'oneTime', unitPrice: 30 }] }],
            })
            expect(cart.items[0].oneTime).toMatchObject({ amount: 30, currency: 'EUR' })
        })

        it.each([
            ['no cartTotalPrice', {}],
            ['no oneTime entry', { cartTotalPrice: [recurring] }],
            ['a zero fee', { cartTotalPrice: [recurring, { ...fee, amount: 0 }] }],
            ['a non-finite fee', { cartTotalPrice: [recurring, { priceType: 'oneTime', amount: null, currency: 'EUR' }] }],
        ])('has no cart fee for %s', (_n, extra) => {
            expect(api.normalizeCart({ ...wire, ...extra } as never).oneTime).toBeUndefined()
        })

        it('has no item fee without a oneTime itemPrice or with a zero one', () => {
            const cart = api.normalizeCart({
                ...wire,
                items: [
                    { id: 'a', offeringId: 'o', quantity: 1, itemPrice: [{ priceType: 'recurring', unitPrice: 5 }] },
                    { id: 'b', offeringId: 'o', quantity: 1, itemPrice: [{ priceType: 'oneTime', unitPrice: 0 }] },
                ],
            })
            expect(cart.items.map((i) => i.oneTime)).toEqual([undefined, undefined])
        })
    })

    it('reads the line taxRate from the recurring itemPrice only', () => {
        const cart = api.normalizeCart({
            id: 'c',
            items: [
                { id: 'a', offeringId: 'o', quantity: 1, itemPrice: [{ priceType: 'recurring', taxRate: 0.09 }, { priceType: 'oneTime', unitPrice: 5, taxRate: 0.2 }] },
                { id: 'b', offeringId: 'o', quantity: 1, itemPrice: [{ priceType: 'recurring' }] },
                { id: 'c', offeringId: 'o', quantity: 1 },
            ],
        });
        expect(cart.items.map((i) => i.taxRate)).toEqual([0.09, undefined, undefined]);
    });

    // The cart always sends itemPrice, so an item without a fee has the recurring entry alone: that is
    // not a fee, and the item's shown price stays the flat recurring price.
    it('an item whose itemPrice is only the recurring entry has no fee and keeps its price', () => {
        const cart = api.normalizeCart({
            id: 'c',
            totalPriceCurrency: 'EUR',
            items: [
                {
                    id: 'a',
                    offeringId: 'o',
                    quantity: 1,
                    price: { amount: 40, currency: 'EUR' },
                    itemPrice: [{ priceType: 'recurring', unitPrice: 40, currency: 'EUR' }],
                },
            ],
        } as never)
        expect(cart.items[0].oneTime).toBeUndefined()
        expect(cart.items[0].price).toBe(40)
    })

    it('getCart keeps a null reply (unknown cart) as null', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: null })
        await expect(api.getCart('gone')).resolves.toBeNull()
    })
})

describe('useCart polling', () => {
    it('refetches every CART_PRICING_POLL_INTERVAL_MS only while the cart is Pricing', async () => {
        vi.useFakeTimers({ shouldAdvanceTime: true })
        try {
            let status = 'Pricing'
            vi.mocked(apiClient.get).mockImplementation(async () => ({ data: { id: 'c1', status } }))
            const { wrapper } = createQueryWrapper()
            const c = renderHook(() => api.useCart('c1'), { wrapper })
            await waitFor(() => expect(c.result.current.data?.status).toBe('Pricing'))
            const calls = vi.mocked(apiClient.get).mock.calls.length
            status = 'Active'
            await act(async () => { await vi.advanceTimersByTimeAsync(api.CART_PRICING_POLL_INTERVAL_MS + 50) })
            await waitFor(() => expect(c.result.current.data?.status).toBe('Active'))
            expect(vi.mocked(apiClient.get).mock.calls.length).toBeGreaterThan(calls)
            const settled = vi.mocked(apiClient.get).mock.calls.length
            await act(async () => { await vi.advanceTimersByTimeAsync(api.CART_PRICING_POLL_INTERVAL_MS * 3) })
            expect(vi.mocked(apiClient.get).mock.calls.length).toBe(settled)
        } finally {
            vi.useRealTimers()
        }
    })
})

describe('useCart Pricing poll', () => {
    const pricing = { id: 'c1', status: 'Pricing', totalPriceCurrency: 'EUR', items: [] }

    afterEach(() => vi.useRealTimers())

    it('bounds the poll: after the limit it stops refetching, reports a timeout and Retry polls again', async () => {
        vi.useFakeTimers()
        vi.mocked(apiClient.get).mockReset()
        vi.mocked(apiClient.get).mockResolvedValue({ data: pricing })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => api.useCart('c1'), { wrapper })
        await act(async () => { await vi.advanceTimersByTimeAsync(api.CART_PRICING_POLL_INTERVAL_MS * 3) })
        expect(result.current.pricingTimedOut).toBe(false)
        expect(vi.mocked(apiClient.get).mock.calls.length).toBeGreaterThan(2)
        await act(async () => { await vi.advanceTimersByTimeAsync(api.CART_PRICING_TIMEOUT_MS) })
        expect(result.current.pricingTimedOut).toBe(true)
        const settled = vi.mocked(apiClient.get).mock.calls.length
        await act(async () => { await vi.advanceTimersByTimeAsync(api.CART_PRICING_TIMEOUT_MS) })
        expect(vi.mocked(apiClient.get).mock.calls.length).toBe(settled)
        await act(async () => { result.current.retryPricing() })
        expect(result.current.pricingTimedOut).toBe(false)
        expect(vi.mocked(apiClient.get).mock.calls.length).toBe(settled + 1)
        await act(async () => { await vi.advanceTimersByTimeAsync(api.CART_PRICING_POLL_INTERVAL_MS * 2) })
        expect(vi.mocked(apiClient.get).mock.calls.length).toBeGreaterThan(settled + 1)
    })

    it('gives a later Pricing episode a fresh budget after the cart left Pricing', async () => {
        vi.useFakeTimers()
        vi.mocked(apiClient.get).mockReset()
        vi.mocked(apiClient.get).mockResolvedValue({ data: pricing })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => api.useCart('c1'), { wrapper })
        await act(async () => { await vi.advanceTimersByTimeAsync(api.CART_PRICING_TIMEOUT_MS + 100) })
        expect(result.current.pricingTimedOut).toBe(true)
        vi.mocked(apiClient.get).mockResolvedValue({ data: { ...pricing, status: 'Active' } })
        await act(async () => { await result.current.refetch(); await vi.advanceTimersByTimeAsync(1) })
        expect(result.current.pricingTimedOut).toBe(false)
        vi.mocked(apiClient.get).mockResolvedValue({ data: pricing })
        await act(async () => { await result.current.refetch(); await vi.advanceTimersByTimeAsync(1) })
        const calls = vi.mocked(apiClient.get).mock.calls.length
        await act(async () => { await vi.advanceTimersByTimeAsync(api.CART_PRICING_POLL_INTERVAL_MS * 2 + 100) })
        expect(vi.mocked(apiClient.get).mock.calls.length).toBeGreaterThan(calls)
        expect(result.current.pricingTimedOut).toBe(false)
    })

    it('stops polling when a refetch fails, and does not time out once priced', async () => {
        vi.useFakeTimers()
        vi.mocked(apiClient.get).mockReset()
        vi.mocked(apiClient.get).mockResolvedValueOnce({ data: pricing }).mockRejectedValue(new Error('down'))
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => api.useCart('c1'), { wrapper })
        await act(async () => { await vi.advanceTimersByTimeAsync(api.CART_PRICING_POLL_INTERVAL_MS * 2) })
        expect(result.current.error).toBeTruthy()
        const calls = vi.mocked(apiClient.get).mock.calls.length
        await act(async () => { await vi.advanceTimersByTimeAsync(api.CART_PRICING_POLL_INTERVAL_MS * 5) })
        expect(vi.mocked(apiClient.get).mock.calls.length).toBe(calls)
    })

    it('a priced cart never reports a timeout', async () => {
        vi.useFakeTimers()
        vi.mocked(apiClient.get).mockReset()
        vi.mocked(apiClient.get).mockResolvedValue({ data: { ...pricing, status: 'Active' } })
        const { wrapper } = createQueryWrapper()
        const { result } = renderHook(() => api.useCart('c1'), { wrapper })
        await act(async () => { await vi.advanceTimersByTimeAsync(api.CART_PRICING_TIMEOUT_MS * 2) })
        expect(result.current.pricingTimedOut).toBe(false)
        expect(vi.mocked(apiClient.get).mock.calls.length).toBe(1)
    })
})

describe('normalizeOrder and getOrder', () => {
    const fee = { priceType: 'oneTime', amount: 60, netAmount: 50, taxAmount: 10, taxRate: 0.2, currency: 'EUR' }
    const order = {
        id: 'o1',
        orderTotalPrice: [
            { priceType: 'recurring', amount: 95.88, netAmount: 79.9, taxAmount: 15.98, taxRate: 0.2, currency: 'EUR' },
            fee,
        ],
        productOrderItem: [
            {
                id: 'i1', offeringId: 'off-1', quantity: 1, price: { amount: 49.95, currency: 'EUR' },
                itemPrice: [{ priceType: 'oneTime', unitPrice: 50, netAmount: 50, taxAmount: 10, taxRate: 0.2, currency: 'EUR' }],
            },
        ],
    }

    it('takes the monthly total from the recurring entry and the fee from the oneTime one', () => {
        const cart = api.normalizeOrder(order)
        expect(cart).toMatchObject({
            id: 'o1', currency: 'EUR', totalPrice: 95.88, netAmount: 79.9, taxAmount: 15.98, taxRate: 0.2,
            oneTime: { amount: 60, netAmount: 50, taxAmount: 10, taxRate: 0.2, currency: 'EUR' },
        })
        expect(cart.items[0].oneTime?.amount).toBe(60)
    })

    it('carries the order state, and none when the order has none', () => {
        expect(api.normalizeOrder({ ...order, state: 'cancelled' }).state).toBe('cancelled')
        expect(api.normalizeOrder(order).state).toBeUndefined()
    })

    it('sums the items when the order has no total price list', () => {
        const cart = api.normalizeOrder({
            id: 'o2',
            productOrderItem: [
                { id: 'a', offeringId: 'x', quantity: 2, price: { amount: 5, currency: 'EUR' } },
                { id: 'b', offeringId: 'y', quantity: 1 },
            ],
        })
        expect(cart).toMatchObject({ totalPrice: 10, currency: 'EUR', netAmount: undefined, oneTime: undefined })
    })

    it('is empty for an order without items or totals', () => {
        expect(api.normalizeOrder({ id: 'o3' })).toMatchObject({ totalPrice: 0, currency: '', items: [] })
    })

    it('getOrder reads the owner-checked BFF endpoint with the id escaped', async () => {
        vi.mocked(apiClient.get).mockResolvedValue({ data: order })
        await expect(api.getOrder('o 1')).resolves.toMatchObject({ id: 'o1', totalPrice: 95.88 })
        expect(apiClient.get).toHaveBeenCalledWith('/api/me/orders/o%201')
    })

    it('useOrder fetches once, does not retry a 404, retries other errors, and stays idle without an id', async () => {
        vi.mocked(apiClient.get).mockReset()
        vi.mocked(apiClient.get).mockRejectedValue({ response: { status: 404 } })
        const { wrapper } = createQueryWrapper()
        const missing = renderHook(() => api.useOrder('o9'), { wrapper })
        await waitFor(() => expect(missing.result.current.isError).toBe(true))
        expect(apiClient.get).toHaveBeenCalledTimes(1)

        vi.mocked(apiClient.get).mockReset()
        vi.mocked(apiClient.get).mockRejectedValueOnce(new Error('boom')).mockResolvedValue({ data: order })
        const { wrapper: wrapper2 } = createQueryWrapper()
        const flaky = renderHook(() => api.useOrder('o1'), { wrapper: wrapper2 })
        await waitFor(() => expect(flaky.result.current.data?.id).toBe('o1'), { timeout: 4000 })

        vi.mocked(apiClient.get).mockReset()
        const { wrapper: wrapper3 } = createQueryWrapper()
        renderHook(() => api.useOrder(undefined), { wrapper: wrapper3 })
        expect(apiClient.get).not.toHaveBeenCalled()
    })
})

describe('cancelling an order', () => {
    it('cancelOrder POSTs the owner-checked BFF endpoint with the id escaped', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { id: 'o 1', state: 'cancelled' } })
        await expect(api.cancelOrder('o 1')).resolves.toEqual({ id: 'o 1', state: 'cancelled' })
        expect(apiClient.post).toHaveBeenCalledWith('/api/me/orders/o%201/cancel')
    })

    it('useCancelOrder cancels, then refetches that order', async () => {
        vi.mocked(apiClient.post).mockResolvedValue({ data: { id: 'o1', state: 'cancelled' } })
        const { wrapper, queryClient } = createQueryWrapper()
        const invalidate = vi.spyOn(queryClient, 'invalidateQueries')
        const { result } = renderHook(() => api.useCancelOrder('o1'), { wrapper })
        await act(async () => { result.current.mutate() })
        await waitFor(() => expect(result.current.isSuccess).toBe(true))
        expect(apiClient.post).toHaveBeenCalledWith('/api/me/orders/o1/cancel')
        expect(invalidate).toHaveBeenCalledWith({ queryKey: ['order', 'o1'] })
    })
})
