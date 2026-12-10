// Tracks one short file operation (mkdir / rename / delete). These are single atomic requests,
// so progress is a stage, not a percentage. "unknown" means no answer came back: the operation
// may already have run, so a retry must reuse the same idempotency key.
import { uuid } from './rand.js';

export const SLOW_AFTER_MS = 3000;

export class OpTask {
    constructor({ kind, name, detail = '', run, onChange = () => {}, slowAfter = SLOW_AFTER_MS, now = () => Date.now() }) {
        Object.assign(this, { kind, name, detail, run, onChange, slowAfter, now });
        this.id = uuid();
        this.key = uuid(); // idempotency key, stable across retries
        this.state = 'queued'; // queued | running | done | error | unknown
        this.slow = false;
        this.error = null;
        this.startedAt = 0;
        this.endedAt = 0;
        this.attempts = 0;
    }

    get elapsed() {
        if (!this.startedAt) return 0;
        return (this.endedAt || this.now()) - this.startedAt;
    }

    get retryable() {
        return this.state === 'unknown' || (this.state === 'error' && this.error?.status >= 500);
    }

    emit() {
        this.onChange(this);
    }

    async start() {
        if (this.state === 'running' || this.state === 'done') return;
        this.state = 'running';
        this.slow = false;
        this.error = null;
        this.startedAt = this.now();
        this.endedAt = 0;
        this.attempts++;
        this.emit();
        const timer = setTimeout(() => {
            if (this.state === 'running') {
                this.slow = true;
                this.emit();
            }
        }, this.slowAfter);
        try {
            await this.run(this.key);
            this.state = 'done';
        } catch (e) {
            this.error = e;
            this.state = e && e.status > 0 ? 'error' : 'unknown';
        } finally {
            clearTimeout(timer);
            this.endedAt = this.now();
            this.emit();
        }
    }

    retry() {
        return this.retryable ? this.start() : Promise.resolve();
    }
}

// One-shot operations are noise once they succeed: drop them from the task panel after a short look.
// Failed, unknown and running operations stay until the user acts on them.
export const DONE_LINGER_MS = 5000;

export function removeWhenDone(item, remove, ms = DONE_LINGER_MS) {
    if (item.state !== 'done') return;
    setTimeout(() => {
        if (item.state === 'done') remove();
    }, ms);
}
