import { render, screen, fireEvent, within } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import MyNotificationsPage from './MyNotificationsPage'
import * as api from './api'

vi.mock('./api', async (orig) => ({
    ...(await orig<typeof import('./api')>()),
    useMyNotifications: vi.fn(),
    useMyLoyaltyAccount: vi.fn(),
    NOTIFICATIONS_PAGE_SIZE: 2,
}))

const refetch = vi.fn()
const note = (id: string, state: string, extra = {}) => ({
    id, state, messageType: 'email', subject: `Subject ${id}`, content: `Body ${id}`, createdDate: '2027-01-01T09:00:00Z', ...extra,
})

function setup(
    items: unknown[] | undefined,
    opts: { isLoading?: boolean; error?: unknown; total?: number } = {},
    loyalty: { data?: unknown; isLoading?: boolean; error?: unknown } = { data: null },
) {
    vi.mocked(api.useMyNotifications).mockReturnValue({
        data: items && { items, total: opts.total }, isLoading: opts.isLoading ?? false, error: opts.error ?? null, refetch,
    } as never)
    vi.mocked(api.useMyLoyaltyAccount).mockReturnValue({ data: loyalty.data, isLoading: loyalty.isLoading ?? false, error: loyalty.error ?? null } as never)
}

beforeEach(() => vi.clearAllMocks())

describe('MyNotificationsPage', () => {
    it('shows the notifications with their delivery state and the points balance', () => {
        setup(
            [note('m2', 'completed', { sendTime: '2027-01-02T10:00:00Z' }), note('m1', 'failed'), note('m0', 'initial'), note('m-1', 'inProgress'), note('m-2', 'weird')],
            {},
            { data: { id: 'a1', status: 'active', balance: { amount: 1250, unit: 'point' }, lastUpdate: '2027-01-02T00:00:00Z' } },
        )
        render(<MyNotificationsPage />)
        const rows = screen.getAllByTestId('notification')
        expect(rows).toHaveLength(5)
        expect(within(rows[0]).getByText('Subject m2')).toBeInTheDocument()
        expect(within(rows[0]).getByText('Sent')).toBeInTheDocument()
        expect(within(rows[1]).getByText('Not delivered')).toBeInTheDocument()
        expect(within(rows[2]).getByText('Queued')).toBeInTheDocument()
        expect(within(rows[3]).getByText('Sending')).toBeInTheDocument()
        expect(within(rows[4]).getByText('weird')).toBeInTheDocument()
        expect(screen.getByTestId('points-balance')).toHaveTextContent('1,250 points')
        expect(screen.getByText(/^Updated /)).toBeInTheDocument()
    })

    it('says one point in the singular', () => {
        setup([], {}, { data: { id: 'a', status: 'active', balance: { amount: 1, unit: 'point' }, lastUpdate: '2027-01-02T00:00:00Z' } })
        render(<MyNotificationsPage />)
        expect(screen.getByTestId('points-balance')).toHaveTextContent('1 point')
        expect(screen.getByTestId('points-balance')).not.toHaveTextContent('1 points')
    })

    it('shows zero points and how to earn them when there is no account yet', () => {
        setup([])
        render(<MyNotificationsPage />)
        expect(screen.getByTestId('points-balance')).toHaveTextContent('0 points')
        expect(screen.getByText(/You earn points when an order/)).toBeInTheDocument()
        expect(screen.getByText('You have no notifications yet.')).toBeInTheDocument()
    })

    it('shows loading states', () => {
        setup(undefined, { isLoading: true }, { isLoading: true })
        render(<MyNotificationsPage />)
        expect(screen.getByText('Loading points...')).toBeInTheDocument()
        expect(screen.getByText('Loading notifications...')).toBeInTheDocument()
        expect(screen.queryByRole('navigation', { name: 'Notifications pages' })).toBeNull()
    })

    it('shows an error state and retries; a points failure does not hide the notifications', () => {
        setup(undefined, { error: new Error('down') }, { error: new Error('down') })
        render(<MyNotificationsPage />)
        expect(screen.getByText('Your points balance could not be loaded.')).toBeInTheDocument()
        expect(screen.getByText(/Could not load notifications/)).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
        expect(refetch).toHaveBeenCalledTimes(1)
    })

    it('says so when the BFF route is off (404)', () => {
        setup(undefined, { error: Object.assign(new Error('nf'), { response: { status: 404 } }) })
        render(<MyNotificationsPage />)
        expect(screen.getByText('Notifications are not available yet.')).toBeInTheDocument()
    })

    it('pages with exact totals', () => {
        setup([note('a', 'completed'), note('b', 'completed')], { total: 5 })
        render(<MyNotificationsPage />)
        expect(screen.getByText('Page 1 of 3 (5 in total)')).toBeInTheDocument()
        expect(screen.getByRole('button', { name: 'Previous' })).toBeDisabled()
        fireEvent.click(screen.getByRole('button', { name: 'Next' }))
        expect(vi.mocked(api.useMyNotifications)).toHaveBeenLastCalledWith({ offset: 2, limit: 2 })
        fireEvent.click(screen.getByRole('button', { name: 'Previous' }))
        expect(vi.mocked(api.useMyNotifications)).toHaveBeenLastCalledWith({ offset: 0, limit: 2 })
    })

    it('treats a full page as "more" when the total is unknown, and a short one as the end', () => {
        setup([note('a', 'completed'), note('b', 'completed')])
        const { unmount } = render(<MyNotificationsPage />)
        expect(screen.getByRole('button', { name: 'Next' })).toBeEnabled()
        expect(screen.getByText('Page 1')).toBeInTheDocument()
        unmount()
        setup([note('a', 'completed')])
        render(<MyNotificationsPage />)
        expect(screen.queryByRole('navigation', { name: 'Notifications pages' })).toBeNull()
    })

    it('offers a way back from an empty later page', () => {
        setup([])
        vi.mocked(api.useMyNotifications).mockImplementation(((paging: { offset: number }) => ({
            data: { items: paging.offset === 0 ? [note('a', 'completed'), note('b', 'completed')] : [], total: 4 },
            isLoading: false, error: null, refetch,
        })) as never)
        render(<MyNotificationsPage />)
        fireEvent.click(screen.getByRole('button', { name: 'Next' }))
        expect(screen.getByText('No more notifications.')).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: 'Back to the first page' }))
        expect(screen.getAllByTestId('notification')).toHaveLength(2)
    })
})
