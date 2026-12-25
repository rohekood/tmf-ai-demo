// Minimal realistic API fixtures, keyed by URL, so every page renders its own content rather
// than falling into the route error boundary. Lists return one item, details a complete-enough
// object, anything unknown an empty list (list pages) or object.
const validFor = { startDateTime: '2025-01-01T00:00:00Z' }
const common = { id: '1', name: 'Fixture', description: 'Fixture description', lifecycleStatus: 'Active', validFor, lastUpdate: '2025-01-01T00:00:00Z' }
const party = {
    id: '1', '@type': 'Individual', givenName: 'Jane', familyName: 'Doe', status: 'Active',
    contactMediums: [{ id: 'cm1', mediumType: 'email', value: 'jane@example.com', preferred: true }],
    identifications: [], relatedParties: [],
}
const customer = {
    id: '1', name: 'Jane Doe', status: 'active', partyId: 'party-0001', partyName: 'Jane Doe',
    accounts: [], creditProfiles: [], customerInteractions: [], marketSegments: [],
    paymentMethods: [], privacyConsents: [], relatedParties: [],
}
const offering = {
    ...common, isBundle: false, isSellable: true, categories: [], attachments: [],
    productOfferingPrice: [], productSpecification: { id: '1', name: 'Fixture' },
}
const spec = { ...common, productNumber: 'P-1', isBundle: false, characteristics: [] }
const category = { ...common, isRoot: true }
const byUrl: Array<[RegExp, unknown]> = [
    [/^\/api\/me\/orders\/[^/?]+\/appointment/, { appointment: null }],
    [/^\/api\/parties\/[^/?]+/, party],
    [/^\/api\/parties/, [party]],
    [/^\/api\/customers\/[^/?]+/, customer],
    [/^\/api\/customers/, [customer]],
    [/^\/api\/catalogs\/[^/?]+/, common],
    [/^\/api\/catalogs/, [common]],
    [/^\/api\/categories\/[^/?]+/, category],
    [/^\/api\/categories/, [category]],
    [/^\/api\/specifications\/[^/?]+/, spec],
    [/^\/api\/specifications/, [spec]],
    [/^\/api\/offerings\/[^/?]+/, offering],
    [/^\/api\/offerings/, [offering]],
]

/** Response body for an API GET: the fixture for a known URL, otherwise an empty list. */
export const apiFixture = (url: string): unknown => byUrl.find(([re]) => re.test(url))?.[1] ?? []
