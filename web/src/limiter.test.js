import { describe, expect, it } from 'vitest';
import { Limiter, MAX_UPLOADS , limiterFor, MAX_SMALL_UPLOADS} from './limiter.js';

// A controllable task: run() resolves when finish() is called.
function task(name) {
    let finish;
    const t = { name, runs: 0, run: () => { t.runs++; return new Promise((r) => (finish = r)); }, finish: () => finish() };
    return t;
}
const tick = () => new Promise((r) => setTimeout(r, 0));

describe('Limiter', () => {
    it('defaults to 5 files at a time', () => {
        expect(MAX_UPLOADS).toBe(5);
        expect(new Limiter().max).toBe(5);
    });

    it('runs at most max tasks and starts the next in order as one finishes', async () => {
        const l = new Limiter(2);
        const ts = ['a', 'b', 'c', 'd'].map(task);
        ts.forEach((t) => l.add(t));
        await tick();
        expect(ts.map((t) => t.runs)).toEqual([1, 1, 0, 0]);
        expect(l.waiting(ts[2])).toBe(true);
        ts[0].finish();
        await tick();
        expect(ts.map((t) => t.runs)).toEqual([1, 1, 1, 0]);
        ts[2].finish();
        ts[1].finish();
        await tick();
        expect(ts[3].runs).toBe(1);
        expect(l.active).toBe(1);
    });

    it('a failed task frees its slot', async () => {
        const l = new Limiter(1);
        const a = { run: () => Promise.reject(new Error('x')), runs: 0 };
        const b = task('b');
        l.add(a);
        l.add(b);
        await tick();
        await tick();
        expect(b.runs).toBe(1);
    });

    it('remove drops a waiting task without running it', async () => {
        const l = new Limiter(1);
        const a = task('a');
        const b = task('b');
        const c = task('c');
        [a, b, c].forEach((t) => l.add(t));
        await tick();
        l.remove(b);
        a.finish();
        await tick();
        expect(b.runs).toBe(0);
        expect(c.runs).toBe(1);
    });

    it('a task added again (resume) waits for a free slot like any other', async () => {
        const l = new Limiter(1);
        const a = task('a');
        const b = task('b');
        l.add(a);
        await tick();
        l.add(b);
        expect(l.waiting(b)).toBe(true);
        a.finish();
        await tick();
        expect(b.runs).toBe(1);
        l.add(a); // resume a while b runs
        await tick();
        expect(a.runs).toBe(1);
        b.finish();
        await tick();
        expect(a.runs).toBe(2);
    });

    it('adding a task that is already queued or running is a no-op', async () => {
        const l = new Limiter(1);
        const a = task('a');
        l.add(a);
        l.add(a);
        await tick();
        expect(a.runs).toBe(1);
        expect(l.queue.length).toBe(0);
    });
});

describe('limiterFor', () => {
    it('small files (one part) get their own wider pool, big files keep the 5-file pool', () => {
        const big = new Limiter(5), small = new Limiter(MAX_SMALL_UPLOADS);
        expect(MAX_SMALL_UPLOADS).toBe(20);
        expect(limiterFor(10, 1024, { big, small })).toBe(small);
        expect(limiterFor(1024, 1024, { big, small })).toBe(small);
        expect(limiterFor(1025, 1024, { big, small })).toBe(big);
    });
});
