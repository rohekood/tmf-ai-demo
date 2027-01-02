import { useState, type ReactNode } from 'react';
import './ordering.css';
import { Button } from '../../components/button/Button';
import { FormField } from '../../components/form/FormField';
import { saveErrorMessage } from '../../lib/saveError';
import {
    useBookInstallation,
    useCancelInstallation,
    useInstallationAppointment,
    useInstallationSlots,
    useRescheduleInstallation,
    type InstallationAppointment,
    type InstallationArea,
    type InstallationSlot,
} from './installationApi';
import { formatSlot, formatSlotTime, groupSlotsByDay } from './slotFormat';

interface ViewProps {
    /** The order's appointment; null when it has none yet, undefined while it is being read. */
    appointment: InstallationAppointment | null | undefined;
    /** Reading the appointment failed (the route may be off): the step stays out of the way. */
    unavailable: boolean;
    area: InstallationArea;
    onAreaChange: (area: InstallationArea) => void;
    /** The free slots once searched, undefined before the first search. */
    slots: InstallationSlot[] | undefined;
    searching: boolean;
    searchError?: string;
    onSearch: () => void;
    selected: InstallationSlot | undefined;
    onSelect: (slot: InstallationSlot) => void;
    booking: boolean;
    bookError?: string;
    /** Books the chosen slot (the button is disabled until one is chosen). */
    onBook: (slot: InstallationSlot) => void;
    /** Changing a booked appointment: omitted, the booked card is read-only. */
    change?: ChangeProps;
}

/** What the booked card needs to move or cancel the appointment. */
interface ChangeProps {
    /** Choosing a new slot instead of showing the booked card's buttons. */
    rescheduling: boolean;
    onStartReschedule: () => void;
    /** Back to the booked card with the current time kept. */
    onStopReschedule: () => void;
    moving: boolean;
    moveError?: string;
    /** Moves the appointment to the chosen slot. */
    onReschedule: (slot: InstallationSlot) => void;
    /** Asking "are you sure?" before the cancel. */
    confirmingCancel: boolean;
    onAskCancel: () => void;
    onKeepAppointment: () => void;
    cancelling: boolean;
    cancelError?: string;
    onCancel: () => void;
}

interface PickerProps {
    area: InstallationArea;
    onAreaChange: (area: InstallationArea) => void;
    slots: InstallationSlot[] | undefined;
    searching: boolean;
    searchError?: string;
    onSearch: () => void;
    selected: InstallationSlot | undefined;
    onSelect: (slot: InstallationSlot) => void;
    /** The label of the button that acts on the chosen slot. */
    actionLabel: string;
    acting: boolean;
    actionError?: string;
    onAction: (slot: InstallationSlot) => void;
    /** Buttons next to the action (the way back). */
    extra?: ReactNode;
    /** The area is the booked place (the BFF resolves it), so the customer types none. */
    areaFixed?: boolean;
}

/** The area form, the free slots grouped by day and the button that acts on the chosen one. */
function SlotPicker(p: PickerProps) {
    const days = p.slots ? groupSlotsByDay(p.slots) : [];
    return (
        <>
            <form
                className="form installation__search"
                onSubmit={(e) => {
                    e.preventDefault();
                    p.onSearch();
                }}
            >
                {!p.areaFixed && (
                    <div className="form-grid">
                        <FormField label="City" htmlFor="installation-city" hint="Leave both empty for any area.">
                            <input
                                id="installation-city"
                                type="text"
                                maxLength={100}
                                value={p.area.city}
                                onChange={(e) => p.onAreaChange({ ...p.area, city: e.target.value })}
                            />
                        </FormField>
                        <FormField label="Postcode" htmlFor="installation-postcode">
                            <input
                                id="installation-postcode"
                                type="text"
                                maxLength={100}
                                value={p.area.postcode}
                                onChange={(e) => p.onAreaChange({ ...p.area, postcode: e.target.value })}
                            />
                        </FormField>
                    </div>
                )}
                <Button variant="secondary" type="submit" loading={p.searching}>
                    {p.slots ? 'Refresh free slots' : 'Show free slots'}
                </Button>
            </form>
            {p.searchError && (
                <p className="alert alert-danger" role="alert">{p.searchError}</p>
            )}
            {p.slots && days.length === 0 && (
                <p className="field-hint" role="status" data-testid="installation-no-slots">
                    There are no free slots in the next two weeks.
                </p>
            )}
            {days.length > 0 && (
                <fieldset className="installation__slots" data-testid="installation-slots">
                    <legend className="installation__legend">Free slots</legend>
                    {days.map(({ day, slots }) => (
                        <div key={day} className="installation__day" role="group" aria-label={day}>
                            <h3 className="installation__day-title">{day}</h3>
                            <div className="installation__times">
                                {slots.map((slot) => {
                                    const id = `installation-slot-${slot.startDateTime}`;
                                    return (
                                        <label key={slot.startDateTime} htmlFor={id} className="installation__slot">
                                            <input
                                                id={id}
                                                type="radio"
                                                name="installation-slot"
                                                checked={p.selected?.startDateTime === slot.startDateTime}
                                                onChange={() => p.onSelect(slot)}
                                            />
                                            <span>{formatSlotTime(slot)}</span>
                                        </label>
                                    );
                                })}
                            </div>
                        </div>
                    ))}
                </fieldset>
            )}
            {p.actionError && (
                <p className="alert alert-danger" role="alert">{p.actionError}</p>
            )}
            {(days.length > 0 || p.extra) && (
                <div className="installation__actions">
                    {days.length > 0 && (
                        <Button variant="primary" disabled={!p.selected} loading={p.acting} onClick={() => p.onAction(p.selected as InstallationSlot)}>
                            {p.actionLabel}
                        </Button>
                    )}
                    {p.extra}
                </div>
            )}
        </>
    );
}

/**
 * The installation step of the order: books a technician visit for the order just placed. Optional,
 * so the order is complete without it. Presentational: InstallationStep wires it to the BFF.
 */
export function InstallationStepView(p: ViewProps) {
    if (p.unavailable) {
        return (
            <p className="field-hint" role="status" data-testid="installation-unavailable">
                Installation scheduling is not available right now.
            </p>
        );
    }
    if (p.appointment === undefined) {
        return (
            <p className="field-hint" role="status" data-testid="installation-loading">
                Checking your installation appointment…
            </p>
        );
    }
    const c = p.change;
    if (p.appointment && c?.rescheduling) {
        return (
            <section className="card installation" aria-labelledby="installation-title" data-testid="installation-reschedule">
                <h2 className="section-title" id="installation-title">Choose a new time</h2>
                <p className="field-hint">
                    Your visit is now on {formatSlot(p.appointment)}. Free slots are shown for the address of your booking. Times are in UTC.
                </p>
                <SlotPicker
                    {...p}
                    areaFixed
                    actionLabel="Move to selected slot"
                    acting={c.moving}
                    actionError={c.moveError}
                    onAction={c.onReschedule}
                    extra={<Button variant="ghost" onClick={c.onStopReschedule}>Keep current time</Button>}
                />
            </section>
        );
    }
    if (p.appointment) {
        // Only a confirmed visit can still be changed; a completed one is history.
        const changeable = c && p.appointment.status === 'confirmed';
        return (
            <section className="card installation" aria-labelledby="installation-title" data-testid="installation-booked">
                <h2 className="section-title" id="installation-title">Installation booked</h2>
                <p>
                    A technician visits you on <strong>{formatSlot(p.appointment)}</strong>.
                </p>
                <p className="field-hint">Status: {p.appointment.status}</p>
                {changeable && c.cancelError && (
                    <p className="alert alert-danger" role="alert">{c.cancelError}</p>
                )}
                {changeable && !c.confirmingCancel && (
                    <div className="installation__actions">
                        <Button variant="secondary" onClick={c.onStartReschedule}>Change time</Button>
                        <Button variant="ghost" onClick={c.onAskCancel}>Cancel appointment</Button>
                    </div>
                )}
                {changeable && c.confirmingCancel && (
                    <div className="installation__actions" role="group" aria-label="Confirm cancelling the appointment">
                        <p className="field-hint">Cancel this appointment? The slot is released and you can book another time.</p>
                        <Button variant="danger" loading={c.cancelling} onClick={c.onCancel}>Yes, cancel the appointment</Button>
                        <Button variant="ghost" onClick={c.onKeepAppointment}>Keep appointment</Button>
                    </div>
                )}
            </section>
        );
    }
    return (
        <section className="card installation" aria-labelledby="installation-title" data-testid="installation-step">
            <h2 className="section-title" id="installation-title">Schedule your installation</h2>
            <p className="field-hint">
                Optional: pick a time for the technician now, or skip this step. Times are in UTC.
            </p>
            <SlotPicker {...p} actionLabel="Book selected slot" acting={p.booking} actionError={p.bookError} onAction={p.onBook} />
        </section>
    );
}

/** The installation step of the order confirmation page, wired to the BFF. */
export default function InstallationStep({ orderId }: { orderId: string }) {
    const appointment = useInstallationAppointment(orderId);
    const search = useInstallationSlots(orderId);
    const book = useBookInstallation(orderId);
    const move = useRescheduleInstallation(orderId);
    const cancel = useCancelInstallation(orderId);
    const [area, setArea] = useState<InstallationArea>({ city: '', postcode: '' });
    const [selected, setSelected] = useState<InstallationSlot>();
    const [rescheduling, setRescheduling] = useState(false);
    const [confirmingCancel, setConfirmingCancel] = useState(false);

    const onSearch = () => {
        setSelected(undefined);
        book.reset();
        move.reset();
        search.mutate(area);
    };
    // The slot was taken (or no longer offered): the chosen one is gone, show what is free now.
    const refreshAfterConflict = () => {
        setSelected(undefined);
        search.mutate(area);
    };
    const onBook = (slot: InstallationSlot) => {
        book.mutate({ slot, area }, { onError: refreshAfterConflict });
    };
    const onReschedule = (slot: InstallationSlot) => {
        move.mutate(slot, {
            onSuccess: () => {
                setRescheduling(false);
                setSelected(undefined);
            },
            onError: refreshAfterConflict,
        });
    };
    const onCancel = () => {
        cancel.mutate(undefined, { onSettled: () => setConfirmingCancel(false) });
    };
    const startReschedule = () => {
        move.reset();
        search.reset();
        setSelected(undefined);
        setRescheduling(true);
    };

    return (
        <InstallationStepView
            appointment={appointment.data}
            unavailable={appointment.isError}
            area={area}
            onAreaChange={setArea}
            slots={search.data}
            searching={search.isPending}
            searchError={search.isError ? saveErrorMessage(search.error, 'The free slots could not be loaded. Try again.') : undefined}
            onSearch={onSearch}
            selected={selected}
            onSelect={setSelected}
            booking={book.isPending}
            bookError={book.isError ? saveErrorMessage(book.error, 'The slot could not be booked. Try again.') : undefined}
            onBook={onBook}
            change={{
                rescheduling,
                onStartReschedule: startReschedule,
                onStopReschedule: () => setRescheduling(false),
                moving: move.isPending,
                moveError: move.isError ? saveErrorMessage(move.error, 'The appointment could not be moved. Try again.') : undefined,
                onReschedule,
                confirmingCancel,
                onAskCancel: () => {
                    cancel.reset();
                    setConfirmingCancel(true);
                },
                onKeepAppointment: () => setConfirmingCancel(false),
                cancelling: cancel.isPending,
                cancelError: cancel.isError ? saveErrorMessage(cancel.error, 'The appointment could not be cancelled. Try again.') : undefined,
                onCancel,
            }}
        />
    );
}
