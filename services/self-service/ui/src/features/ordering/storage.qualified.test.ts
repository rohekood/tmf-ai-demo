import { describe, it, expect, beforeEach, vi } from 'vitest';
import { breakSessionStorage } from '../../test/brokenSessionStorage';
import { ambiguousServices, clearAllQualifiedServices, getQualifiedRaw, subscribeQualified, getQualifiedLines, qualifiedGroups, removeQualifiedService, saveQualifiedService } from './storage';

const addr = { street: 'Main St', number: '10', city: 'Tallinn', zip: '10001' };

describe('qualified service snapshot', () => {
    beforeEach(() => {
        clearAllQualifiedServices();
        sessionStorage.clear();
    });

    it('is empty for a cart with nothing saved', () => {
        expect(getQualifiedLines('c-none')).toEqual({});
        expect(qualifiedGroups('c-none', [{ offeringId: 'o1' }])).toEqual([]);
    });

    it('round-trips per cart and offering', () => {
        saveQualifiedService('c1', addr, 'o1', 'Fibre 500');
        expect(getQualifiedLines('c1')).toEqual({ o1: { address: addr, service: 'Fibre 500' } });
        expect(getQualifiedLines('c2')).toEqual({});
    });

    it('merges a second offering at a different address instead of overwriting', () => {
        const other = { ...addr, number: '11' };
        saveQualifiedService('c4', addr, 'o1', 'Fibre 500');
        saveQualifiedService('c4', other, 'o2', 'Fibre 1000');
        expect(qualifiedGroups('c4', [{ offeringId: 'o1' }, { offeringId: 'o2' }])).toEqual([
            { address: addr, services: ['Fibre 500'] },
            { address: other, services: ['Fibre 1000'] },
        ]);
    });

    it('groups services of the same address and ignores duplicates', () => {
        saveQualifiedService('c3', addr, 'o1', 'Fibre 500');
        saveQualifiedService('c3', addr, 'o2', 'Static IP');
        saveQualifiedService('c3', addr, 'o3', 'Static IP');
        expect(qualifiedGroups('c3', [{ offeringId: 'o1' }, { offeringId: 'o2' }, { offeringId: 'o3' }])).toEqual([
            { address: addr, services: ['Fibre 500', 'Static IP'] },
        ]);
    });

    it('only derives groups from lines still in the cart, and skips lines without data', () => {
        saveQualifiedService('c5', addr, 'o1', 'Fibre 500');
        saveQualifiedService('c5', { ...addr, number: '11' }, 'o2', 'Fibre 1000');
        expect(qualifiedGroups('c5', [{ offeringId: 'o2' }, { offeringId: 'addon' }])).toEqual([
            { address: { ...addr, number: '11' }, services: ['Fibre 1000'] },
        ]);
        expect(qualifiedGroups('c5', [])).toEqual([]);
    });

    it('marks the same offering added for two addresses ambiguous and hides it', () => {
        saveQualifiedService('c6', addr, 'o1', 'Fibre 500');
        saveQualifiedService('c6', { ...addr, number: '11' }, 'o1', 'Fibre 500');
        expect(getQualifiedLines('c6').o1.ambiguous).toBe(true);
        expect(qualifiedGroups('c6', [{ offeringId: 'o1' }])).toEqual([]);
        // stays ambiguous, and re-adding at the same address as before does not clear it
        saveQualifiedService('c6', addr, 'o1', 'Fibre 500');
        expect(getQualifiedLines('c6').o1.ambiguous).toBe(true);
    });

    it('re-adding the same offering at the same address is not ambiguous', () => {
        saveQualifiedService('c7', addr, 'o1', 'Fibre 500');
        saveQualifiedService('c7', addr, 'o1', 'Fibre 500');
        expect(getQualifiedLines('c7').o1.ambiguous).toBeUndefined();
    });

    it('removeQualifiedService forgets one cart only', () => {
        saveQualifiedService('c8', addr, 'o1', 'Fibre 500');
        saveQualifiedService('c9', addr, 'o1', 'Fibre 500');
        removeQualifiedService('c8');
        expect(getQualifiedLines('c8')).toEqual({});
        expect(sessionStorage.getItem('qualifiedService:c8')).toBeNull();
        expect(getQualifiedLines('c9')).not.toEqual({});
    });

    it('clearAllQualifiedServices forgets every cart but leaves other keys, even when the cart id is reused', () => {
        saveQualifiedService('c10', addr, 'o1', 'Fibre 500');
        saveQualifiedService('c11', addr, 'o1', 'Fibre 500');
        sessionStorage.setItem('other', 'keep');
        clearAllQualifiedServices();
        expect(getQualifiedLines('c10')).toEqual({});
        expect(getQualifiedLines('c11')).toEqual({});
        expect(sessionStorage.getItem('other')).toBe('keep');
        expect(sessionStorage.length).toBe(1);
    });

    it('clearAllQualifiedServices also removes records this page load never touched (e.g. kept from before a reload)', () => {
        sessionStorage.setItem('qualifiedService:old-cart', JSON.stringify({ lines: {} }));
        clearAllQualifiedServices();
        expect(sessionStorage.getItem('qualifiedService:old-cart')).toBeNull();
    });

    it('clearAllQualifiedServices survives an unusable sessionStorage', () => {
        saveQualifiedService('c12', addr, 'o1', 'Fibre 500');
        const spy = vi.spyOn(Storage.prototype, 'key').mockImplementation(() => { throw new Error('denied'); });
        try {
            expect(() => clearAllQualifiedServices()).not.toThrow();
        } finally {
            spy.mockRestore();
        }
    });

    const A = '{"street":"s","number":"1","city":"c","zip":"z"}';
    it.each([
        ['not json', '{oops'],
        ['null', 'null'],
        ['no lines', '{}'],
        ['null line', '{"lines":{"o":null}}'],
        ['line without address', '{"lines":{"o":{"service":"a"}}}'],
        ['null address', '{"lines":{"o":{"address":null,"service":"a"}}}'],
        ['bad street', '{"lines":{"o":{"address":{"street":1,"number":"1","city":"c","zip":"z"},"service":"a"}}}'],
        ['bad number', '{"lines":{"o":{"address":{"street":"s","number":1,"city":"c","zip":"z"},"service":"a"}}}'],
        ['bad city', '{"lines":{"o":{"address":{"street":"s","number":"1","city":1,"zip":"z"},"service":"a"}}}'],
        ['bad zip', '{"lines":{"o":{"address":{"street":"s","number":"1","city":"c","zip":1},"service":"a"}}}'],
        ['service not a string', `{"lines":{"o":{"address":${A},"service":1}}}`],
        ['old per-cart shape', `{"address":${A},"services":["a"]}`],
    ])('ignores malformed data (%s)', (_n, raw) => {
        sessionStorage.setItem('qualifiedService:bad', raw);
        expect(getQualifiedLines('bad')).toEqual({});
    });

    it('keeps the valid lines when another line is malformed', () => {
        sessionStorage.setItem('qualifiedService:mix', `{"lines":{"bad":{"service":"x"},"ok":{"address":${A},"service":"a"}}}`);
        expect(Object.keys(getQualifiedLines('mix'))).toEqual(['ok']);
    });

    describe('cache entries', () => {
        const lines = JSON.stringify({ lines: { o1: { address: addr, service: 'Elsewhere' } } });
        // A failed remove leaves the cached item memory-only (it then ignores storage). Dropping the entry on
        // remove/clear means the next read sees the real storage again, which proves the entry is gone.
        const failRemoveThen = (act: () => void) => {
            // jsdom's Storage cannot be spied on: swap the property for a view whose removeItem throws.
            const real = window.sessionStorage;
            const original = Object.getOwnPropertyDescriptor(window, 'sessionStorage')!;
            Object.defineProperty(window, 'sessionStorage', {
                configurable: true,
                get: () => ({
                    getItem: (k: string) => real.getItem(k),
                    setItem: (k: string, v: string) => real.setItem(k, v),
                    removeItem: () => { throw new DOMException('denied', 'SecurityError'); },
                    key: (i: number) => real.key(i),
                    get length() { return real.length; },
                }),
            });
            try { act(); } finally { Object.defineProperty(window, 'sessionStorage', original); }
        };

        it('removeQualifiedService drops the cart entry', () => {
            saveQualifiedService('m1', addr, 'o1', 'Fibre 500');
            failRemoveThen(() => removeQualifiedService('m1'));
            sessionStorage.setItem('qualifiedService:m1', lines);
            expect(getQualifiedLines('m1').o1?.service).toBe('Elsewhere');
        });

        it('clearAllQualifiedServices drops every entry', () => {
            saveQualifiedService('m2', addr, 'o1', 'Fibre 500');
            failRemoveThen(() => clearAllQualifiedServices());
            sessionStorage.setItem('qualifiedService:m2', lines);
            expect(getQualifiedLines('m2').o1?.service).toBe('Elsewhere');
        });

        it('reading a cart never creates an entry', () => {
            sessionStorage.setItem('qualifiedService:m3', lines);
            expect(getQualifiedRaw('m3')).toBe(lines);
            // not cached: a later change in storage is seen even if a failed write would pin a cached item
            sessionStorage.removeItem('qualifiedService:m3');
            expect(getQualifiedRaw('m3')).toBeNull();
        });

        it('getQualifiedRaw is null when sessionStorage is unusable and nothing is cached', () => {
            const restore = breakSessionStorage('access');
            try { expect(getQualifiedRaw('m4')).toBeNull(); } finally { restore(); }
        });
    });

    describe('change notifications', () => {
        it('notifies on save, remove and clear, and not after unsubscribe', () => {
            const fn = vi.fn();
            const off = subscribeQualified(fn);
            saveQualifiedService('n1', addr, 'o1', 'Fibre 500');
            removeQualifiedService('n1');
            clearAllQualifiedServices();
            expect(fn).toHaveBeenCalledTimes(3);
            off();
            saveQualifiedService('n1', addr, 'o1', 'Fibre 500');
            expect(fn).toHaveBeenCalledTimes(3);
        });

        it('notifies on storage events for its keys or a full clear, not for other keys, and stops after unsubscribe', () => {
            const fn = vi.fn();
            const off = subscribeQualified(fn);
            window.dispatchEvent(new StorageEvent('storage', { key: 'qualifiedService:x' }));
            window.dispatchEvent(new StorageEvent('storage', { key: null }));
            window.dispatchEvent(new StorageEvent('storage', { key: 'cartId' }));
            expect(fn).toHaveBeenCalledTimes(2);
            off();
            window.dispatchEvent(new StorageEvent('storage', { key: null }));
            expect(fn).toHaveBeenCalledTimes(2);
        });
    });

    it('ambiguousServices lists the services of current cart lines that are ambiguous, once each', () => {
        saveQualifiedService('a1', addr, 'o1', 'Fibre 500');
        saveQualifiedService('a1', { ...addr, number: '11' }, 'o1', 'Fibre 500');
        saveQualifiedService('a1', addr, 'o2', 'Static IP');
        saveQualifiedService('a1', addr, 'o3', 'Fibre 500');
        saveQualifiedService('a1', { ...addr, number: '12' }, 'o3', 'Fibre 500');
        expect(ambiguousServices('a1', [{ offeringId: 'o1' }, { offeringId: 'o2' }, { offeringId: 'o3' }, { offeringId: 'gone' }])).toEqual(['Fibre 500']);
        expect(ambiguousServices('a1', [{ offeringId: 'o2' }])).toEqual([]);
    });
});
