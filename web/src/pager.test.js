import { describe, expect, it, vi } from 'vitest';
import { DirPager } from './pager.js';
import { ApiError } from './api.js';

const pg = (names, next) => ({ status: 'OK', entries: names.map((name) => ({ name, type: 'file' })), hasMore: !!next, nextCursor: next });

describe('DirPager', () => {
    it('loads first page then appends following pages', async () => {
        const fetch = vi.fn().mockResolvedValueOnce(pg(['a', 'b'], 'c1')).mockResolvedValueOnce(pg(['c']));
        const p = new DirPager(fetch);
        await p.load();
        await p.more();
        expect(p.rows.map((r) => r.name)).toEqual(['a', 'b', 'c']);
        expect(fetch.mock.calls[1][0]).toEqual({ cursor: 'c1' });
        expect(p.hasMore).toBe(false);
        await p.more();
        expect(fetch).toHaveBeenCalledTimes(2);
    });

    it('restarts from the first page when the cursor expired', async () => {
        const fetch = vi.fn()
            .mockResolvedValueOnce(pg(['a'], 'c1'))
            .mockRejectedValueOnce(new ApiError(410, 'cursor_expired'))
            .mockResolvedValueOnce(pg(['a', 'x'], 'c2'));
        const p = new DirPager(fetch);
        await p.load();
        const r = await p.more();
        expect(r).toBe('restarted');
        expect(p.rows.map((x) => x.name)).toEqual(['a', 'x']);
        expect(fetch.mock.calls[2][0]).toEqual({});
    });

    it('ignores a stale response after a newer load started', async () => {
        let slow;
        const fetch = vi.fn()
            .mockImplementationOnce(() => new Promise((r) => (slow = r)))
            .mockResolvedValueOnce(pg(['new']));
        const p = new DirPager(fetch);
        const first = p.load();
        await p.load();
        slow(pg(['old']));
        await first;
        expect(p.rows.map((r) => r.name)).toEqual(['new']);
    });

    it('keeps non-OK status without rows', async () => {
        const p = new DirPager(vi.fn().mockResolvedValue({ status: 'IndexMiss', entries: [], hasMore: false }));
        await p.load();
        expect(p.page.status).toBe('IndexMiss');
        expect(p.rows).toEqual([]);
    });
});
