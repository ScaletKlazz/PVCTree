import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { JobTask, jobView } from './jobs.js';
import { setLanguage } from './i18n.js';

beforeEach(() => setLanguage('zh-CN'));

afterEach(() => vi.useRealTimers());

const job = (o) => ({ id: 'j1', kind: 'copy', state: 'running', files: 10, filesDone: 2, bytes: 100, bytesDone: 25, skipped: 0, failed: [], current: '/a/b.bin', ...o });

describe('jobView', () => {
    it('byte progress when sizes are known, file progress otherwise', () => {
        expect(jobView(job()).pct).toBe(25);
        expect(jobView(job({ bytes: 0, bytesDone: 0, files: 4, filesDone: 1 })).pct).toBe(25);
        expect(jobView(job({ state: 'scanning', files: 0, bytes: 0 }))).toMatchObject({ indeterminate: true, label: '统计中' });
    });
    it('labels and summary', () => {
        expect(jobView(job({ state: 'done', skipped: 1 })).summary).toBe('2 / 10 个文件 · 跳过 1');
        expect(jobView(job({ state: 'done', failed: [{ path: '/x', code: 'permission_denied' }] })).label).toBe('部分失败');
        expect(jobView(job({ state: 'failed' })).label).toBe('失败');
        expect(jobView(job({ state: 'cancelled' })).label).toBe('已取消');
    });
});

describe('JobTask', () => {
    it('polls until a terminal state and stops', async () => {
        vi.useFakeTimers();
        const states = ['running', 'running', 'done'];
        const api = { get: vi.fn(async () => job({ state: states.shift() })), cancel: vi.fn() };
        const seen = [];
        const t = new JobTask({ api, job: job(), interval: 1000, onChange: (j) => seen.push(j.state) });
        t.start();
        await vi.advanceTimersByTimeAsync(5000);
        expect(api.get).toHaveBeenCalledTimes(3);
        expect(seen.at(-1)).toBe('done');
        await vi.advanceTimersByTimeAsync(5000);
        expect(api.get).toHaveBeenCalledTimes(3);
    });
    it('keeps polling through transient errors', async () => {
        vi.useFakeTimers();
        const api = { get: vi.fn().mockRejectedValueOnce({ status: 0 }).mockResolvedValue(job({ state: 'done' })), cancel: vi.fn() };
        const t = new JobTask({ api, job: job(), interval: 1000 });
        t.start();
        await vi.advanceTimersByTimeAsync(3000);
        expect(t.job.state).toBe('done');
    });
    it('cancel calls the API and stops polling', async () => {
        vi.useFakeTimers();
        const api = { get: vi.fn(async () => job()), cancel: vi.fn(async () => job({ state: 'cancelled' })) };
        const t = new JobTask({ api, job: job(), interval: 1000 });
        t.start();
        await t.cancel();
        expect(api.cancel).toHaveBeenCalledWith(expect.objectContaining({ id: 'j1' }));
        expect(t.job.state).toBe('cancelled');
        const n = api.get.mock.calls.length;
        await vi.advanceTimersByTimeAsync(5000);
        expect(api.get.mock.calls.length).toBe(n);
    });
});
