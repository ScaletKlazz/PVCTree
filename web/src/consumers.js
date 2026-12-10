import { tr } from './i18n.js';

export function podView(p) {
    if (p.terminating) return { label: tr('podTerminating'), tone: 'neutral' };
    if (p.phase === 'Running') return p.ready ? { label: tr('podRunning'), tone: 'success' } : { label: tr('podNotReady'), tone: 'warning' };
    if (p.phase === 'Pending') return { label: tr('podStarting'), tone: 'info' };
    return { label: tr('podUnknown'), tone: 'error' };
}

export function mountLabel(m) {
    let s = m.mountPath;
    if (m.subPath) s += ' ← ' + m.subPath;
    return s;
}

export function kindLabel(kind, apiVersion = '') {
    if (kind === 'Pod') return tr('standalonePod');
    if (kind === 'Job' && apiVersion.startsWith('batch.volcano.sh')) return 'Volcano Job';
    return kind;
}

export function summarize(tasks) {
    const pods = tasks.flatMap((t) => t.pods);
    return { tasks: tasks.length, pods: pods.length, running: pods.filter((p) => !p.terminating && p.phase === 'Running' && p.ready).length };
}

export function usageCount(tasks) {
    return (tasks || []).filter((t) => t.pods.some((p) => !p.terminating)).length;
}
