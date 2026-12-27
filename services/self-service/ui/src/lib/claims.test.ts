// @vitest-environment node
/// <reference types="node" />
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { describe, it, expect } from 'vitest'
import { claimString, claimInitial, claimImageUrl, safeHref, MAX_ATTACHMENT_URL_LENGTH } from './claims'

describe('claimString', () => {
    it('returns trimmed non-empty strings', () => {
        expect(claimString('  Ann ')).toBe('Ann')
    })
    it.each([12345, {}, null, undefined, '', '   ', ['a']])('returns undefined for %j', (v) => {
        expect(claimString(v)).toBeUndefined()
    })
})

describe('claimInitial', () => {
    it('prefers the name', () => expect(claimInitial('zed', 'a@b.c')).toBe('Z'))
    it('falls back to the email', () => expect(claimInitial(12345, 'a@b.c')).toBe('A'))
    it('falls back to U', () => expect(claimInitial({}, 7)).toBe('U'))
})

describe('claimImageUrl', () => {
    it.each([
        'https://example.com/a.png',
        '  https://example.com/a.png ',
        'http://localhost:3000/a.png',
        'http://127.0.0.1/a.png',
        'http://[::1]:8080/a.png',
    ])('accepts %j', (v) => expect(claimImageUrl(v)).toBe(v.trim()))
    it.each([
        'javascript:alert(1)',
        'JaVaScRiPt:alert(1)',
        'data:image/png;base64,AAAA',
        'vbscript:msgbox(1)',
        'http://example.com/a.png',
        'ftp://example.com/a.png',
        '/relative/a.png',
        '//example.com/a.png',
        'not a url',
        'https://',
        '',
        42,
        null,
        undefined,
        {},
    ])('rejects %j', (v) => expect(claimImageUrl(v)).toBeUndefined())
})

interface UrlCase {
    name: string;
    input?: string;
    prefix?: string;
    pad?: string;
    totalLength?: number;
    valid: boolean;
}

// The table is shared with party-management and product-catalog-management.
const fixture = JSON.parse(
    readFileSync(fileURLToPath(new URL('../../../../../testdata/attachment-url/cases.json', import.meta.url)), 'utf-8')
) as { maxLength: number; cases: UrlCase[] };

function caseValue(c: UrlCase): string {
    if (c.pad === undefined) return c.input ?? '';
    const prefix = c.prefix ?? '';
    return prefix + c.pad.repeat((c.totalLength ?? 0) - Array.from(prefix).length);
}

describe('safeHref', () => {
    it('uses the same maximum length as the services', () => {
        expect(MAX_ATTACHMENT_URL_LENGTH).toBe(fixture.maxLength);
    })
    it.each(fixture.cases)('shared case: $name', (c) => {
        const value = caseValue(c);
        // An empty url is valid for the services (no link); there is nothing to link to.
        expect(safeHref(value)).toBe(c.valid && value !== '' ? value : undefined);
    })
    it.each([42, null, undefined, {}, ['https://example.com']])('rejects the non-string %j', (v) => {
        expect(safeHref(v)).toBeUndefined()
    })
    it('rejects a url the parser refuses although the pattern matches', () => {
        expect(safeHref('https://[::1')).toBeUndefined()
        expect(safeHref('https://:80/x')).toBeUndefined()
    })
})
