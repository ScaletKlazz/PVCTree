import { beforeEach, describe, expect, it } from 'vitest';
import { podView, mountLabel, kindLabel, summarize, usageCount } from './consumers.js';
import { setLanguage } from './i18n.js';

beforeEach(() => setLanguage('zh-CN'));

describe('consumers view', () => {
    it('pod state: terminating wins, then ready, then phase', () => {
        expect(podView({ phase: 'Running', ready: true })).toEqual({ label: '运行中', tone: 'success' });
        expect(podView({ phase: 'Running', ready: false })).toEqual({ label: '未就绪', tone: 'warning' });
        expect(podView({ phase: 'Pending' })).toEqual({ label: '启动中', tone: 'info' });
        expect(podView({ phase: 'Running', ready: true, terminating: true })).toEqual({ label: '终止中', tone: 'neutral' });
        expect(podView({ phase: 'Unknown' })).toEqual({ label: '状态未知', tone: 'error' });
    });
    it('mount label shows path, subPath and read-only', () => {
        expect(mountLabel({ mountPath: '/data' })).toBe('/data');
        expect(mountLabel({ mountPath: '/data', subPath: 'run-1', readOnly: true })).toBe('/data ← run-1');
    });
    it('kind labels', () => {
        expect(kindLabel('Job', 'batch.volcano.sh/v1alpha1')).toBe('Volcano Job');
        expect(kindLabel('Job', 'batch/v1')).toBe('Job');
        expect(kindLabel('Deployment')).toBe('Deployment');
        expect(kindLabel('Pod')).toBe('独立 Pod');
    });
    it('summary counts tasks and running pods', () => {
        const tasks = [
            { kind: 'Job', name: 'a', pods: [{ phase: 'Running', ready: true }, { phase: 'Pending' }] },
            { kind: 'Pod', name: 'b', pods: [{ phase: 'Running', ready: true, terminating: true }] },
        ];
        expect(summarize(tasks)).toEqual({ tasks: 2, pods: 3, running: 1 });
        expect(summarize([])).toEqual({ tasks: 0, pods: 0, running: 0 });
    });
});

describe('usage badge in the PVC list', () => {
    it('counts tasks with at least one live pod; terminating-only tasks do not count', () => {
        expect(usageCount([])).toBe(0);
        expect(usageCount([{ pods: [{ phase: 'Running', ready: true }] }, { pods: [{ phase: 'Pending' }] }])).toBe(2);
        expect(usageCount([{ pods: [{ phase: 'Running', terminating: true }] }])).toBe(0);
    });
});
