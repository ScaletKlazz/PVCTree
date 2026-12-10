// Background refresh without re-rendering: merge server data into the existing reactive objects so
// Vue only patches the fields that changed. Selection, scroll position and open panels stay as they are.

const same = (a, b) => JSON.stringify(a) === JSON.stringify(b);

// mergeByKey updates list in place to match next (server order). Existing objects keep their identity.
// Returns whether anything changed.
export function mergeByKey(list, next, key) {
    const old = new Map(list.map((x) => [x[key], x]));
    let changed = list.length !== next.length;
    const out = next.map((n, i) => {
        const cur = old.get(n[key]);
        if (!cur) {
            changed = true;
            return n;
        }
        if (list[i] !== cur) changed = true;
        for (const k of Object.keys(cur)) {
            if (!(k in n)) {
                delete cur[k];
                changed = true;
            }
        }
        for (const [k, v] of Object.entries(n)) {
            if (!same(cur[k], v)) {
                cur[k] = v;
                changed = true;
            }
        }
        return cur;
    });
    if (changed) list.splice(0, list.length, ...out);
    return changed;
}

// Poller calls fn every interval ms, never overlapping, paused while the page is hidden.
export class Poller {
    constructor(fn, interval, { doc = globalThis.document } = {}) {
        Object.assign(this, { fn, interval, doc });
        this.timer = null;
        this.busy = false;
        this.stopped = true;
        this.onVis = () => {
            if (!this.doc.hidden) this.run();
        };
    }

    start() {
        this.stopped = false;
        this.doc?.addEventListener?.('visibilitychange', this.onVis);
        this.schedule();
    }

    stop() {
        this.stopped = true;
        clearTimeout(this.timer);
        this.doc?.removeEventListener?.('visibilitychange', this.onVis);
    }

    schedule() {
        clearTimeout(this.timer);
        if (!this.stopped) this.timer = setTimeout(() => this.run(), this.interval);
    }

    async run() {
        if (this.stopped || this.busy) return;
        if (this.doc?.hidden) return this.schedule();
        this.busy = true;
        try {
            await this.fn();
        } catch {
            // keep polling; the next tick retries
        } finally {
            this.busy = false;
            this.schedule();
        }
    }
}
