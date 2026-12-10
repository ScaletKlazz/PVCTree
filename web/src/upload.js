// Resumable chunked upload (docs/api.md "分片上传"). Each part carries its SHA-256;
// the server returns the whole-file hash on complete.
import { sha256Hex } from './rand.js';

export const DEFAULT_PART = 1024 * 1024; // matches the gateway default (PVCGW_CHUNK_SIZE); a route switch costs at most one part

export function planParts(size, partSize) {
    if (size === 0) return [{ n: 0, start: 0, end: 0 }];
    const out = [];
    for (let n = 0, s = 0; s < size; n++, s += partSize) out.push({ n, start: s, end: Math.min(s + partSize, size) });
    return out;
}


const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

export class UploadTask {
    constructor({ api, uid, path, file, partSize = DEFAULT_PART, concurrency = 3, retries = 3, backoff = (i) => 500 * 2 ** i, onProgress = () => {} }) {
        Object.assign(this, { api, uid, path, file, partSize, concurrency, retries, backoff, onProgress });
        this.state = 'queued'; // queued | uploading | paused | done | error | cancelled
        this.sent = 0; // confirmed parts + bytes of parts still in flight
        this.done = 0; // bytes of confirmed parts
        this.flight = new Map(); // part number -> bytes sent so far
        this.id = null;
        this.error = null;
        this.ctl = null;
    }

    emit() {
        this.onProgress({ state: this.state, sent: this.sent, total: this.file.size, error: this.error });
    }

    async start() {
        if (this.state === 'uploading' || this.state === 'done') return;
        this.state = 'uploading';
        this.error = null;
        this.ctl = new AbortController();
        const { signal } = this.ctl;
        this.emit();
        try {
            // Files that fit in one part go up in one request (no session, no complete): many small files are bound by round trips.
            if (!this.id && this.file.size <= this.partSize && this.api.putFile && !this.noPutFile) {
                if (await this.putWhole(signal)) { this.state = 'done'; return; }
                if (signal.aborted) return;
            }
            this.creating = !this.id;
            const sess = this.id ? await this.api.get(this.uid, this.id) : await this.api.create(this.uid, { path: this.path, size: this.file.size, partSize: this.partSize }).finally(() => { this.creating = false; });
            this.id = sess.uploadId;
            // The session's part size is authoritative: a session created by another page or an older build may differ.
            if (sess.partSize > 0) this.partSize = sess.partSize;
            const have = new Set(sess.parts || []);
            const parts = planParts(this.file.size, this.partSize);
            const todo = parts.filter((p) => !have.has(p.n));
            this.done = parts.filter((p) => have.has(p.n)).reduce((s, p) => s + p.end - p.start, 0);
            this.flight.clear();
            this.sent = this.done;
            this.emit();
            let i = 0;
            const worker = async () => {
                while (i < todo.length && !signal.aborted) await this.sendPart(todo[i++], signal);
            };
            await Promise.all(Array.from({ length: Math.min(this.concurrency, todo.length) }, worker));
            if (signal.aborted) return;
            await this.api.complete(this.uid, this.id);
            this.state = 'done';
        } catch (e) {
            if (signal.aborted) return;
            this.state = 'error';
            this.error = e;
        } finally {
            this.emit();
        }
    }

    async sendPart(p, signal) {
        const blob = this.file.slice(p.start, p.end);
        const sha = await sha256Hex(blob);
        // Route switches and rate limiting are expected during agent handover; retry them without
        // consuming the error budget (bounded so a stuck gateway still surfaces an error).
        const transient = (e) => e.code === 'route_changed' || e.code === 'waiting_for_mount' || e.status === 429;
        for (let attempt = 0, waits = 0; ; ) {
            try {
                await this.api.putPart(this.uid, this.id, p.n, blob, sha, signal, (n) => this.progress(p.n, Math.min(n, blob.size)));
                this.flight.delete(p.n);
                this.done += blob.size;
                this.recount();
                return;
            } catch (e) {
                // Bytes of a failed attempt were not stored; drop them so the bar goes back instead of double counting.
                this.flight.delete(p.n);
                this.recount();
                if (signal.aborted) return;
                if (transient(e) && waits < 30) {
                    await sleep(this.backoff(Math.min(waits++, 4)));
                    continue;
                }
                const clientError = e.status >= 400 && e.status < 500;
                if (clientError || attempt >= this.retries) throw e;
                await sleep(this.backoff(attempt++));
            }
        }
    }

    // true: uploaded; false: the gateway has no one-request endpoint (older build), use the session path.
    async putWhole(signal) {
        const blob = this.file;
        const sha = await sha256Hex(blob);
        const transient = (e) => e.code === 'route_changed' || e.code === 'waiting_for_mount' || e.status === 429;
        for (let attempt = 0, waits = 0; ; ) {
            if (signal.aborted) return false; // paused or cancelled while hashing or backing off: send nothing
            try {
                await this.api.putFile(this.uid, this.path, blob, sha, signal, (n) => this.progress(0, Math.min(n, blob.size)));
                this.flight.delete(0);
                this.done = blob.size;
                this.recount();
                return true;
            } catch (e) {
                this.flight.delete(0);
                this.recount();
                if (signal.aborted) return false;
                if (e.status === 404 && e.code !== 'not_found' || e.status === 405) { this.noPutFile = true; return false; }
                if (transient(e) && waits < 30) { await sleep(this.backoff(Math.min(waits++, 4))); continue; }
                const clientError = e.status >= 400 && e.status < 500;
                if (clientError || attempt >= this.retries) throw e;
                await sleep(this.backoff(attempt++));
            }
        }
    }

    progress(n, bytes) {
        this.flight.set(n, bytes);
        this.recount();
    }

    recount() {
        let s = this.done;
        for (const b of this.flight.values()) s += b;
        if (s === this.sent) return;
        this.sent = s;
        this.emit();
    }

    pause() {
        if (this.state !== 'uploading') return;
        this.state = 'paused';
        this.ctl.abort();
        this.emit();
    }

    async cancel() {
        const wasRunning = this.state === 'uploading';
        this.state = 'cancelled';
        this.ctl?.abort();
        this.emit();
        // a one-request upload has no session to abort; wait only for a session creation that is in flight
        while (!this.id && this.creating) await sleep(0);
        if (this.id) await this.api.abort(this.uid, this.id).catch(() => {});
    }
}
