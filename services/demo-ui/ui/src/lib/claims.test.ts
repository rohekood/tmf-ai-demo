import { describe, it, expect } from 'vitest'
import { claimString, claimInitial, claimImageUrl, safeHref } from './claims'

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

describe('safeHref', () => {
    it.each([
        'https://example.com/a.pdf',
        '  http://example.com/a.pdf ',
        'http://localhost:3000/a.pdf',
    ])('accepts %j', (v) => expect(safeHref(v)).toBe(v.trim()))
    it.each([
        'javascript:alert(1)',
        'JaVaScRiPt:alert(1)',
        'java\nscript:alert(1)',
        'data:text/html,<script>alert(1)</script>',
        'vbscript:msgbox(1)',
        'mailto:a@b.c',
        'ftp://example.com/a.pdf',
        '/relative/a.pdf',
        '//example.com/a.pdf',
        'not a url',
        'https://',
        '',
        42,
        null,
        undefined,
        {},
    ])('rejects %j', (v) => expect(safeHref(v)).toBeUndefined())
})
