import { beforeEach, describe, expect, it } from 'vitest';
import { targetOptions, defaultTarget } from './transfer.js';
import { setLanguage } from './i18n.js';

beforeEach(() => setLanguage('zh-CN'));

const pvc = (uid, o = {}) => ({ uid, name: uid, access: 'NodeServing', readOnly: false, policy: { read: true, write: true, mount: true }, ...o });

describe('transfer targets', () => {
    it('marks targets that cannot be written', () => {
        const opts = targetOptions([pvc('a'), pvc('ro', { readOnly: true }), pvc('nw', { policy: { read: true, write: false, mount: true } }), pvc('ub', { access: 'Unbound' }), pvc('del', { access: 'Deleting' })]);
        expect(opts.map((o) => o.disabledReason)).toEqual(['', '只读', '禁止写入', '未绑定', '删除中']);
    });

    it('defaults to the current PVC when it is writable', () => {
        expect(defaultTarget('a', targetOptions([pvc('b'), pvc('a')]))).toBe('a');
    });

    it('a read-only current PVC is never preselected: the first writable one is', () => {
        const opts = targetOptions([pvc('ro', { readOnly: true }), pvc('x', { policy: { read: true, write: false, mount: true } }), pvc('w')]);
        expect(defaultTarget('ro', opts)).toBe('w');
    });

    it('nothing writable: no preselection', () => {
        expect(defaultTarget('ro', targetOptions([pvc('ro', { readOnly: true })]))).toBe('');
    });
});
