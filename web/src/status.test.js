import { beforeEach, describe, expect, it } from 'vitest';
import { accessView, indexView, formatBytes, relativeTime, joinPath, parentPath, banner } from './status.js';
import { setLanguage } from './i18n.js';

beforeEach(() => setLanguage('zh-CN'));

describe('status mapping', () => {
    it('channel states are not phrased as volume mount states', () => {
        const dormant = accessView.Dormant;
        expect(dormant.label).toBe('未连接');
        expect(dormant.hint).toContain('自动建立连接');
        expect(accessView.Unbound.label).toBe('未绑定');
        expect(indexView.Uninitialized.hint).toContain('重启');
        setLanguage('en');
        expect(dormant.label).toBe('Offline');
        expect(dormant.hint).toContain('connect on access');
    });
    it('covers every coordinator access state and indexer state', () => {
        for (const s of ['Unbound', 'Dormant', 'Waiting', 'NodeServing', 'AgentStarting', 'AgentServing', 'Switching', 'Draining', 'Unavailable', 'Deleting']) expect(accessView[s]).toBeTruthy();
        for (const s of ['Uninitialized', 'Partial', 'Ready', 'Stale', 'Evicted', 'Tombstoned']) expect(indexView[s]).toBeTruthy();
    });
    it('formats bytes', () => {
        expect(formatBytes(0)).toBe('0 B');
        expect(formatBytes(1536)).toBe('1.5 KiB');
        expect(formatBytes(27_917_287_424)).toBe('26 GiB');
    });
    it('relative time', () => {
        const now = Date.parse('2026-01-01T00:10:00Z');
        expect(relativeTime('2026-01-01T00:09:30Z', now)).toBe('刚刚');
        expect(relativeTime('2026-01-01T00:00:00Z', now)).toBe('10 分钟前');
    });
    it('paths', () => {
        expect(joinPath('/', 'a')).toBe('/a');
        expect(joinPath('/a', 'b')).toBe('/a/b');
        expect(parentPath('/a/b')).toBe('/a');
        expect(parentPath('/a')).toBe('/');
    });
    it('banner warns when offline or stale, never claims live data from an index', () => {
        expect(banner({ status: 'OK', filesystemAvailable: false, source: 'memory-index', coverage: 'Complete' }).tone).toBe('warning');
        expect(banner({ status: 'OK', filesystemAvailable: true, source: 'memory-index', freshness: 'Stale' }).lead).toBe('索引已过期');
        expect(banner({ status: 'OK', filesystemAvailable: true, source: 'memory-index', freshness: 'Fresh', coverage: 'Partial' }).meta).toContain('部分索引');
        expect(banner({ status: 'OK', filesystemAvailable: true, source: 'live' }).lead).toBe('实时读取');
    });
});

describe('banner while connecting', () => {
    it('an index page shown during connection is informational, not a stale warning', () => {
        const pg = { status: 'OK', filesystemAvailable: false, coverage: 'Complete', freshness: 'Fresh', scannedAt: new Date().toISOString() };
        expect(banner(pg, true)).toMatchObject({ tone: 'info', lead: '正在建立连接，先显示历史索引' });
        expect(banner(pg, false).tone).toBe('warning');
    });
});
