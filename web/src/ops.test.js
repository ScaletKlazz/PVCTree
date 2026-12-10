import { afterEach, describe, expect, it, vi } from 'vitest';
import { OpTask, removeWhenDone, DONE_LINGER_MS } from './ops.js';

afterEach(() => vi.useRealTimers());

const deferred = () => { let resolve, reject; const p = new Promise((a, b) => { resolve = a; reject = b; }); return { p, resolve, reject }; };

describe('OpTask', () => {
    it('runs to done and reports every transition', async () => {
        const states = [];
        const t = new OpTask({ kind: 'mkdir', name: 'a', run: async () => 1, onChange: (x) => states.push(x.state) });
        expect(t.state).toBe('queued');
        await t.start();
        expect(t.state).toBe('done');
        expect(states).toEqual(['running', 'done']);
    });

    it('marks an operation slow while it is still running, not after it finished', async () => {
        vi.useFakeTimers();
        const d = deferred();
        const t = new OpTask({ kind: 'delete', name: 'big', run: () => d.p, slowAfter: 3000 });
        const run = t.start();
        await vi.advanceTimersByTimeAsync(2999);
        expect(t.slow).toBe(false);
        await vi.advanceTimersByTimeAsync(2);
        expect(t.slow).toBe(true);
        d.resolve();
        await run;
        expect(t.state).toBe('done');

        const fast = new OpTask({ kind: 'mkdir', name: 'x', run: async () => 1, slowAfter: 3000 });
        await fast.start();
        await vi.advanceTimersByTimeAsync(5000);
        expect(fast.slow).toBe(false);
    });

    it('a server answer is an error; no answer is an unknown outcome', async () => {
        const e1 = new OpTask({ kind: 'rename', name: 'a', run: async () => { throw Object.assign(new Error('exists'), { status: 409, code: 'exists' }); } });
        await e1.start();
        expect(e1.state).toBe('error');
        const e2 = new OpTask({ kind: 'delete', name: 'a', run: async () => { throw Object.assign(new Error('timeout'), { status: 0, code: 'client_timeout' }); } });
        await e2.start();
        expect(e2.state).toBe('unknown');
    });

    it('retry reuses the idempotency key, so an operation that already ran is not repeated', async () => {
        const keys = [];
        let first = true;
        const t = new OpTask({ kind: 'delete', name: 'a', run: async (k) => { keys.push(k); if (first) { first = false; throw Object.assign(new Error('net'), { status: 0, code: 'network' }); } } });
        await t.start();
        expect(t.state).toBe('unknown');
        await t.retry();
        expect(t.state).toBe('done');
        expect(keys).toHaveLength(2);
        expect(keys[0]).toBe(keys[1]);
        await t.retry();
        expect(keys).toHaveLength(2); // done tasks are not re-run
    });

    it('retryable: unknown outcomes and server-side (5xx) failures only', async () => {
        const mk = (err) => new OpTask({ kind: 'mkdir', name: 'a', run: async () => { throw err; } });
        const a = mk({ status: 0 }); await a.start();
        const b = mk({ status: 503 }); await b.start();
        const c = mk({ status: 409 }); await c.start();
        expect([a.retryable, b.retryable, c.retryable]).toEqual([true, true, false]);
    });

    it('elapsed follows the injected clock and freezes at the end', async () => {
        let now = 1000;
        const d = deferred();
        const t = new OpTask({ kind: 'rename', name: 'a', run: () => d.p, now: () => now });
        const run = t.start();
        now = 3500;
        expect(t.elapsed).toBe(2500);
        d.resolve();
        await run;
        now = 9000;
        expect(t.elapsed).toBe(2500);
    });
});

describe('removeWhenDone', () => {
    it('removes a finished operation about 5s after it succeeds', async () => {
        vi.useFakeTimers();
        expect(DONE_LINGER_MS).toBe(5000);
        const remove = vi.fn();
        const item = { state: 'done' };
        removeWhenDone(item, remove);
        await vi.advanceTimersByTimeAsync(4999);
        expect(remove).not.toHaveBeenCalled();
        await vi.advanceTimersByTimeAsync(1);
        expect(remove).toHaveBeenCalledTimes(1);
    });
    it('keeps failed, unknown and running operations', async () => {
        vi.useFakeTimers();
        const remove = vi.fn();
        for (const state of ['error', 'unknown', 'running', 'queued']) removeWhenDone({ state }, remove);
        await vi.advanceTimersByTimeAsync(60_000);
        expect(remove).not.toHaveBeenCalled();
    });
    it('does not remove an item that left the done state before the timer fired', async () => {
        vi.useFakeTimers();
        const remove = vi.fn();
        const item = { state: 'done' };
        removeWhenDone(item, remove);
        item.state = 'running';
        await vi.advanceTimersByTimeAsync(6000);
        expect(remove).not.toHaveBeenCalled();
    });
});
