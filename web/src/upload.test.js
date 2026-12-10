import { describe, expect, it, vi } from 'vitest';
import { planParts, UploadTask , DEFAULT_PART } from './upload.js';

const blobOf = (n) => new Blob([new Uint8Array(n).map((_, i) => i % 251)]);
const hex = async (b) => [...new Uint8Array(await crypto.subtle.digest('SHA-256', await b.arrayBuffer()))].map((x) => x.toString(16).padStart(2, '0')).join('');

function fakeApi({ existing = [], failPart } = {}) {
    const got = new Map();
    const calls = { put: [] };
    return {
        calls, got,
        create: vi.fn(async (_uid, { path, size, partSize }) => ({ uploadId: 'u1', path, size, partSize, parts: existing })),
        get: vi.fn(async () => ({ uploadId: 'u1', parts: [...existing, ...got.keys()] })),
        putPart: vi.fn(async (_uid, _id, n, blob, sha, signal) => {
            calls.put.push(n);
            if (signal?.aborted) throw new DOMException('aborted', 'AbortError');
            if (failPart?.(n)) throw Object.assign(new Error('boom'), { status: 500 });
            got.set(n, { size: blob.size, sha });
        }),
        complete: vi.fn(async () => ({ entry: { name: 'f' }, sha256: 'x' })),
        abort: vi.fn(async () => null),
    };
}

describe('planParts', () => {
    it('splits into fixed-size parts with a short tail', () => {
        expect(planParts(10, 4)).toEqual([{ n: 0, start: 0, end: 4 }, { n: 1, start: 4, end: 8 }, { n: 2, start: 8, end: 10 }]);
    });
    it('empty file still has one empty part', () => {
        expect(planParts(0, 4)).toEqual([{ n: 0, start: 0, end: 0 }]);
    });
    it('exact multiple has no empty tail', () => {
        expect(planParts(8, 4)).toHaveLength(2);
    });
});

describe('UploadTask', () => {
    it('uploads every part with its sha256 and completes', async () => {
        const api = fakeApi();
        const file = blobOf(10);
        const progress = [];
        const t = new UploadTask({ api, uid: 'p', path: '/a', file, partSize: 4, concurrency: 2, onProgress: (s) => progress.push(s.sent) });
        await t.start();
        expect(t.state).toBe('done');
        expect([...api.got.keys()].sort()).toEqual([0, 1, 2]);
        expect(api.got.get(2)).toEqual({ size: 2, sha: await hex(file.slice(8, 10)) });
        expect(api.complete).toHaveBeenCalledOnce();
        expect(progress.at(-1)).toBe(10);
    });

    it('resumes: skips parts the server already has', async () => {
        const api = fakeApi({ existing: [0, 2] });
        const t = new UploadTask({ api, uid: 'p', path: '/a', file: blobOf(10), partSize: 4 });
        await t.start();
        expect(api.calls.put).toEqual([1]);
        expect(t.state).toBe('done');
    });

    it('retries a failed part, then fails the task after the limit', async () => {
        let fails = 1;
        const api = fakeApi({ failPart: (n) => n === 1 && fails-- > 0 });
        const t = new UploadTask({ api, uid: 'p', path: '/a', file: blobOf(10), partSize: 4, retries: 2, backoff: () => 0 });
        await t.start();
        expect(t.state).toBe('done');

        const api2 = fakeApi({ failPart: (n) => n === 1 });
        const t2 = new UploadTask({ api: api2, uid: 'p', path: '/a', file: blobOf(10), partSize: 4, retries: 2, backoff: () => 0 });
        await t2.start();
        expect(t2.state).toBe('error');
        expect(api2.calls.put.filter((n) => n === 1)).toHaveLength(3);
        expect(api2.complete).not.toHaveBeenCalled();
        expect(api2.abort).not.toHaveBeenCalled(); // keep server parts so the user can resume
    });

    it('retries route switches (503 route_changed) and rate limits (429) without spending the error budget', async () => {
        let switches = 5;
        const api = fakeApi();
        const orig = api.putPart.getMockImplementation();
        api.putPart.mockImplementation(async (...a) => {
            if (a[2] === 1 && switches-- > 0) throw Object.assign(new Error('switch'), { status: switches % 2 ? 503 : 429, code: switches % 2 ? 'route_changed' : 'too_many_transfers' });
            return orig(...a);
        });
        const t = new UploadTask({ api, uid: 'p', path: '/a', file: blobOf(10), partSize: 4, retries: 1, concurrency: 1, backoff: () => 0 });
        await t.start();
        expect(t.state).toBe('done');
    });

    it('does not retry client errors (4xx)', async () => {
        const api = fakeApi();
        api.putPart.mockRejectedValue(Object.assign(new Error('mismatch'), { status: 400, code: 'checksum_mismatch' }));
        const t = new UploadTask({ api, uid: 'p', path: '/a', file: blobOf(10), partSize: 4, retries: 3, concurrency: 1, backoff: () => 0 });
        await t.start();
        expect(t.state).toBe('error');
        expect(api.putPart).toHaveBeenCalledTimes(1);
    });

    it('pause keeps parts; resume continues from server state', async () => {
        const api = fakeApi();
        let release;
        const gate = new Promise((r) => (release = r));
        const orig = api.putPart.getMockImplementation();
        api.putPart.mockImplementation(async (...a) => { if (a[2] === 1) await gate; return orig(...a); });
        const t = new UploadTask({ api, uid: 'p', path: '/a', file: blobOf(10), partSize: 4, concurrency: 1 });
        const run = t.start();
        await vi.waitFor(() => expect(api.putPart.mock.calls.map((c) => c[2])).toContain(1));
        t.pause();
        release();
        await run;
        expect(t.state).toBe('paused');
        expect(api.complete).not.toHaveBeenCalled();
        await t.start();
        expect(t.state).toBe('done');
        expect(api.create).toHaveBeenCalledOnce(); // resumed the same session
    });

    it('cancel aborts the server session', async () => {
        const api = fakeApi();
        const t = new UploadTask({ api, uid: 'p', path: '/a', file: blobOf(10), partSize: 4 });
        await t.start();
        const t2 = new UploadTask({ api, uid: 'p', path: '/b', file: blobOf(10), partSize: 4 });
        const run = t2.start();
        await t2.cancel();
        await run;
        expect(t2.state).toBe('cancelled');
        expect(api.abort).toHaveBeenCalledWith('p', 'u1');
    });
});

describe('part size', () => {
    it('defaults to 1 MiB, the gateway default', () => {
        expect(DEFAULT_PART).toBe(1024 * 1024);
    });
    it('a resumed upload follows the part size of its session, not the local default', async () => {
        const sent = [];
        const api = {
            create: vi.fn(),
            get: vi.fn(async () => ({ uploadId: 'u1', size: 10, partSize: 4, parts: [0] })),
            putPart: vi.fn(async (_u, _id, n, blob) => { sent.push([n, blob.size]); }),
            complete: vi.fn(async () => ({})),
        };
        const t = new UploadTask({ api, uid: 'p', path: '/a', file: blobOf(10), partSize: 3, concurrency: 1 });
        t.id = 'u1';
        await t.start();
        expect(t.state).toBe('done');
        expect(sent).toEqual([[1, 4], [2, 2]]);
    });
});

describe('in-flight progress', () => {
    it('reports bytes of a part while it is still being sent', async () => {
        const seen = [];
        const api = {
            create: vi.fn(async (_u, { size, partSize }) => ({ uploadId: 'u1', size, partSize, parts: [] })),
            putPart: vi.fn(async (_u, _id, _n, blob, _sha, _signal, onSent) => {
                onSent(3);
                onSent(7);
                onSent(blob.size);
            }),
            complete: vi.fn(async () => ({})),
        };
        const t = new UploadTask({ api, uid: 'p', path: '/a', file: blobOf(10), partSize: 10, concurrency: 1, onProgress: (s) => seen.push(s.sent) });
        await t.start();
        expect(t.state).toBe('done');
        expect(seen).toContain(3);
        expect(seen).toContain(7);
        expect(seen.at(-1)).toBe(10);
    });

    it('rolls back the partial bytes of a failed attempt so progress never counts them twice', async () => {
        const seen = [];
        let calls = 0;
        const api = {
            create: vi.fn(async (_u, { size, partSize }) => ({ uploadId: 'u1', size, partSize, parts: [] })),
            putPart: vi.fn(async (_u, _id, _n, blob, _sha, _signal, onSent) => {
                calls++;
                onSent(6);
                if (calls === 1) throw Object.assign(new Error('reset'), { status: 0, code: 'network' });
                onSent(blob.size);
            }),
            complete: vi.fn(async () => ({})),
        };
        const t = new UploadTask({ api, uid: 'p', path: '/a', file: blobOf(10), partSize: 10, concurrency: 1, retries: 2, backoff: () => 0, onProgress: (s) => seen.push(s.sent) });
        await t.start();
        expect(t.state).toBe('done');
        expect(Math.max(...seen)).toBe(10); // never above the file size
        const afterFail = seen.indexOf(6);
        expect(seen.slice(afterFail + 1)).toContain(0); // dropped back to 0 after the failure
        expect(seen.at(-1)).toBe(10);
    });

    it('parallel parts add their in-flight bytes', async () => {
        const seen = [];
        const gate = [];
        const api = {
            create: vi.fn(async (_u, { size, partSize }) => ({ uploadId: 'u1', size, partSize, parts: [] })),
            putPart: vi.fn((_u, _id, n, blob, _sha, _signal, onSent) => new Promise((res) => { onSent(2); gate.push(() => { onSent(blob.size); res(); }); })),
            complete: vi.fn(async () => ({})),
        };
        const t = new UploadTask({ api, uid: 'p', path: '/a', file: blobOf(8), partSize: 4, concurrency: 2, onProgress: (s) => seen.push(s.sent) });
        const run = t.start();
        await vi.waitFor(() => expect(gate.length).toBe(2));
        expect(t.sent).toBe(4); // 2 + 2 in flight
        gate.forEach((g) => g());
        await run;
        expect(t.sent).toBe(8);
    });
});

describe('UploadTask small files (one request)', () => {
    const withPutFile = (impl) => ({ ...fakeApi(), putFile: vi.fn(impl) });

    it('a file that fits in one part is sent with putFile: no session, no complete', async () => {
        const api = withPutFile(async () => ({ entry: { name: 'a' }, sha256: 'x' }));
        const file = blobOf(10);
        const t = new UploadTask({ api, uid: 'p', path: '/a', file, partSize: 16 });
        await t.start();
        expect(t.state).toBe('done');
        expect(api.putFile).toHaveBeenCalledTimes(1);
        const [, path, blob, sha] = api.putFile.mock.calls[0];
        expect([path, blob.size, sha]).toEqual(['/a', 10, await hex(file)]);
        expect(api.create).not.toHaveBeenCalled();
        expect(api.complete).not.toHaveBeenCalled();
        expect(t.sent).toBe(10);
    });

    it('bigger files keep the resumable chunked upload', async () => {
        const api = withPutFile(async () => ({}));
        const t = new UploadTask({ api, uid: 'p', path: '/a', file: blobOf(40), partSize: 16 });
        await t.start();
        expect(api.putFile).not.toHaveBeenCalled();
        expect(api.create).toHaveBeenCalled();
        expect(t.state).toBe('done');
    });

    it('an older gateway without the endpoint (404/405) falls back to the session upload', async () => {
        const api = withPutFile(async () => { throw Object.assign(new Error('nope'), { status: 405 }); });
        const t = new UploadTask({ api, uid: 'p', path: '/a', file: blobOf(10), partSize: 16 });
        await t.start();
        expect(t.state).toBe('done');
        expect(api.create).toHaveBeenCalled();
    });

    it('cancelled before the request goes out: nothing is sent', async () => {
        const api = withPutFile(async () => ({}));
        const t = new UploadTask({ api, uid: 'p', path: '/a', file: blobOf(3), partSize: 16 });
        const run = t.start();
        await t.cancel(); // still hashing
        await run;
        expect(t.state).toBe('cancelled');
        expect(api.putFile).not.toHaveBeenCalled();
    });

    it('rate limiting and route switches are retried; exists is a final error', async () => {
        let n = 0;
        const api = withPutFile(async () => { if (n++ < 2) throw Object.assign(new Error('busy'), { status: 429 }); return {}; });
        const t = new UploadTask({ api, uid: 'p', path: '/a', file: blobOf(3), partSize: 16, backoff: () => 0 });
        await t.start();
        expect(t.state).toBe('done');
        expect(api.putFile).toHaveBeenCalledTimes(3);
        const api2 = withPutFile(async () => { throw Object.assign(new Error('exists'), { status: 409, code: 'exists' }); });
        const t2 = new UploadTask({ api: api2, uid: 'p', path: '/a', file: blobOf(3), partSize: 16, backoff: () => 0 });
        await t2.start();
        expect(t2.state).toBe('error');
        expect(api2.putFile).toHaveBeenCalledTimes(1);
    });

    it('cancel during a one-request upload needs no abort call (there is no session)', async () => {
        let release;
        const api = withPutFile((_u, _p, _b, _s, signal) => new Promise((ok, ko) => { release = ok; signal.addEventListener('abort', () => ko(new DOMException('aborted', 'AbortError'))); }));
        const t = new UploadTask({ api, uid: 'p', path: '/a', file: blobOf(3), partSize: 16 });
        const run = t.start();
        await vi.waitFor(() => expect(api.putFile).toHaveBeenCalled()); // hashing is async: wait until the request is out
        await t.cancel();
        await run;
        expect(t.state).toBe('cancelled');
        expect(api.abort).not.toHaveBeenCalled();
    });
});
