import { tr } from './i18n.js';

export const LABEL_PREFIX = 'pvc-gateway.io';

// PVC policy labels (docs/pvc-policy-labels.md). The server enforces them; the UI only
// explains them and disables actions that would be rejected.

export function policyOf(pvc) {
    return { mount: true, read: true, write: true, invalid: [], ...(pvc.policy || {}) };
}

export function can(pvc, op) {
    const p = policyOf(pvc);
    if (op === 'read') return p.read;
    if (op === 'write') return p.read && p.write && !pvc.readOnly;
    if (op === 'mount') return p.mount;
    return false;
}

export function policyNote(pvc) {
    const p = policyOf(pvc);
    const bad = p.invalid?.length ? tr('policyInvalid', { labels: p.invalid.join(tr('listSeparator')) }) : '';
    if (!p.read) return { tone: 'error', text: tr('policyRead') + bad, short: tr('readBlocked') };
    if (!p.write) return { tone: 'warning', text: tr('policyWrite') + bad, short: tr('writeBlocked') };
    if (!p.mount) return { tone: 'info', text: tr('policyMount') + bad, short: tr('mountBlocked') };
    return null;
}

const LIVE = new Set(['NodeServing', 'AgentServing', 'Switching']);

// A mount-denied PVC without a live channel can only show its index; asking for live data would just be refused.
export function defaultConsistency(pvc) {
    return !policyOf(pvc).mount && !LIVE.has(pvc.access) ? 'index-only' : undefined;
}
