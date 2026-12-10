import { afterEach, describe, expect, it, vi } from 'vitest';
import { connect, needsConnect } from './connect.js';

afterEach(() => vi.useRealTimers());

const live = { status: 'OK', filesystemAvailable: true, entries: [] };
const waiting = { status: 'WaitingForMount', entries: [] };
const pvc = (o = {}) => ({ access: 'Dormant', policy: { mount: true, read: true, write: true, invalid: [] }, ...o });

describe('needsConnect', () => {
    it('connects when the page is not live and the component may mount', () => {
        expect(needsConnect(pvc(), { status: 'OK', filesystemAvailable: false })).toBe(true);
        expect(needsConnect(pvc(), { status: 'IndexMiss' })).toBe(true);
        expect(needsConnect(pvc(), waiting)).toBe(true);
    });
    it('does not connect when already live, mount-denied, broken, deleting or unbound', () => {
        expect(needsConnect(pvc(), live)).toBe(false);
        expect(needsConnect(pvc({ policy: { mount: false, read: true, write: true } }), { status: 'IndexMiss' })).toBe(false);
        for (const access of ['Unavailable', 'Deleting', 'Unbound']) expect(needsConnect(pvc({ access }), { status: 'IndexMiss' })).toBe(false);
        expect(needsConnect(pvc({ policy: { mount: true, read: false, write: false } }), { status: 'IndexMiss' })).toBe(false);
    });
});

describe('connect', () => {
    it('polls the live listing until the channel is up and returns that page', async () => {
        vi.useFakeTimers();
        const answers = [waiting, waiting, live];
        const fetchLive = vi.fn(async () => answers.shift());
        const states = [];
        const p = connect({ fetchLive, onState: (s) => states.push(s) });
        await vi.advanceTimersByTimeAsync(10_000);
        await expect(p).resolves.toEqual({ ok: true, page: live });
        expect(fetchLive).toHaveBeenCalledTimes(3);
        expect(states[0]).toBe('connecting');
        expect(states.at(-1)).toBe('connected');
    });

    it('treats waiting_for_mount / route_changed / 429 errors as still connecting', async () => {
        vi.useFakeTimers();
        const errs = [{ status: 503, code: 'waiting_for_mount' }, { status: 503, code: 'route_changed' }, { status: 429, code: 'too_many_transfers' }];
        const fetchLive = vi.fn(async () => { if (errs.length) throw errs.shift(); return live; });
        const p = connect({ fetchLive });
        await vi.advanceTimersByTimeAsync(20_000);
        await expect(p).resolves.toMatchObject({ ok: true });
    });

    it('stops on a definite error and reports it', async () => {
        const err = { status: 503, code: 'policy_mount_denied' };
        const p = connect({ fetchLive: async () => { throw err; } });
        await expect(p).resolves.toEqual({ ok: false, error: err });
    });

    it('gives up after the deadline with a timeout result', async () => {
        vi.useFakeTimers();
        const p = connect({ fetchLive: async () => waiting, deadlineMs: 30_000 });
        await vi.advanceTimersByTimeAsync(31_000);
        await expect(p).resolves.toMatchObject({ ok: false, error: { code: 'connect_timeout' } });
    });

    it('can be cancelled (navigation) and then resolves as cancelled without more requests', async () => {
        vi.useFakeTimers();
        const ctl = new AbortController();
        const fetchLive = vi.fn(async () => waiting);
        const p = connect({ fetchLive, signal: ctl.signal });
        await vi.advanceTimersByTimeAsync(1);
        ctl.abort();
        await vi.advanceTimersByTimeAsync(20_000);
        await expect(p).resolves.toEqual({ ok: false, cancelled: true });
        expect(fetchLive).toHaveBeenCalledTimes(1);
    });

    it('backs off 1s, 2s, 3s and caps at 5s between attempts', async () => {
        vi.useFakeTimers();
        const at = [];
        const fetchLive = vi.fn(async () => { at.push(Date.now()); return waiting; });
        connect({ fetchLive, deadlineMs: 60_000 });
        await vi.advanceTimersByTimeAsync(30_000);
        const gaps = at.slice(1).map((t, i) => t - at[i]);
        expect(gaps.slice(0, 5)).toEqual([1000, 2000, 3000, 4000, 5000]);
        expect(Math.max(...gaps)).toBe(5000);
    });
});
