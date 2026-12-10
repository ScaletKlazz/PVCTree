// A folder upload is one entry in the task window, however many files it holds. Each file still uploads through the shared
// limiter (5 at a time) with its own UploadTask, but tasks are only created when a file gets a slot, and progress is folded
// into a few counters that the page renders at most every flushMs. 30,000 files stay cheap: no per-file reactive rows.
import { tr } from './i18n.js';

export function folderFailure(failed, key = 'folderFailed') {
    if (!failed?.length) return '';
    const paths = failed.slice(0, 3).map((item) => item.path).join(tr('listSeparator'));
    return tr(key, { count: failed.length, paths }) + (failed.length > 3 ? tr('moreFailures', { count: failed.length - 3 }) : '');
}

export class FolderUpload {
    // limiterFor(file) picks the pool per file (small files have their own); defaults to the one limiter
    constructor({ name, items, limiter, limiterFor = () => limiter, makeTask, now = () => performance.now(), flushMs = 250, onChange = () => {} }) {
        Object.assign(this, { name, limiter, limiterFor, makeTask, now, flushMs, onChange });
        this.files = items.map((it) => ({ ...it, state: 'queued', sent: 0, task: null, runner: null, error: '' }));
        this.count = this.files.length;
        this.total = this.files.reduce((s, f) => s + (f.file.size || 0), 0);
        this.state = 'queued';
        this.sent = 0;
        this.done = 0;
        this.failed = [];
        this.current = '';
        this.speed = null;
        this.dirty = false;
        this.timer = null;
        // the "task" the panel's pause button calls, like a single upload's
        this.task = { pause: () => this.pause(), cancel: () => this.cancel() };
    }

    start() {
        for (const f of this.files) if (f.state === 'queued') this.enqueue(f);
        this.recount();
    }

    enqueue(f) {
        f.state = 'queued';
        f.runner = { run: () => this.run(f) };
        this.limiterFor(f.file).add(f.runner);
    }

    run(f) {
        if (f.state === 'cancelled' || f.state === 'paused') return Promise.resolve();
        if (!f.task) {
            f.task = this.makeTask({
                path: f.path, file: f.file,
                onProgress: (s) => {
                    f.state = s.state;
                    f.sent = s.sent;
                    f.error = s.error ? s.error.message || s.error.code : '';
                    this.touch();
                },
            });
        }
        return f.task.start();
    }

    pause() {
        for (const f of this.files) {
            if (f.state === 'uploading') f.task.pause();
            else if (f.state === 'queued') { this.limiterFor(f.file).remove(f.runner); f.state = 'paused'; }
        }
        this.recount();
    }

    // continue paused files and retry failed ones
    resume() {
        for (const f of this.files) if (f.state === 'paused' || f.state === 'error') { f.error = ''; this.enqueue(f); }
        this.recount();
    }

    cancel() {
        for (const f of this.files) {
            if (f.state === 'done' || f.state === 'cancelled') continue;
            this.limiterFor(f.file).remove(f.runner);
            if (f.task) f.task.cancel();
            f.state = 'cancelled';
        }
        this.recount();
    }

    // progress events are frequent: count them up at most every flushMs
    touch() {
        this.dirty = true;
        if (this.flushMs <= 0) return this.recount();
        if (!this.timer) this.timer = setTimeout(() => { this.timer = null; this.recount(); }, this.flushMs);
    }

    flush() {
        clearTimeout(this.timer);
        this.timer = null;
        this.recount();
    }

    recount() {
        let sent = 0, done = 0, up = 0, queued = 0, paused = 0, cancelled = 0;
        const failed = [];
        let current = '';
        for (const f of this.files) {
            sent += f.state === 'done' ? f.file.size || 0 : f.sent;
            switch (f.state) {
                case 'done': done++; break;
                case 'uploading': up++; if (!current) current = f.path; break;
                case 'queued': queued++; break;
                case 'paused': paused++; break;
                case 'cancelled': cancelled++; break;
                case 'error': failed.push({ path: f.path, message: f.error }); break;
            }
        }
        this.sent = sent;
        this.done = done;
        this.failed = failed;
        this.current = current;
        this.state = up ? 'uploading' : queued ? 'queued' : paused ? 'paused' : failed.length ? 'error' : cancelled && !done ? 'cancelled' : cancelled ? 'cancelled' : 'done';
        this.dirty = false;
        this.onChange(this);
    }
}
