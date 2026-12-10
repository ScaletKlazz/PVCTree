import { afterEach, describe, expect, it, vi } from 'vitest';
import { mergeByKey, Poller } from './refresh.js';

afterEach(() => vi.useRealTimers());

describe('mergeByKey', () => {
    it('keeps object identity for existing items and updates their fields in place', () => {
        const a = { uid: 'a', access: 'Dormant', index: 'Ready', policy: { read: true } };
        const b = { uid: 'b', access: 'Dormant' };
        const list = [a, b];
        const changed = mergeByKey(list, [{ uid: 'a', access: 'AgentServing', index: 'Ready', policy: { read: false } }, { uid: 'b', access: 'Dormant' }], 'uid');
        expect(list[0]).toBe(a);
        expect(list[1]).toBe(b);
        expect(a.access).toBe('AgentServing');
        expect(a.policy).toEqual({ read: false });
        expect(changed).toBe(true);
    });
    it('reports no change and does not write when data is equal (no re-render)', () => {
        const a = { uid: 'a', access: 'Dormant', policy: { read: true } };
        const policy = a.policy;
        const list = [a];
        expect(mergeByKey(list, [{ uid: 'a', access: 'Dormant', policy: { read: true } }], 'uid')).toBe(false);
        expect(a.policy).toBe(policy);
    });
    it('adds new items, removes vanished ones and follows server order', () => {
        const a = { uid: 'a' }, b = { uid: 'b' };
        const list = [a, b];
        mergeByKey(list, [{ uid: 'c' }, { uid: 'a' }], 'uid');
        expect(list.map((x) => x.uid)).toEqual(['c', 'a']);
        expect(list[1]).toBe(a);
    });
    it('drops fields the server no longer sends', () => {
        const a = { uid: 'a', policy: { read: true } };
        const list = [a];
        mergeByKey(list, [{ uid: 'a' }], 'uid');
        expect('policy' in a).toBe(false);
    });
});

describe('Poller', () => {
    it('runs every interval, never overlaps, and stops', async () => {
        vi.useFakeTimers();
        let running = 0, max = 0, calls = 0;
        let release;
        const fn = vi.fn(async () => { calls++; running++; max = Math.max(max, running); await new Promise((r) => (release = r)); running--; });
        const p = new Poller(fn, 30_000);
        p.start();
        await vi.advanceTimersByTimeAsync(30_000);
        expect(calls).toBe(1);
        await vi.advanceTimersByTimeAsync(90_000); // still in flight: no overlapping run
        expect(calls).toBe(1);
        release();
        await vi.advanceTimersByTimeAsync(30_000);
        expect(calls).toBe(2);
        expect(max).toBe(1);
        p.stop();
        release();
        await vi.advanceTimersByTimeAsync(120_000);
        expect(calls).toBe(2);
    });
    it('pauses while the page is hidden and refreshes once when it becomes visible', async () => {
        vi.useFakeTimers();
        const doc = { hidden: false, listeners: {}, addEventListener(e, f) { this.listeners[e] = f; }, removeEventListener(e) { delete this.listeners[e]; } };
        const fn = vi.fn(async () => {});
        const p = new Poller(fn, 30_000, { doc });
        p.start();
        doc.hidden = true;
        await vi.advanceTimersByTimeAsync(120_000);
        expect(fn).not.toHaveBeenCalled();
        doc.hidden = false;
        doc.listeners.visibilitychange();
        await vi.advanceTimersByTimeAsync(0);
        expect(fn).toHaveBeenCalledTimes(1);
        p.stop();
        expect(doc.listeners.visibilitychange).toBeUndefined();
    });
    it('a failing refresh keeps polling', async () => {
        vi.useFakeTimers();
        const fn = vi.fn().mockRejectedValueOnce(new Error('net')).mockResolvedValue();
        const p = new Poller(fn, 1000);
        p.start();
        await vi.advanceTimersByTimeAsync(2000);
        expect(fn).toHaveBeenCalledTimes(2);
        p.stop();
    });
});
