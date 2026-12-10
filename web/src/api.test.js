import { afterEach, describe, expect, it, vi } from 'vitest';
import { download, token, ApiError, mkdir, rename, uploads } from './api.js';

const store = new Map();
globalThis.sessionStorage = { getItem: (k) => store.get(k) ?? null, setItem: (k, v) => store.set(k, v), removeItem: (k) => store.delete(k) };

afterEach(() => vi.restoreAllMocks());

describe('download', () => {
    it('asks the gateway for a signed URL and lets the browser stream it (no in-memory blob)', async () => {
        token.set('tok');
        const fetchMock = vi.fn().mockResolvedValue({ ok: true, status: 200, json: async () => ({ url: '/api/v1/pvc-files/dl?t=abc', expiresAt: 'x' }) });
        vi.stubGlobal('fetch', fetchMock);
        const click = vi.fn();
        vi.stubGlobal('document', { createElement: () => ({ click, set href(v) { this._h = v; }, get href() { return this._h; } }) });
        await download('uid-1', '/a/b.bin', 'b.bin');
        const [url, init] = fetchMock.mock.calls[0];
        expect(url).toBe('/api/v1/pvc-files/uid-1/download-url');
        expect(init.method).toBe('POST');
        expect(init.headers.Authorization).toBe('Bearer tok');
        expect(JSON.parse(init.body)).toEqual({ path: '/a/b.bin' });
        expect(click).toHaveBeenCalledOnce();
    });

    it('surfaces gateway errors', async () => {
        vi.stubGlobal('fetch', vi.fn().mockResolvedValue({ ok: false, status: 503, json: async () => ({ code: 'quarantined', message: 'x' }) }));
        await expect(download('uid-1', '/a', 'a')).rejects.toMatchObject({ status: 503, code: 'quarantined' });
        expect(ApiError).toBeTruthy();
    });
});

describe('write requests', () => {
    it('send the caller-provided idempotency key', async () => {
        token.set('tok');
        const f = vi.fn().mockResolvedValue({ ok: true, status: 200, json: async () => ({}) });
        vi.stubGlobal('fetch', f);
        await mkdir('u', '/a', 'key-1');
        await rename('u', '/a', '/b', 'key-2');
        expect(f.mock.calls[0][1].headers['Idempotency-Key']).toBe('key-1');
        expect(f.mock.calls[1][1].headers['Idempotency-Key']).toBe('key-2');
    });

    it('a network failure becomes status 0 / network', async () => {
        vi.stubGlobal('fetch', vi.fn().mockRejectedValue(new TypeError('Failed to fetch')));
        await expect(mkdir('u', '/a', 'k')).rejects.toMatchObject({ status: 0, code: 'network' });
    });

    it('time out with client_timeout and abort the request', async () => {
        vi.useFakeTimers();
        let signal;
        vi.stubGlobal('fetch', vi.fn((url, init) => {
            signal = init.signal;
            return new Promise((_, rej) => init.signal.addEventListener('abort', () => rej(new DOMException('aborted', 'AbortError'))));
        }));
        const p = mkdir('u', '/a', 'k', { timeoutMs: 1000 });
        const check = expect(p).rejects.toMatchObject({ status: 0, code: 'client_timeout' });
        await vi.advanceTimersByTimeAsync(1001);
        await check;
        expect(signal.aborted).toBe(true);
        vi.useRealTimers();
    });
});

// Minimal XMLHttpRequest stand-in: records the request and lets the test drive upload progress.
class FakeXHR {
    static last;
    constructor() { this.upload = {}; this.headers = {}; FakeXHR.last = this; }
    open(method, url) { this.method = method; this.url = url; }
    setRequestHeader(k, v) { this.headers[k] = v; }
    send(body) { this.body = body; }
    abort() { this.onabort?.(); }
    respond(status, text = '') { this.status = status; this.responseText = text; this.onload?.(); }
}

describe('uploads.putPart', () => {
    it('reports upload progress while sending and resolves on 2xx', async () => {
        vi.stubGlobal('XMLHttpRequest', FakeXHR);
        token.set('tok');
        const got = [];
        const p = uploads.putPart('u', 'id1', 3, new Blob(['abcdef']), 'sha', undefined, (n) => got.push(n));
        const x = FakeXHR.last;
        expect(x.method).toBe('PUT');
        expect(x.url).toBe('/api/v1/pvc-files/u/uploads/id1/parts/3');
        expect(x.headers['X-Content-SHA256']).toBe('sha');
        expect(x.headers.Authorization).toBe('Bearer tok');
        x.upload.onprogress({ lengthComputable: true, loaded: 2 });
        x.upload.onprogress({ lengthComputable: true, loaded: 5 });
        x.respond(204);
        await p;
        expect(got).toEqual([2, 5]);
    });

    it('maps error bodies, network errors and aborts like fetch-based calls', async () => {
        vi.stubGlobal('XMLHttpRequest', FakeXHR);
        const p1 = uploads.putPart('u', 'id', 0, new Blob(['x']), 's');
        FakeXHR.last.respond(503, JSON.stringify({ code: 'route_changed', message: 'switching' }));
        await expect(p1).rejects.toMatchObject({ status: 503, code: 'route_changed' });

        const p2 = uploads.putPart('u', 'id', 0, new Blob(['x']), 's');
        FakeXHR.last.onerror();
        await expect(p2).rejects.toMatchObject({ status: 0, code: 'network' });

        const ctl = new AbortController();
        const p3 = uploads.putPart('u', 'id', 0, new Blob(['x']), 's', ctl.signal);
        ctl.abort();
        await expect(p3).rejects.toMatchObject({ name: 'AbortError' });
    });

    it('401 triggers the unauthorized handler', async () => {
        vi.stubGlobal('XMLHttpRequest', FakeXHR);
        const { onUnauthorized } = await import('./api.js');
        const h = vi.fn();
        onUnauthorized.handler = h;
        const p = uploads.putPart('u', 'id', 0, new Blob(['x']), 's');
        FakeXHR.last.respond(401, JSON.stringify({ code: 'unauthorized' }));
        await expect(p).rejects.toMatchObject({ status: 401 });
        expect(h).toHaveBeenCalled();
    });
});
