import { describe, it, expect } from 'vitest'
import { readFileSync } from 'node:fs'
import { join } from 'node:path'
import { getPartyDisplayName, isIndividual, isOrganization, PARTY_STATUSES, type PartyUnion, type NewAttachment } from './types'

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

describe('getPartyDisplayName fallbacks', () => {
    it.each([
        ['empty individual names', { id: '7', '@type': 'Individual', givenName: '', familyName: '' }],
        ['missing individual names', { id: '7', '@type': 'Individual' }],
        ['empty trading name', { id: '7', '@type': 'Organization', tradingName: '' }],
        ['missing trading name', { id: '7', '@type': 'Organization' }],
    ])('falls back to the id for %s', (_l, p) => {
        expect(getPartyDisplayName(p as unknown as PartyUnion)).toBe('party 7')
    })
    it('never prints undefined for a partial individual name', () => {
        expect(getPartyDisplayName({ id: '7', '@type': 'Individual', givenName: 'Ann' } as unknown as PartyUnion)).toBe('Ann')
        expect(getPartyDisplayName({ id: '7', '@type': 'Individual', familyName: ' Lee ' } as unknown as PartyUnion)).toBe('Lee')
    })
})

describe('NewAttachment', () => {
    it('requires a url: leaving it out does not compile', () => {
        const ok: NewAttachment = { name: 'n', mimeType: 'text/plain', attachmentType: 'Doc', url: 'https://example.com/a' }
        // @ts-expect-error a new attachment without a url is a compile error
        const missing: NewAttachment = { name: 'n', mimeType: 'text/plain', attachmentType: 'Doc' }
        expect(ok.url).toBe('https://example.com/a')
        expect(missing.name).toBe('n')
    })
})

describe('PARTY_STATUSES', () => {
    it('lists exactly the statuses party-management accepts and never Inactive', () => {
        expect([...PARTY_STATUSES].sort()).toEqual(
            ['Active', 'Closed', 'Deceased', 'Deleted', 'DeletionPending', 'Initialized', 'Validated'],
        )
        expect(PARTY_STATUSES).not.toContain('Inactive')
    })
})

describe('PARTY_STATUSES contract', () => {
    it('matches testdata/party-status/statuses.json, which party-management also tests', () => {
        const contract = JSON.parse(
            readFileSync(join(process.cwd(), '../../../testdata/party-status/statuses.json'), 'utf-8'),
        ) as { statuses: { status: string }[] }
        expect([...PARTY_STATUSES].sort()).toEqual(contract.statuses.map((s) => s.status).sort())
    })
})
