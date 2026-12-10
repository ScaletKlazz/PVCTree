import { afterEach, describe, expect, it, vi } from 'vitest';
import { uuid, sha256Hex } from './rand.js';

// Over plain HTTP on a non-localhost origin the browser is not a secure context:
// crypto.randomUUID and crypto.subtle are undefined there; getRandomValues still exists.
function insecure() {
    vi.stubGlobal('crypto', { getRandomValues: (a) => globalThis.__realCrypto.getRandomValues(a) });
}
globalThis.__realCrypto = globalThis.crypto;
afterEach(() => vi.unstubAllGlobals());

const ref = async (bytes) => [...new Uint8Array(await globalThis.__realCrypto.subtle.digest('SHA-256', bytes))].map((x) => x.toString(16).padStart(2, '0')).join('');
const bytes = (n) => new Uint8Array(n).map((_, i) => (i * 31 + 7) % 256);

describe('uuid', () => {
    it('works without crypto.randomUUID and is a v4 UUID', () => {
        insecure();
        const a = uuid();
        const b = uuid();
        expect(a).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);
        expect(a).not.toBe(b);
    });
});

describe('sha256Hex', () => {
    it('matches WebCrypto when crypto.subtle is missing (block boundaries and a 4 MiB part)', async () => {
        const cases = [0, 1, 3, 55, 56, 63, 64, 65, 119, 120, 1000, 4 * 1024 * 1024 + 13];
        const want = await Promise.all(cases.map((n) => ref(bytes(n))));
        insecure();
        for (const [i, n] of cases.entries()) {
            expect(await sha256Hex(new Blob([bytes(n)])), 'n=' + n).toBe(want[i]);
        }
    });
    it('known vector', async () => {
        insecure();
        expect(await sha256Hex(new Blob(['abc']))).toBe('ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad');
    });
    it('uses WebCrypto when available', async () => {
        expect(await sha256Hex(new Blob(['abc']))).toBe('ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad');
    });
});
