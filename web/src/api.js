import { uuid } from './rand.js';

// Client for the pvc-gateway REST API; contract in docs/api.md.
const BASE = '/api/v1/pvc-files';
const TOKEN_KEY = 'pvcgw.token';

export class ApiError extends Error {
    constructor(status, code, message) {
        super(message || code);
        this.status = status;
        this.code = code;
    }
}

export const token = {
    get: () => sessionStorage.getItem(TOKEN_KEY) || '',
    set: (t) => sessionStorage.setItem(TOKEN_KEY, t),
    clear: () => sessionStorage.removeItem(TOKEN_KEY),
};
export const onUnauthorized = { handler: () => {} };

const idem = () => uuid();

// Writes wait at most this long for an answer; past it the outcome is reported as unknown, not failed.
export const WRITE_TIMEOUT_MS = 120_000;

async function call(path, { method = 'GET', query, body, raw, headers, signal, timeoutMs } = {}) {
    const qs = query ? '?' + new URLSearchParams(Object.entries(query).filter(([, v]) => v !== undefined && v !== '')) : '';
    const h = { Authorization: 'Bearer ' + token.get(), ...headers };
    if (body !== undefined) h['Content-Type'] = 'application/json';
    const ctl = new AbortController();
    let timedOut = false;
    const timer = timeoutMs ? setTimeout(() => { timedOut = true; ctl.abort(); }, timeoutMs) : null;
    if (signal) signal.addEventListener('abort', () => ctl.abort(), { once: true });
    let res;
    try {
        res = await fetch(BASE + path + qs, { method, headers: h, body: raw ?? (body !== undefined ? JSON.stringify(body) : undefined), signal: ctl.signal });
    } catch (e) {
        if (timedOut) throw new ApiError(0, 'client_timeout');
        if (signal?.aborted) throw e;
        throw new ApiError(0, 'network');
    } finally {
        clearTimeout(timer);
    }
    if (!res.ok) {
        const e = await res.json().catch(() => ({}));
        if (res.status === 401) onUnauthorized.handler();
        throw new ApiError(res.status, e.code || String(res.status), e.message);
    }
    return res.status === 204 ? null : res.json();
}

export const listPvcs = () => call('/pvcs');
export const consumers = (uid) => call(`/${uid}/consumers`);
export const listFiles = (uid, { path, cursor, limit = 200, consistency }) => call(`/${uid}/files`, { query: { path, cursor, limit, consistency } });
export const search = (uid, path, q) => call(`/${uid}/index/search`, { query: { path, q, limit: 200 } });
// Batch: create many directories (and their parents) in one call; existing ones are fine. Returns {created, existed, failed}.
export const mkdirs = (uid, paths, key = idem()) => call(`/${uid}/mkdirs`, { method: 'POST', body: { paths }, headers: { 'Idempotency-Key': key }, timeoutMs: WRITE_TIMEOUT_MS });
export const mkdir = (uid, path, key = idem(), opt = {}) => call(`/${uid}/mkdir`, { method: 'POST', body: { path }, headers: { 'Idempotency-Key': key }, timeoutMs: opt.timeoutMs ?? WRITE_TIMEOUT_MS });
export const rename = (uid, from, to, key = idem(), opt = {}) => call(`/${uid}/rename`, { method: 'POST', body: { from, to }, headers: { 'Idempotency-Key': key }, timeoutMs: opt.timeoutMs ?? WRITE_TIMEOUT_MS });
export const removeFile = (uid, path, key = idem(), opt = {}) => call(`/${uid}/files`, { method: 'DELETE', query: { path, recursive: 'true' }, headers: { 'Idempotency-Key': key }, timeoutMs: opt.timeoutMs ?? WRITE_TIMEOUT_MS });

// The gateway signs a short-lived URL; the browser then streams the file itself
// (no Authorization header needed, nothing buffered in page memory).
export async function download(uid, path, name) {
    const { url } = await call(`/${uid}/download-url`, { method: 'POST', body: { path } });
    const a = document.createElement('a');
    a.href = url;
    a.download = name;
    a.click();
}

// fetch() cannot report request-body progress in browsers, so part uploads use XMLHttpRequest and its
// upload.onprogress. Errors map exactly like call(): ApiError(status, code), network -> status 0.
function sendWithProgress(path, blob, headers, signal, onSent = () => {}) {
    return new Promise((resolve, reject) => {
        const x = new XMLHttpRequest();
        x.open('PUT', BASE + path);
        x.setRequestHeader('Authorization', 'Bearer ' + token.get());
        for (const [k, v] of Object.entries(headers)) x.setRequestHeader(k, v);
        x.upload.onprogress = (e) => e.lengthComputable && onSent(e.loaded);
        const onAbort = () => x.abort();
        signal?.addEventListener('abort', onAbort, { once: true });
        const done = () => signal?.removeEventListener('abort', onAbort);
        x.onload = () => {
            done();
            if (x.status >= 200 && x.status < 300) return resolve(undefined);
            let b = {};
            try { b = JSON.parse(x.responseText || '{}'); } catch { /* not JSON */ }
            if (x.status === 401) onUnauthorized.handler();
            reject(new ApiError(x.status, b.code || 'http_' + x.status, b.message));
        };
        x.onerror = () => { done(); reject(new ApiError(0, 'network')); };
        x.onabort = () => { done(); reject(new DOMException('aborted', 'AbortError')); };
        if (signal?.aborted) return x.abort();
        x.send(blob);
    });
}

export const uploads = {
    create: (uid, { path, size, partSize }) => call(`/${uid}/uploads`, { method: 'POST', body: { path, size, partSize }, headers: { 'Idempotency-Key': idem() } }),
    get: (uid, id) => call(`/${uid}/uploads/${id}`),
    putPart: (uid, id, n, blob, sha, signal, onSent) => sendWithProgress(`/${uid}/uploads/${id}/parts/${n}`, blob, { 'X-Content-SHA256': sha, 'Content-Type': 'application/octet-stream' }, signal, onSent),
    // a whole file of at most one part in one request (no session); 404/405 from an older gateway → caller falls back
    putFile: (uid, path, blob, sha, signal, onSent) => sendWithProgress(`/${uid}/file?path=${encodeURIComponent(path)}`, blob, { 'X-Content-SHA256': sha, 'Content-Type': 'application/octet-stream' }, signal, onSent),
    complete: (uid, id) => call(`/${uid}/uploads/${id}/complete`, { method: 'POST', headers: { 'Idempotency-Key': idem() } }),
    abort: (uid, id) => call(`/${uid}/uploads/${id}`, { method: 'DELETE' }),
};

// Move / copy / recursive chmod run as server-side jobs (docs/design-move-copy-chmod.md §6).
export const jobs = {
    create: (uid, { kind, paths, dst, conflict }, key = idem()) => call(`/${uid}/jobs`, { method: 'POST', body: { kind, paths, dst, conflict }, headers: { 'Idempotency-Key': key }, timeoutMs: WRITE_TIMEOUT_MS }),
    get: (j) => call(`/${j.uid}/jobs/${j.id}`),
    cancel: (j) => call(`/${j.uid}/jobs/${j.id}`, { method: 'DELETE' }),
};
// Non-recursive returns the updated entries; recursive returns a job.
export const chmod = (uid, { paths, mode, uid: owner, gid, recursive }, key = idem()) =>
    call(`/${uid}/chmod`, { method: 'POST', body: { paths, mode, uid: owner, gid, recursive }, headers: { 'Idempotency-Key': key }, timeoutMs: WRITE_TIMEOUT_MS });
