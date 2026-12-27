import { render, renderHook, screen, fireEvent, act, within } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { MemoryRouter } from 'react-router-dom'
import PartyListPage from './PartyListPage'
import { __resetDeletionPollsForTests, useDeletionPolling } from './useDeletionPolling'
import * as api from './api'
import { ConfirmProvider } from '../../components/dialogs/ConfirmProvider'
import { acceptConfirm, cancelConfirm, findConfirmDialog } from '../../test/confirmDialog'
import { createQueryWrapper } from '../../test/queryWrapper'
import { advancePolling } from '../../test/advancePolling'

vi.mock('./api')
const showToast = vi.fn()
vi.mock('../../design-system/components/common/Toast', () => ({ useNotification: () => ({ showToast }) }))
const invalidateQueries = vi.fn()
vi.mock('@tanstack/react-query', async () => ({
    ...(await vi.importActual<typeof import('@tanstack/react-query')>('@tanstack/react-query')),
    useQueryClient: () => ({ invalidateQueries }),
}))
const getMock = vi.fn()
vi.mock('../../api/client', () => ({ apiClient: { get: (...a: unknown[]) => getMock(...a) } }))

const john = { id: 'p1', '@type': 'Individual', givenName: 'John', familyName: 'Doe', status: 'Active', identifications: [{ identificationType: 'ID', identificationId: '9' }] }
const acme = { id: 'p2', '@type': 'Organization', tradingName: 'Acme', status: 'Active' }
const gone = { id: 'p3', '@type': 'Individual', givenName: 'Gus', familyName: 'Gone', status: 'Deleted', identifications: [] }

const refetch = vi.fn()
const del = vi.fn()
const purge = vi.fn()
let deleteMutation: { mutate: typeof del; isPending: boolean }

function setup(data: unknown[] = [john, acme], error: unknown = null) {
    vi.mocked(api.useParties).mockReturnValue({ data, isLoading: false, error, refetch } as never)
    vi.mocked(api.useDeleteParty).mockReturnValue(deleteMutation as never)
    vi.mocked(api.usePurgeParty).mockReturnValue({ mutate: purge, isPending: false } as never)
}
const renderPage = (entry = '/parties') => render(
    <MemoryRouter initialEntries={[entry]}><ConfirmProvider><PartyListPage /></ConfirmProvider></MemoryRouter>,
    { wrapper: createQueryWrapper().wrapper },
)

beforeEach(() => {
    vi.clearAllMocks()
    deleteMutation = { mutate: del, isPending: false }
    setup()
})
afterEach(() => {
    vi.useRealTimers()
    __resetDeletionPollsForTests()
})

describe('PartyListPage search and filters', () => {
    it('only lists Active parties by default, and drops the status filter when showing deleted', () => {
        renderPage()
        expect(api.useParties).toHaveBeenLastCalledWith({ status: 'Active' })
        fireEvent.click(screen.getByLabelText('Show deleted'))
        expect(api.useParties).toHaveBeenLastCalledWith(undefined)
    })

    it('searches through the url (q) and combines with show-deleted', () => {
        renderPage('/parties?q=zed')
        expect(api.useParties).toHaveBeenLastCalledWith({ search: 'zed', status: 'Active' })
        fireEvent.click(screen.getByLabelText('Show deleted'))
        expect(api.useParties).toHaveBeenLastCalledWith({ search: 'zed' })
    })

    it('submitting the search form sets q, and an empty term clears it', () => {
        renderPage()
        const input = screen.getByPlaceholderText(/Search by name/)
        fireEvent.change(input, { target: { value: 'acme' } })
        fireEvent.submit(input.closest('form')!)
        expect(api.useParties).toHaveBeenLastCalledWith({ search: 'acme', status: 'Active' })
        fireEvent.change(input, { target: { value: '' } })
        fireEvent.submit(input.closest('form')!)
        expect(api.useParties).toHaveBeenLastCalledWith({ status: 'Active' })
    })

    it('shows a friendly error alert, not the raw message', () => {
        setup([], new Error('nope'))
        renderPage()
        expect(screen.getByRole('alert')).toHaveTextContent('Could not load parties')
        expect(screen.getByRole('alert')).not.toHaveTextContent('nope')
    })

    it('retries through refetch, then shows the data once it loads', () => {
        setup([], new Error('nope'))
        const { rerender } = renderPage()
        fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
        expect(refetch).toHaveBeenCalledTimes(1)
        setup([john, acme])
        rerender(<MemoryRouter initialEntries={['/parties']}><ConfirmProvider><PartyListPage /></ConfirmProvider></MemoryRouter>)
        expect(screen.queryByRole('alert')).toBeNull()
        expect(screen.getByText('2 parties')).toBeInTheDocument()
    })
})

describe('PartyListPage table', () => {
    it('renders sparse rows: unknown type badge and No ID', () => {
        setup([{ id: 'p9', givenName: 'X', familyName: 'Y', status: 'Active' }, acme])
        const { container } = renderPage()
        expect(container.querySelector('.badge-neutral.badge-capitalize')).toBeInTheDocument()
        expect(screen.getAllByText('No ID')).toHaveLength(2)
    })

    it('sorts by name asc then desc, and by identifier using given/trading names', () => {
        setup([john, acme, { ...john, id: 'p4', givenName: 'Abe', familyName: 'Zed', identifications: [] }])
        const { container } = renderPage()
        const order = () => Array.from(container.querySelectorAll('.party-name')).map(e => e.textContent)
        fireEvent.click(screen.getByText('Name'))
        expect(order()).toEqual(['Abe Zed', 'Acme', 'John Doe'])
        fireEvent.click(screen.getByText('Name'))
        expect(order()).toEqual(['John Doe', 'Acme', 'Abe Zed'])
        fireEvent.click(screen.getByText('Identifier'))
        // identifier keys: "Abe" (given), "Acme" (trading), "John" (given)
        expect(order()).toEqual(['Abe Zed', 'Acme', 'John Doe'])
    })

    it('deleted parties get a purge action instead of edit/delete', () => {
        setup([gone])
        renderPage()
        expect(screen.queryByTitle('Edit')).not.toBeInTheDocument()
        expect(screen.queryByTitle('Delete')).not.toBeInTheDocument()
        expect(screen.getByTitle('Permanently Delete')).toBeInTheDocument()
    })

    it('purges after confirmation, toasting and refreshing', async () => {
        setup([gone])
        renderPage()
        fireEvent.click(screen.getByTitle('Permanently Delete'))
        expect(await findConfirmDialog()).toHaveTextContent('This cannot be undone.')
        await cancelConfirm()
        expect(purge).not.toHaveBeenCalled()
        fireEvent.click(screen.getByTitle('Permanently Delete'))
        await acceptConfirm('Delete permanently')
        expect(purge).toHaveBeenCalledWith('p3', expect.any(Object))
        purge.mock.calls[0][1].onSuccess()
        expect(showToast).toHaveBeenCalledWith('Party permanently deleted', 'success')
        expect(invalidateQueries).toHaveBeenCalledWith({ queryKey: ['parties'] })
        purge.mock.calls[0][1].onError(new Error('locked'))
        expect(showToast).toHaveBeenLastCalledWith('Could not permanently delete the party. Please try again.', 'error')
        purge.mock.calls[0][1].onError({ response: { status: 403 }, message: 'Request failed with status code 403' })
        expect(showToast).toHaveBeenLastCalledWith('You are not allowed to permanently delete the party.', 'error')
        purge.mock.calls[0][1].onError({ response: { status: 500, data: { message: 'Party is locked by billing' } } })
        expect(showToast).toHaveBeenLastCalledWith('Party is locked by billing', 'error')
    })
})

describe('PartyListPage delete initiation errors', () => {
    const clickDelete = async () => {
        fireEvent.click(screen.getAllByTitle('Delete')[0])
        await acceptConfirm()
    }

    it('does nothing when the confirmation is declined', async () => {
        renderPage()
        fireEvent.click(screen.getAllByTitle('Delete')[0])
        await cancelConfirm()
        expect(del).not.toHaveBeenCalled()
    })

    it('explains a 409 conflict, using the server message when present', async () => {
        renderPage()
        await clickDelete()
        const { onError } = del.mock.calls[0][1]
        onError({ response: { status: 409, data: 'Has customers' } })
        expect(showToast).toHaveBeenLastCalledWith('Has customers', 'error')
        onError({ response: { status: 409, data: { error: 'Has customers (json)', correlationId: 'c1' } } })
        expect(showToast).toHaveBeenLastCalledWith('Has customers (json)', 'error')
        onError({ response: { status: 409 } })
        expect(showToast).toHaveBeenLastCalledWith('Cannot delete: party has linked customers.', 'error')
    })

    it('reports other failures with friendly text, not the raw message', async () => {
        renderPage()
        await clickDelete()
        del.mock.calls[0][1].onError(new Error('boom'))
        expect(showToast).toHaveBeenLastCalledWith('Could not delete the party. Please try again.', 'error')
        del.mock.calls[0][1].onError({ response: { status: 403 }, message: 'Request failed with status code 403' })
        expect(showToast).toHaveBeenLastCalledWith('You are not allowed to delete the party.', 'error')
        del.mock.calls[0][1].onError({ response: { status: 500, data: { message: 'Party is under legal hold' } } })
        expect(showToast).toHaveBeenLastCalledWith('Party is under legal hold', 'error')
    })
})

describe('PartyListPage deletion polling', () => {
    async function startDelete() {
        vi.useFakeTimers()
        const view = renderPage()
        fireEvent.click(screen.getAllByTitle('Delete')[0])
        await acceptConfirm()
        await act(async () => { del.mock.calls[0][1].onSuccess() })
        await advancePolling(0)
        expect(showToast).toHaveBeenCalledWith('Deletion initiated...', 'info')
        return view
    }

    it('reports success once the party is Deleted', async () => {
        getMock.mockResolvedValue({ data: { status: 'Deleted' } })
        await startDelete()
        expect(getMock).toHaveBeenCalledWith('/api/parties/p1')
        expect(showToast).toHaveBeenLastCalledWith('Party deleted successfully', 'success')
        expect(invalidateQueries).toHaveBeenCalledWith({ queryKey: ['parties'] })
    })

    it('reports failure when the party is still Active', async () => {
        getMock.mockResolvedValue({ data: { status: 'Active' } })
        await startDelete()
        expect(showToast).toHaveBeenLastCalledWith('Deletion failed: Party has active linked customers.', 'error')
    })

    it('reports any other final status', async () => {
        getMock.mockResolvedValue({ data: { status: 'Archived' } })
        await startDelete()
        expect(showToast).toHaveBeenLastCalledWith('Deletion ended with status: Archived', 'info')
    })

    it('polls every second while DeletionPending and gives up after 10 retries', async () => {
        getMock.mockResolvedValue({ data: { status: 'DeletionPending' } })
        await startDelete()
        expect(getMock).toHaveBeenCalledTimes(1)
        await advancePolling(1000)
        expect(getMock).toHaveBeenCalledTimes(2)
        await advancePolling(15000)
        expect(getMock).toHaveBeenCalledTimes(11) // attempts 0..10
        expect(showToast).toHaveBeenLastCalledWith('Deletion operation timed out. Please check status manually.', 'info')
        // the spinner is cleared, so the row can be deleted again
        expect(within(screen.getAllByRole('row')[1]).getByTitle('Delete')).not.toBeDisabled()
    })

    it('does not refresh the list after a timeout or a failed status check', async () => {
        const err = vi.spyOn(console, 'error').mockImplementation(() => {})
        getMock.mockResolvedValue({ data: { status: 'DeletionPending' } })
        await startDelete()
        await advancePolling(15000)
        expect(showToast).toHaveBeenLastCalledWith('Deletion operation timed out. Please check status manually.', 'info')
        expect(invalidateQueries).not.toHaveBeenCalled()
        getMock.mockRejectedValue(new Error('offline'))
        del.mockClear()
        fireEvent.click(screen.getAllByTitle('Delete')[0])
        await acceptConfirm()
        await act(async () => { del.mock.calls[0][1].onSuccess() })
        await advancePolling(0)
        expect(showToast).toHaveBeenLastCalledWith('Error checking deletion status', 'error')
        expect(invalidateQueries).not.toHaveBeenCalled()
        err.mockRestore()
    })

    it('refreshes a rendered row when a poll started elsewhere starts and ends', async () => {
        vi.useFakeTimers()
        getMock.mockResolvedValue({ data: { status: 'DeletionPending' } })
        renderPage()
        const rowDelete = () => within(screen.getAllByRole('row')[2]).getByTitle('Delete')
        expect(rowDelete()).not.toBeDisabled()
        expect(rowDelete().querySelector('.spin')).toBeNull()
        // a poll started by another mounted hook (e.g. the detail page) while the list stays rendered
        const other = renderHook(() => useDeletionPolling({ maxAttempts: 10 }))
        await act(async () => { other.result.current.start('p2') })
        expect(rowDelete()).toBeDisabled()
        expect(rowDelete().querySelector('.spin')).not.toBeNull()
        // its end re-enables the row
        getMock.mockResolvedValue({ data: { status: 'Deleted' } })
        await advancePolling(1010)
        expect(rowDelete()).not.toBeDisabled()
        expect(rowDelete().querySelector('.spin')).toBeNull()
    })

    it('disables the row while polling and keeps a toast coming in while another confirm dialog is open', async () => {
        getMock.mockResolvedValue({ data: { status: 'DeletionPending' } })
        await startDelete()
        const rows = screen.getAllByRole('row')
        expect(within(rows[1]).getByTitle('Delete')).toBeDisabled()
        expect(within(rows[2]).getByTitle('Delete')).not.toBeDisabled()
        fireEvent.click(within(rows[2]).getByTitle('Delete'))
        await findConfirmDialog()
        getMock.mockResolvedValue({ data: { status: 'Deleted' } })
        await advancePolling(1010)
        // the poll settled while the second confirm is still open, and did not close it
        expect(showToast).toHaveBeenLastCalledWith('Party deleted successfully', 'success')
        expect(screen.getByRole('dialog')).toBeInTheDocument()
        await cancelConfirm()
    })

    it('keeps polling after the page unmounts, then toasts and invalidates the list', async () => {
        getMock.mockResolvedValueOnce({ data: { status: 'DeletionPending' } })
        getMock.mockResolvedValue({ data: { status: 'Deleted' } })
        const { unmount } = await startDelete()
        expect(getMock).toHaveBeenCalledTimes(1)
        showToast.mockClear()
        invalidateQueries.mockClear()
        unmount()
        await advancePolling(20000)
        expect(getMock).toHaveBeenCalledTimes(2)
        expect(showToast).toHaveBeenCalledExactlyOnceWith('Party deleted successfully', 'success')
        expect(invalidateQueries).toHaveBeenCalledExactlyOnceWith({ queryKey: ['parties'] })
    })

    it('keeps the row disabled after leaving and reopening the list mid-poll, so no second DELETE is sent', async () => {
        getMock.mockResolvedValueOnce({ data: { status: 'DeletionPending' } })
        getMock.mockResolvedValue({ data: { status: 'Deleted' } })
        const { unmount } = await startDelete()
        expect(del).toHaveBeenCalledTimes(1)
        unmount()
        renderPage()
        const button = within(screen.getAllByRole('row')[1]).getByTitle('Delete')
        expect(button).toBeDisabled()
        fireEvent.click(button)
        expect(screen.queryByRole('dialog')).toBeNull()
        expect(del).toHaveBeenCalledTimes(1)
        expect(within(screen.getAllByRole('row')[2]).getByTitle('Delete')).not.toBeDisabled()
        // once the poll settles the remounted row is enabled again
        await advancePolling(1010)
        expect(within(screen.getAllByRole('row')[1]).getByTitle('Delete')).not.toBeDisabled()
    })

    it('declining the confirm starts no polling and leaves no timers', async () => {
        vi.useFakeTimers()
        renderPage()
        const before = vi.getTimerCount()
        fireEvent.click(screen.getAllByTitle('Delete')[0])
        await cancelConfirm()
        await advancePolling(20000)
        expect(del).not.toHaveBeenCalled()
        expect(getMock).not.toHaveBeenCalled()
        expect(vi.getTimerCount()).toBeLessThanOrEqual(before)
    })

    it('treats a 404 while polling as deleted', async () => {
        getMock.mockRejectedValue({ response: { status: 404 } })
        await startDelete()
        expect(showToast).toHaveBeenLastCalledWith('Party deleted successfully', 'success')
    })

    it('logs and toasts other polling errors, including non-object ones', async () => {
        const err = vi.spyOn(console, 'error').mockImplementation(() => {})
        getMock.mockRejectedValue({ response: { status: 500 } })
        await startDelete()
        expect(showToast).toHaveBeenLastCalledWith('Error checking deletion status', 'error')
        err.mockRestore()
    })

    it('handles a plain string rejection', async () => {
        const err = vi.spyOn(console, 'error').mockImplementation(() => {})
        getMock.mockRejectedValue('offline')
        await startDelete()
        expect(err).toHaveBeenCalledWith('Error checking status', 'offline')
        expect(showToast).toHaveBeenLastCalledWith('Error checking deletion status', 'error')
        err.mockRestore()
    })
})

describe('PartyListPage row action names', () => {
    it('falls back to the party id when names are empty, missing or partial', () => {
        setup([
            { id: 'p9', '@type': 'Individual', givenName: '', familyName: '', status: 'Active', identifications: [] },
            { id: 'p8', '@type': 'Organization', status: 'Active' },
            { id: 'p7', '@type': 'Individual', givenName: 'Solo', status: 'Active', identifications: [] },
        ])
        renderPage()
        expect(screen.getByRole('link', { name: 'Edit party p9' })).toBeInTheDocument()
        expect(screen.getByRole('link', { name: 'Edit party p8' })).toBeInTheDocument()
        expect(screen.getByRole('link', { name: 'Edit Solo' })).toBeInTheDocument()
        expect(screen.queryByRole('link', { name: /undefined/ })).toBeNull()
    })
})
