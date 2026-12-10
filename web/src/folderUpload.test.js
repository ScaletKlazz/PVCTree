import { beforeEach, describe, expect, it, vi } from 'vitest';
import { FolderUpload, folderFailure } from './folderUpload.js';
import { Limiter } from './limiter.js';
import { setLanguage } from './i18n.js';

beforeEach(() => setLanguage('zh-CN'));

// A fake UploadTask: start() resolves when the test finishes it; progress is reported through onProgress.
function fakeTasks() {
    const made = [];
    const make = ({ path, file, onProgress }) => {
        const t = {
            path, file, state: 'queued', runs: 0,
            // like UploadTask: start() returns once the file is done, failed, paused or cancelled
            start() { t.runs++; t.state = 'uploading'; onProgress({ state: 'uploading', sent: 0, total: file.size }); return new Promise((r) => { t.end = r; t.finish = (ok = true) => { t.state = ok ? 'done' : 'error'; onProgress({ state: t.state, sent: ok ? file.size : 0, total: file.size, error: ok ? null : { code: 'x', message: 'boom' } }); r(); }; }); },
            pause() { t.state = 'paused'; onProgress({ state: 'paused', sent: 0, total: file.size }); t.end?.(); },
            cancel() { t.state = 'cancelled'; onProgress({ state: 'cancelled', sent: 0, total: file.size }); t.end?.(); },
            progress(n) { onProgress({ state: 'uploading', sent: n, total: file.size }); },
        };
        made.push(t);
        return t;
    };
    return { made, make };
}
const tick = () => new Promise((r) => setTimeout(r, 0));
const files = (n, size = 10) => Array.from({ length: n }, (_, i) => ({ file: { name: 'f' + i, size }, path: '/ds/f' + i }));

describe('FolderUpload', () => {
    it('is one entry: totals over all files, at most the limiter width uploading', async () => {
        const { made, make } = fakeTasks();
        const lim = new Limiter(2);
        const g = new FolderUpload({ name: 'ds', items: files(5), limiter: lim, makeTask: make, now: () => 0, flushMs: 0 });
        expect(g.total).toBe(50);
        expect(g.count).toBe(5);
        g.start();
        await tick();
        expect(made.filter((t) => t.runs).length).toBe(2);
        expect(g.state).toBe('uploading');
        made[0].progress(5);
        g.flush();
        expect(g.sent).toBe(5);
        made[0].finish();
        await tick();
        g.flush();
        expect(g.done).toBe(1);
        expect(g.sent).toBe(10);
        expect(made.filter((t) => t.runs).length).toBe(3);
    });

    it('finishes as done when all files are done, error when some failed', async () => {
        const { made, make } = fakeTasks();
        const g = new FolderUpload({ name: 'ds', items: files(3), limiter: new Limiter(5), makeTask: make, flushMs: 0 });
        g.start();
        await tick();
        made[0].finish();
        made[1].finish(false);
        made[2].finish();
        await tick();
        g.flush();
        expect(g.state).toBe('error');
        expect(g.failed.map((f) => f.path)).toEqual(['/ds/f1']);
        expect(folderFailure(g.failed)).toContain('1 个文件上传失败');
    });

    it('retry re-runs only the failed files', async () => {
        const { made, make } = fakeTasks();
        const g = new FolderUpload({ name: 'ds', items: files(2), limiter: new Limiter(5), makeTask: make, flushMs: 0 });
        g.start();
        await tick();
        made[0].finish();
        made[1].finish(false);
        await tick();
        g.resume();
        await tick();
        expect(made[0].runs).toBe(1);
        expect(made[1].runs).toBe(2);
        made[1].finish();
        await tick();
        g.flush();
        expect(g.state).toBe('done');
    });

    it('pause stops running files and holds queued ones; resume continues', async () => {
        const { made, make } = fakeTasks();
        const lim = new Limiter(1);
        const g = new FolderUpload({ name: 'ds', items: files(3), limiter: lim, makeTask: make, flushMs: 0 });
        g.start();
        await tick();
        g.task.pause();
        g.flush();
        expect(g.state).toBe('paused');
        expect(made[0].state).toBe('paused');
        expect(lim.queue.length).toBe(0); // queued files left the limiter
        g.resume();
        await tick();
        expect(made[0].runs).toBe(2);
    });

    it('cancel cancels everything not finished', async () => {
        const { made, make } = fakeTasks();
        const lim = new Limiter(1);
        const g = new FolderUpload({ name: 'ds', items: files(3), limiter: lim, makeTask: make, flushMs: 0 });
        g.start();
        await tick();
        made[0].finish();
        await tick();
        g.cancel();
        g.flush();
        expect(g.state).toBe('cancelled');
        expect(made[0].state).toBe('done');
        expect(lim.queue.length).toBe(0);
    });

    it('30000 files are planned without creating 30000 tasks up front', () => {
        const make = vi.fn(() => ({ start: () => new Promise(() => {}), pause() {}, cancel() {} }));
        const t = performance.now();
        const g = new FolderUpload({ name: 'big', items: files(30000), limiter: new Limiter(5), makeTask: make, flushMs: 0 });
        expect(performance.now() - t).toBeLessThan(200);
        expect(make).not.toHaveBeenCalled(); // tasks are made when a file gets a slot
        expect(g.count).toBe(30000);
    });

    it('current shows a file that is uploading', async () => {
        const { make } = fakeTasks();
        const g = new FolderUpload({ name: 'ds', items: files(2), limiter: new Limiter(1), makeTask: make, flushMs: 0 });
        g.start();
        await tick();
        g.flush();
        expect(g.current).toBe('/ds/f0');
    });
});

describe('FolderUpload pools', () => {
    it('sends each file to the pool limiterFor picks', async () => {
        const big = new Limiter(1), small = new Limiter(3);
        const made = [];
        const make = ({ file }) => { const t = { file, runs: 0, start() { t.runs++; return new Promise(() => {}); }, pause() {}, cancel() {} }; made.push(t); return t; };
        const items = [...Array.from({ length: 4 }, (_, i) => ({ file: { name: 's' + i, size: 1 }, path: '/s' + i })), ...Array.from({ length: 2 }, (_, i) => ({ file: { name: 'b' + i, size: 100 }, path: '/b' + i }))];
        const g = new FolderUpload({ name: 'ds', items, limiter: big, limiterFor: (f) => (f.size <= 10 ? small : big), makeTask: make, flushMs: 0 });
        g.start();
        await new Promise((r) => setTimeout(r, 0));
        expect(made.filter((t) => t.file.size === 1).length).toBe(3);
        expect(made.filter((t) => t.file.size === 100).length).toBe(1);
    });
});
