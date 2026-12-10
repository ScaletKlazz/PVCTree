// Target choices for "移动到 / 复制到".
import { can } from './policy.js';
import { tr } from './i18n.js';

export function targetOptions(pvcs) {
    return pvcs.map((p) => ({
        ...p,
        disabledReason: !can(p, 'write') ? tr(p.readOnly ? 'readOnly' : 'writeBlocked') : p.access === 'Unbound' ? tr('unbound') : p.access === 'Deleting' ? tr('deleting') : '',
    }));
}

// The current PVC when it can take the files, otherwise the first one that can; '' when none can.
export function defaultTarget(srcUid, options) {
    const ok = options.filter((o) => !o.disabledReason);
    return (ok.find((o) => o.uid === srcUid) || ok[0])?.uid || '';
}
