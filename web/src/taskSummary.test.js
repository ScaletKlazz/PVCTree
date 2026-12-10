import { beforeEach, describe, expect, it } from 'vitest';
import { taskSummary } from './taskSummary.js';
import { setLanguage } from './i18n.js';

beforeEach(() => setLanguage('zh-CN'));

const up = (state, sent, total, name = 'a.bin') => ({ state, sent, total, name });
const op = (state, name = 'd', kind = 'delete') => ({ state, name, kind });

describe('taskSummary', () => {
    it('is hidden when there is nothing to show', () => {
        expect(taskSummary([], []).visible).toBe(false);
    });
    it('aggregates byte progress over active uploads only', () => {
        const s = taskSummary([up('uploading', 25, 100), up('queued', 0, 100), up('done', 50, 50)], []);
        expect(s).toMatchObject({ visible: true, tone: 'active', pct: 13, indeterminate: false });
        expect(s.text).toBe('2 个上传中 · 13%');
        expect(s.current).toBe('a.bin');
    });
    it('operations without byte progress make the bar indeterminate', () => {
        const s = taskSummary([], [op('running', 'big-dir')]);
        expect(s).toMatchObject({ tone: 'active', indeterminate: true, current: '删除 big-dir' });
        expect(s.text).toBe('1 个操作进行中');
    });
    it('mixes uploads and operations', () => {
        const s = taskSummary([up('uploading', 50, 100)], [op('running')]);
        expect(s.text).toBe('1 个上传中 · 50% · 1 个操作进行中');
        expect(s.indeterminate).toBe(false);
    });
    it('failures and unknown outcomes are called out, even while others run', () => {
        expect(taskSummary([up('error', 1, 2)], [op('unknown')])).toMatchObject({ tone: 'attention', text: '2 个需要处理' });
        const s = taskSummary([up('uploading', 1, 2)], [op('error')]);
        expect(s.tone).toBe('attention');
        expect(s.text).toBe('1 个上传中 · 50% · 1 个需要处理');
    });
    it('only finished work left: done state with a count', () => {
        expect(taskSummary([up('done', 2, 2)], [op('done')])).toMatchObject({ tone: 'done', text: '2 个已完成', pct: 100 });
    });
    it('only cancelled uploads left: say so instead of an empty line', () => {
        expect(taskSummary([up('cancelled', 1, 4), up('cancelled', 0, 4)], [])).toMatchObject({ tone: 'idle', text: '2 个已取消' });
    });
    it('paused and cancelled uploads do not count as active', () => {
        expect(taskSummary([up('paused', 1, 4)], []).text).toBe('1 个已暂停');
    });
});
