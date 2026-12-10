import { bench, describe } from 'vitest';
import { sha256Hex } from './rand.js';
import { mergeByKey } from './refresh.js';
import { planParts } from './upload.js';
import { taskSummary } from './taskSummary.js';
import { SpeedMeter, formatSpeed } from './speed.js';

// Per 1 MiB part: hashing dominates upload CPU in the browser. Plain-HTTP pages have no crypto.subtle and use the JS fallback.
const part = new Blob([new Uint8Array(1024 * 1024)]);
describe('per part', () => {
    bench('sha256Hex 1 MiB', async () => { await sha256Hex(part); }, { iterations: 20 });
    bench('planParts 100 GiB file', () => { planParts(100 * 1024 ** 3, 1024 * 1024); });
});

// Every 30 s per open page: merge a fresh PVC list into the reactive one.
const pvcs = (n, gen) => Array.from({ length: n }, (_, i) => ({ uid: 'u' + i, name: 'pvc-' + i, access: gen % 2 ? 'NodeServing' : 'Dormant', index: 'Ready', capacity: i }));
describe('refresh', () => {
    bench('mergeByKey 1000 PVCs', () => { const cur = pvcs(1000, 0); mergeByKey(cur, pvcs(1000, 1), 'uid'); });
});

// Every progress event of every upload re-renders the summary pill and the speed line.
const tasks = Array.from({ length: 50 }, (_, i) => ({ state: i < 5 ? 'uploading' : i < 20 ? 'queued' : 'done', sent: i * 1000, total: 1e6, name: 'f' + i }));
describe('task panel', () => {
    bench('taskSummary 50 uploads', () => { taskSummary(tasks, []); });
    const m = new SpeedMeter();
    let t = 0;
    bench('SpeedMeter sample+rate', () => { t += 50; m.sample(t, t * 1000); m.rate(t); });
    bench('formatSpeed', () => { formatSpeed(123456789); });
});
