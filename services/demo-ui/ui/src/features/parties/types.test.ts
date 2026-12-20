import { describe, it, expect } from 'vitest'
import { getPartyDisplayName, isIndividual, isOrganization, type PartyUnion } from './types'

const person = { id: '1', '@type': 'Individual', givenName: 'Ann', familyName: 'Lee' } as PartyUnion
const org = { id: '2', '@type': 'Organization', tradingName: 'Acme' } as PartyUnion

describe('party type helpers', () => {
    it('getPartyDisplayName joins individual names and uses the trading name for organizations', () => {
        expect(getPartyDisplayName(person)).toBe('Ann Lee')
        expect(getPartyDisplayName(org)).toBe('Acme')
    })
    it('type guards discriminate on @type', () => {
        expect(isIndividual(person)).toBe(true)
        expect(isIndividual(org)).toBe(false)
        expect(isOrganization(org)).toBe(true)
        expect(isOrganization(person)).toBe(false)
    })
})
