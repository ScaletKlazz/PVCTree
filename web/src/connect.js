// Automatic connection to a PVC. Opening a directory shows the index right away; if the component's
// access channel is not up, this loop asks for live data (which starts the per-PVC agent on the server)
// and keeps asking until the agent serves, so the user never has to press a "connect" button.
import { policyOf } from './policy.js';

const NO_CONNECT = new Set(['Unavailable', 'Deleting', 'Unbound']);
const STILL_STARTING = new Set(['waiting_for_mount', 'route_changed', 'too_many_transfers']);

export function needsConnect(pvc, page) {
    if (!pvc || NO_CONNECT.has(pvc.access)) return false;
    const p = policyOf(pvc);
    if (!p.read || !p.mount) return false;
    return !(page?.status === 'OK' && page.filesystemAvailable);
}

const sleep = (ms, signal) => new Promise((res) => {
    const t = setTimeout(res, ms);
    signal?.addEventListener('abort', () => { clearTimeout(t); res(); }, { once: true });
});

export async function connect({ fetchLive, onState = () => {}, signal, deadlineMs = 180_000, now = () => Date.now() }) {
    const end = now() + deadlineMs;
    onState('connecting');
    for (let attempt = 0; ; attempt++) {
        if (signal?.aborted) return { ok: false, cancelled: true };
        try {
            const page = await fetchLive();
            if (signal?.aborted) return { ok: false, cancelled: true };
            if (page?.status === 'OK' && page.filesystemAvailable) {
                onState('connected');
                return { ok: true, page };
            }
        } catch (e) {
            if (signal?.aborted) return { ok: false, cancelled: true };
            if (!(STILL_STARTING.has(e?.code) || e?.status === 429)) {
                onState('failed');
                return { ok: false, error: e };
            }
        }
        if (now() >= end) {
            onState('failed');
            return { ok: false, error: { status: 0, code: 'connect_timeout' } };
        }
        await sleep(Math.min(1000 * (attempt + 1), 5000), signal);
    }
}
