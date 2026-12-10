import { beforeEach, describe, expect, it } from 'vitest';
import { policyOf, can, policyNote, defaultConsistency, LABEL_PREFIX } from './policy.js';
import { setLanguage } from './i18n.js';

beforeEach(() => setLanguage('zh-CN'));

describe('pvc policy', () => {
    it('missing policy means everything allowed (default allow)', () => {
        expect(policyOf({})).toEqual({ mount: true, read: true, write: true, invalid: [] });
    });
    it('can() combines policy with read-only volumes', () => {
        const p = { readOnly: false, policy: { mount: true, read: true, write: false, invalid: [] } };
        expect(can(p, 'read')).toBe(true);
        expect(can(p, 'write')).toBe(false);
        expect(can({ readOnly: true, policy: { mount: true, read: true, write: true } }, 'write')).toBe(false);
        expect(can({ policy: { read: false, write: true } }, 'write')).toBe(false);
    });
    it('notes explain what is blocked, most restrictive first', () => {
        expect(policyNote({ policy: { mount: true, read: false, write: false, invalid: [] } })).toEqual({ tone: 'error', text: '该存储卷已禁止组件读取', short: '禁止访问' });
        expect(policyNote({ policy: { mount: true, read: true, write: false, invalid: [] } })).toEqual({ tone: 'warning', text: '该存储卷已禁止组件写入，只能浏览和下载', short: '禁止写入' });
        expect(policyNote({ policy: { mount: false, read: true, write: true, invalid: [] } })).toEqual({ tone: 'info', text: '该存储卷禁止组件挂载，仅在有任务使用时可实时访问', short: '禁止挂载' });
        expect(policyNote({ policy: { mount: true, read: true, write: true, invalid: [] } })).toBeNull();
    });
    it('invalid label values are surfaced', () => {
        const n = policyNote({ policy: { mount: true, read: true, write: false, invalid: ['pvc-gateway.io/allow-write'] } });
        expect(n.text).toContain('pvc-gateway.io/allow-write');
        expect(n.text).toContain('取值无效');
    });
});

describe('defaultConsistency', () => {
    const pvc = (mount, access) => ({ access, policy: { mount, read: true, write: true, invalid: [] } });
    it('mount-denied PVCs without a live channel only read the index (never ask for a mount)', () => {
        expect(defaultConsistency(pvc(false, 'Dormant'))).toBe('index-only');
        expect(defaultConsistency(pvc(false, 'Waiting'))).toBe('index-only');
    });
    it('a workload mount is still used when mounting is denied', () => {
        expect(defaultConsistency(pvc(false, 'NodeServing'))).toBeUndefined();
    });
    it('normal PVCs use the server default', () => {
        expect(defaultConsistency(pvc(true, 'Dormant'))).toBeUndefined();
    });
    it('label prefix is pvc-gateway.io', () => {
        expect(LABEL_PREFIX).toBe('pvc-gateway.io');
    });
});
