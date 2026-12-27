import { describe, it, expect } from 'vitest'
import { addFailureMessage, isCartAddFailed, CART_ADD_FAILED_EVENT } from './addFailure'

describe('isCartAddFailed', () => {
    it('matches only the cart add-failed event', () => {
        expect(isCartAddFailed({ eventType: CART_ADD_FAILED_EVENT })).toBe(true)
        expect(isCartAddFailed({ sagaId: 's1', status: 'PROCESSING' })).toBe(false)
        expect(isCartAddFailed({ eventType: 'evt.other' })).toBe(false)
    })
})

describe('addFailureMessage', () => {
    it.each([
        ['PRICE_NOT_SYNCED', /price is not available yet/],
        ['QUALIFICATION_SESSION_EXPIRED', /availability check has expired/],
        ['QUALIFICATION_UNAVAILABLE', /could not be read/],
        ['OFFERING_NOT_QUALIFIED', /not part of your availability check/],
        ['OFFERING_NOT_ELIGIBLE', /not available at your address/],
    ])('says why for %s', (reason, text) => {
        const msg = addFailureMessage({ eventType: CART_ADD_FAILED_EVENT, reason })
        expect(msg).toMatch(/^The item was not added to your cart: /)
        expect(msg).toMatch(text)
    })

    it('falls back to the event message for a reason it does not know', () => {
        expect(addFailureMessage({ eventType: CART_ADD_FAILED_EVENT, reason: 'NEW', message: 'Something broke.' }))
            .toBe('The item was not added to your cart. Something broke.')
    })

    // The configurator's reasons have no UI copy of their own: the cart's message (the violation
    // texts) is what the user reads.
    it('shows the configurator violation text for CONFIGURATION_INVALID', () => {
        expect(addFailureMessage({
            eventType: CART_ADD_FAILED_EVENT,
            reason: 'CONFIGURATION_INVALID',
            message: 'Wifi 6 Router requires an Internet offering.',
        })).toBe('The item was not added to your cart. Wifi 6 Router requires an Internet offering.')
    })

    it('shows the cart message for CONFIGURATOR_UNAVAILABLE', () => {
        expect(addFailureMessage({
            eventType: CART_ADD_FAILED_EVENT,
            reason: 'CONFIGURATOR_UNAVAILABLE',
            message: 'The compatibility check is not available right now. Please try again in a moment.',
        })).toBe('The item was not added to your cart. The compatibility check is not available right now. Please try again in a moment.')
    })

    it('falls back to a generic hint with no reason and no message', () => {
        expect(addFailureMessage({ eventType: CART_ADD_FAILED_EVENT }))
            .toBe('The item was not added to your cart. Please try again.')
    })
})
