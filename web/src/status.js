import { tr } from './i18n.js';

// Access states describe the gateway's access route, independently of workload usage.
const view = (label, tone, hint) => ({
    get label() { return tr(label); },
    tone,
    get hint() { return hint ? tr(hint) : undefined; },
});

export const accessView = {
    NodeServing: view('connected', 'success', 'nodeServingHint'),
    AgentServing: view('connected', 'success', 'agentServingHint'),
    Switching: view('switching', 'info', 'switchingHint'),
    AgentStarting: view('connecting', 'info', 'agentStartingHint'),
    Waiting: view('waiting', 'info', 'waitingHint'),
    Dormant: view('offline', 'neutral', 'writeOffline'),
    Unbound: view('unbound', 'neutral', 'unboundHint'),
    Draining: view('draining', 'neutral', 'drainingHint'),
    Unavailable: view('unavailable', 'error', 'unavailableHint'),
    Deleting: view('deleting', 'error', 'accessRevoked'),
};

export const indexView = {
    Uninitialized: view('indexUninitialized', 'neutral', 'indexUninitializedHint'),
    Partial: view('indexPartial', 'warning'),
    Ready: view('indexReady', 'success'),
    Stale: view('indexStale', 'warning'),
    Evicted: view('indexEvicted', 'neutral'),
    Tombstoned: view('indexRevoked', 'error'),
};

export function formatBytes(n) {
    if (n == null) return '—';
    const u = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
    let i = 0;
    while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
    return `${i ? n.toFixed(n < 10 ? 1 : 0) : n} ${u[i]}`;
}

export function formatTime(unix) {
    if (!unix) return '—';
    const d = new Date(unix * 1000);
    const p = (x) => String(x).padStart(2, '0');
    return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`;
}

export function relativeTime(iso, now = Date.now()) {
    if (!iso) return '';
    const s = Math.round((now - Date.parse(iso)) / 1000);
    if (s < 60) return tr('justNow');
    if (s < 3600) return tr('minutesAgo', { count: Math.floor(s / 60) });
    if (s < 86400) return tr('hoursAgo', { count: Math.floor(s / 3600) });
    return tr('daysAgo', { count: Math.floor(s / 86400) });
}

export const joinPath = (a, b) => (a === '/' ? '/' + b : a + '/' + b);
export const parentPath = (p) => p.slice(0, p.lastIndexOf('/')) || '/';

// One-line description of where the listing came from; never presents index data as live.
export function banner(pg, connecting = false) {
    if (!pg || pg.status !== 'OK') return { tone: 'neutral', lead: '', meta: [] };
    const meta = [tr(pg.coverage === 'Partial' ? 'partialIndex' : 'fullIndex')];
    if (pg.scannedAt) meta.push(tr('lastUpdated', { time: relativeTime(pg.scannedAt) }));
    if (!pg.filesystemAvailable) return { tone: connecting ? 'info' : 'warning', lead: tr(connecting ? 'indexWhileConnecting' : 'indexWhileOffline'), meta };
    if (pg.freshness === 'Stale') return { tone: 'warning', lead: tr('staleIndex'), meta };
    return { tone: 'neutral', lead: tr(pg.source === 'live' ? 'liveListing' : 'indexedListing'), meta };
}
