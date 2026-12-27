import { useState } from 'react';
import './ordering.css';
import { Button } from '../../components/button/Button';
import { FormField } from '../../components/form/FormField';
import { saveErrorMessage } from '../../lib/saveError';
import {
    useBookInstallation,
    useInstallationAppointment,
    useInstallationSlots,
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
    if (p.appointment) {
        return (
            <section className="card installation" aria-labelledby="installation-title" data-testid="installation-booked">
                <h2 className="section-title" id="installation-title">Installation booked</h2>
                <p>
                    A technician visits you on <strong>{formatSlot(p.appointment)}</strong>.
                </p>
                <p className="field-hint">Status: {p.appointment.status}</p>
            </section>
        );
    }
    const days = p.slots ? groupSlotsByDay(p.slots) : [];
    return (
        <section className="card installation" aria-labelledby="installation-title" data-testid="installation-step">
            <h2 className="section-title" id="installation-title">Schedule your installation</h2>
            <p className="field-hint">
                Optional: pick a time for the technician now, or skip this step. Times are in UTC.
            </p>
            <form
                className="form installation__search"
                onSubmit={(e) => {
                    e.preventDefault();
                    p.onSearch();
                }}
            >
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
            {p.bookError && (
                <p className="alert alert-danger" role="alert">{p.bookError}</p>
            )}
            {days.length > 0 && (
                <Button variant="primary" disabled={!p.selected} loading={p.booking} onClick={() => p.onBook(p.selected as InstallationSlot)}>
                    Book selected slot
                </Button>
            )}
        </section>
    );
}

/** The installation step of the order confirmation page, wired to the BFF. */
export default function InstallationStep({ orderId }: { orderId: string }) {
    const appointment = useInstallationAppointment(orderId);
    const search = useInstallationSlots(orderId);
    const book = useBookInstallation(orderId);
    const [area, setArea] = useState<InstallationArea>({ city: '', postcode: '' });
    const [selected, setSelected] = useState<InstallationSlot>();

    const onSearch = () => {
        setSelected(undefined);
        book.reset();
        search.mutate(area);
    };
    const onBook = (slot: InstallationSlot) => {
        book.mutate(
            { slot, area },
            {
                // The slot was taken (or no longer offered): the chosen one is gone, show what is free now.
                onError: () => {
                    setSelected(undefined);
                    search.mutate(area);
                },
            },
        );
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
        />
    );
}
