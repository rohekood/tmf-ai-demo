import { describe, it, expect, beforeEach } from 'vitest';
import { getQualifiedService, saveQualifiedService } from './storage';

const addr = { street: 'Main St', number: '10', city: 'Tallinn', zip: '10001' };

describe('qualified service snapshot', () => {
    beforeEach(() => sessionStorage.clear());

    it('is undefined for a cart with nothing saved', () => {
        expect(getQualifiedService('c-none')).toBeUndefined();
    });

    it('round-trips per cart', () => {
        saveQualifiedService('c1', addr, 'Fibre 500');
        expect(getQualifiedService('c1')).toEqual({ address: addr, services: ['Fibre 500'] });
        expect(getQualifiedService('c2')).toBeUndefined();
    });

    it('appends services for the same address without duplicates', () => {
        saveQualifiedService('c3', addr, 'Fibre 500');
        saveQualifiedService('c3', addr, 'Static IP');
        saveQualifiedService('c3', addr, 'Static IP');
        expect(getQualifiedService('c3')?.services).toEqual(['Fibre 500', 'Static IP']);
    });

    it('starts over when the address differs', () => {
        saveQualifiedService('c4', addr, 'Fibre 500');
        const other = { ...addr, number: '11' };
        saveQualifiedService('c4', other, 'Fibre 1000');
        expect(getQualifiedService('c4')).toEqual({ address: other, services: ['Fibre 1000'] });
    });

    it.each([
        ['not json', '{oops'],
        ['null', 'null'],
        ['no address', '{"services":["a"]}'],
        ['bad address field', '{"address":{"street":1,"number":"1","city":"c","zip":"z"},"services":[]}'],
        ['bad number', '{"address":{"street":"s","number":1,"city":"c","zip":"z"},"services":[]}'],
        ['bad city', '{"address":{"street":"s","number":"1","city":1,"zip":"z"},"services":[]}'],
        ['bad zip', '{"address":{"street":"s","number":"1","city":"c","zip":1},"services":[]}'],
        ['services not array', '{"address":{"street":"s","number":"1","city":"c","zip":"z"},"services":"x"}'],
        ['services not strings', '{"address":{"street":"s","number":"1","city":"c","zip":"z"},"services":[1]}'],
    ])('ignores malformed data (%s)', (_n, raw) => {
        sessionStorage.setItem('qualifiedService:bad', raw);
        expect(getQualifiedService('bad')).toBeUndefined();
    });
});
