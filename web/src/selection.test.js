import { beforeEach, describe, expect, it } from 'vitest';
import { Selection, deleteSummary } from './selection.js';
import { setLanguage } from './i18n.js';

beforeEach(() => setLanguage('zh-CN'));

const rows = (...names) => names.map((n) => ({ key: n, full: '/' + n, name: n, type: n.endsWith('/') ? 'directory' : 'file' }));

describe('Selection', () => {
    it('toggles single rows and reports header state', () => {
        const s = new Selection();
        const r = rows('a', 'b', 'c');
        expect(s.headerState(r)).toBe('none');
        s.toggle(r[0]);
        expect(s.has(r[0])).toBe(true);
        expect(s.headerState(r)).toBe('some');
        s.toggle(r[1]); s.toggle(r[2]);
        expect(s.headerState(r)).toBe('all');
        s.toggle(r[0]);
        expect(s.has(r[0])).toBe(false);
    });

    it('select-all covers only the rows currently loaded, and toggles back off', () => {
        const s = new Selection();
        const r = rows('a', 'b');
        s.toggleAll(r);
        expect(s.size).toBe(2);
        s.toggleAll(r);
        expect(s.size).toBe(0);
    });

    it('rows that are busy or not deletable are skipped by select-all', () => {
        const s = new Selection();
        const r = rows('a', 'b', 'c');
        s.toggleAll(r, (x) => x.name !== 'b');
        expect(s.items().map((x) => x.name)).toEqual(['a', 'c']);
        expect(s.headerState(r, (x) => x.name !== 'b')).toBe('all');
    });

    it('prune drops rows that left the listing (deleted, directory changed)', () => {
        const s = new Selection();
        const r = rows('a', 'b');
        s.toggleAll(r);
        s.prune(rows('b'));
        expect(s.items().map((x) => x.name)).toEqual(['b']);
    });

    it('shift-click selects the contiguous range from the last clicked row', () => {
        const s = new Selection();
        const r = rows('a', 'b', 'c', 'd', 'e');
        s.toggle(r[1]);
        s.toggle(r[3], { range: true, rows: r });
        expect(s.items().map((x) => x.name)).toEqual(['b', 'c', 'd']);
    });

    it('keys by full path, so search hits in different folders do not collide', () => {
        const s = new Selection();
        s.toggle({ key: 'x', full: '/a/x', name: 'x' });
        s.toggle({ key: 'x', full: '/b/x', name: 'x' });
        expect(s.size).toBe(2);
    });
});

describe('deleteSummary', () => {
    it('describes what will be removed', () => {
        expect(deleteSummary(rows('a'))).toEqual({ title: '删除 a？', body: '删除后无法恢复。' });
        expect(deleteSummary(rows('d/'))).toEqual({ title: '删除 d/？', body: '目录及其中的所有文件都会被删除，且无法恢复。' });
        expect(deleteSummary(rows('a', 'b', 'd/'))).toEqual({ title: '删除选中的 3 项？', body: '包含 1 个目录、2 个文件。目录会连同其中的所有文件一起删除，且无法恢复。' });
        expect(deleteSummary(rows('a', 'b'))).toEqual({ title: '删除选中的 2 项？', body: '包含 2 个文件。删除后无法恢复。' });
    });
});
