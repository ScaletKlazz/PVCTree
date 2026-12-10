// Upload speed: bytes per second over a sliding window, formatted with the same binary units as the sizes.
export function formatSpeed(bps) {
    if (!Number.isFinite(bps)) return '';
    let n = Math.max(0, bps);
    const u = ['B/s', 'KiB/s', 'MiB/s', 'GiB/s', 'TiB/s'];
    let i = 0;
    while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
    return `${i ? n.toFixed(n < 10 ? 1 : 0) : Math.round(n)} ${u[i]}`;
}

const MIN_SPAN = 500; // ms: shorter spans give wild numbers right after a start

export class SpeedMeter {
    constructor(window = 3000) {
        this.window = window;
        this.points = [];
    }

    sample(t, bytes) {
        const last = this.points.at(-1);
        if (last && bytes < last.b) this.points = []; // rollback of a failed part: start over
        this.points.push({ t, b: bytes });
        while (this.points.length > 2 && t - this.points[1].t >= this.window) this.points.shift();
    }

    // bytes/s, or null while there is not enough history
    rate(now) {
        if (this.points.length < 2) return null;
        const a = this.points[0];
        const b = this.points.at(-1);
        const span = Math.max(now, b.t) - a.t;
        if (span < MIN_SPAN) return null;
        const r = ((b.b - a.b) * 1000) / span;
        return r >= 100 ? Math.round(r) : Math.round(r * 10) / 10;
    }

    reset() {
        this.points = [];
    }
}

// Remaining seconds. A folder upload measures files per second, which already includes the per-file round trips that
// dominate small files, so it is used when known; single files (and folders before the first files finish) use bytes.
export function etaSeconds(t) {
    if (t.fileRate > 0 && t.count) return Math.round((t.count - t.done) / t.fileRate);
    return t.speed > 0 ? Math.round((t.total - t.sent) / t.speed) : null;
}
