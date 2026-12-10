// One-line summary for the collapsed task window: what is running, how far uploads are, what needs attention.
import { tr } from './i18n.js';

const KIND = { mkdir: 'newDir', rename: 'rename', delete: 'delete', move: 'move', copy: 'copy', chmod: 'changePermissions' };
export const operationLabel = (kind) => tr(KIND[kind] || 'operation');

export function taskSummary(tasks = [], ops = []) {
    const uploading = tasks.filter((t) => t.state === 'uploading' || t.state === 'queued' || t.state === 'preparing');
    const running = ops.filter((o) => o.state === 'running');
    const failed = tasks.filter((t) => t.state === 'error').length + ops.filter((o) => o.state === 'error' || o.state === 'unknown').length;
    const paused = tasks.filter((t) => t.state === 'paused').length;
    const done = tasks.filter((t) => t.state === 'done').length + ops.filter((o) => o.state === 'done').length;
    const visible = tasks.length + ops.length > 0;

    const sent = uploading.reduce((s, t) => s + t.sent, 0);
    const total = uploading.reduce((s, t) => s + t.total, 0);
    const pct = uploading.length ? (total ? Math.min(100, Math.round((sent / total) * 100)) : 0) : done && !running.length ? 100 : 0;

    const parts = [];
    if (uploading.length) parts.push(tr('activeUploads', { count: uploading.length, pct }));
    if (running.length) parts.push(tr('activeOps', { count: running.length }));
    if (failed) parts.push(tr('attentionCount', { count: failed }));
    if (!parts.length && paused) parts.push(tr('pausedCount', { count: paused }));
    if (!parts.length && done) parts.push(tr('finishedCount', { count: done }));
    const cancelled = tasks.filter((t) => t.state === 'cancelled').length;
    if (!parts.length && cancelled) parts.push(tr('cancelledCount', { count: cancelled }));

    const first = uploading[0] ? uploading[0].name : running[0] ? `${operationLabel(running[0].kind)} ${running[0].name}`.trim() : '';
    const tone = failed ? 'attention' : uploading.length || running.length ? 'active' : done && !paused ? 'done' : 'idle';
    return { visible, text: parts.join(' · '), pct, indeterminate: !uploading.length && running.length > 0, tone, current: first };
}
