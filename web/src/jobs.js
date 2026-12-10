// Server-side jobs (move / copy / recursive chmod): the gateway runs them, the page only polls and shows progress.
import { tr } from './i18n.js';

const TERMINAL = new Set(['done', 'failed', 'cancelled']);

export function jobView(j) {
    const scanning = j.state === 'scanning';
    const pct = scanning ? 0 : j.bytes > 0 ? Math.min(100, Math.round((j.bytesDone / j.bytes) * 100)) : j.files > 0 ? Math.round((j.filesDone / j.files) * 100) : 0;
    const failed = (j.failed || []).length;
    const label = tr(({ scanning: 'scanning', running: 'running', cancelled: 'cancelled', failed: 'failed' })[j.state] || (failed ? 'partialFailure' : 'done'));
    const parts = [tr('filesProgress', { done: j.filesDone, total: j.files })];
    if (j.skipped) parts.push(tr('skippedCount', { count: j.skipped }));
    if (failed) parts.push(tr('failedCount', { count: failed }));
    return { pct, indeterminate: scanning, label, summary: parts.join(' · '), terminal: TERMINAL.has(j.state) };
}

export class JobTask {
    constructor({ api, job, interval = 1000, onChange = () => {} }) {
        Object.assign(this, { api, job, interval, onChange });
        this.timer = null;
        this.stopped = false;
    }

    start() {
        this.stopped = false;
        this.schedule();
    }

    schedule() {
        clearTimeout(this.timer);
        if (!this.stopped && !TERMINAL.has(this.job.state)) this.timer = setTimeout(() => this.poll(), this.interval);
    }

    async poll() {
        try {
            this.job = await this.api.get(this.job);
            this.onChange(this.job);
        } catch {
            // transient: try again on the next tick
        }
        this.schedule();
    }

    async cancel() {
        this.stopped = true;
        clearTimeout(this.timer);
        this.job = await this.api.cancel(this.job);
        this.onChange(this.job);
    }
}
