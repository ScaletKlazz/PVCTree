// Caps how many files upload at once; the rest wait in order. Each file already sends up to 3 parts in parallel,
// so 5 files means at most 15 part requests from one page.
export const MAX_UPLOADS = 5;
// Files of one part are latency-bound (one request each) and cheap for the agent: they get their own wider pool, so a folder of
// tiny files neither crawls at 5 at a time nor holds up big files. The gateway's per-PVC transfer cap still applies (429 → retry).
export const MAX_SMALL_UPLOADS = 20;

export function limiterFor(size, partSize, { big, small }) {
    return size <= partSize ? small : big;
}

export class Limiter {
    constructor(max = MAX_UPLOADS) {
        this.max = max;
        this.queue = [];
        this.running = new Set();
    }

    get active() {
        return this.running.size;
    }

    waiting(t) {
        return this.queue.includes(t);
    }

    add(t) {
        if (this.running.has(t) || this.queue.includes(t)) return;
        this.queue.push(t);
        this.pump();
    }

    remove(t) {
        this.queue = this.queue.filter((x) => x !== t);
    }

    pump() {
        while (this.running.size < this.max && this.queue.length) {
            const t = this.queue.shift();
            this.running.add(t);
            Promise.resolve()
                .then(() => t.run())
                .catch(() => {}) // the task reports its own error; the slot must be freed either way
                .finally(() => {
                    this.running.delete(t);
                    this.pump();
                });
        }
    }
}
