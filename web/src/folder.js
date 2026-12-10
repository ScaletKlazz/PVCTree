// Folder upload: turn the browser's file list (each with a path relative to the chosen folder) into the directories to
// create and the files to upload. Pure, so the tricky parts (conflicts, junk, path tricks) are tested without a browser.
import { conflictName } from './perm.js';

const JUNK = new Set(['.DS_Store', 'Thumbs.db', 'desktop.ini', 'ehthumbs.db']);
const JUNK_DIRS = new Set(['__MACOSX']);

export function isJunk(name) {
    return JUNK.has(name) || name.startsWith('._'); // "._x": macOS resource forks
}

const join = (base, rel) => (base === '/' ? '' : base) + '/' + rel;

// files: [{ name, size, relPath }]; taken: names already in the target directory; conflict: rename | skip | overwrite.
export function planFolderUpload(target, files, { taken = new Set(), conflict = 'rename' } = {}) {
    const dirs = new Set();
    const out = [];
    const roots = [];
    const renamed = {};
    const skippedRoots = [];
    const used = new Set(taken);
    let skipped = 0;
    let bytes = 0;
    const rootName = new Map(); // original top-level name -> name used at the target (or null = skip)
    for (const file of files) {
        const parts = String(file.relPath || file.name).split('/').filter((p) => p && p !== '.');
        if (parts.some((p) => p === '..')) continue; // a crafted drop must not climb out of the target
        if (isJunk(parts.at(-1)) || parts.some((p) => JUNK_DIRS.has(p))) { skipped++; continue; }
        const root = parts[0];
        if (!rootName.has(root)) {
            roots.push(root);
            let name = root;
            if (parts.length > 1 && taken.has(root)) {
                if (conflict === 'skip') name = null;
                else if (conflict === 'rename') { name = conflictName(root, used); renamed[root] = name; }
            }
            if (name === null) skippedRoots.push(root);
            else used.add(name);
            rootName.set(root, name);
        }
        const name = rootName.get(root);
        if (name === null) continue;
        parts[0] = name;
        for (let i = 1; i < parts.length; i++) dirs.add(join(target, parts.slice(0, i).join('/')));
        out.push({ file, path: join(target, parts.join('/')) });
        bytes += file.size || 0;
    }
    // parents before children: sorting by depth then name keeps creation order valid
    const ordered = [...dirs].sort((a, b) => a.split('/').length - b.split('/').length || (a < b ? -1 : 1));
    return { dirs: ordered, files: out, roots, renamed, skippedRoots, skipped, bytes };
}

// Walk a drag-and-drop DataTransfer: folders arrive as entries, not files. Returns File objects with relPath set.
// Every entry.file() is an async round trip into the browser's file layer (~ms each); reading them one at a time made a
// 30,000-file folder take minutes. Directory listings and file reads run `parallel` at a time instead.
export async function filesFromDrop(items, { parallel = 64, onProgress = () => {} } = {}) {
    const out = [];
    const readAll = (reader) => new Promise((resolve, reject) => {
        const acc = [];
        const next = () => reader.readEntries((batch) => (batch.length ? (acc.push(...batch), next()) : resolve(acc)), reject);
        next();
    });
    let found = 0, last = 0, active = 0, failed = null;
    const pending = [...items].map((it) => it.webkitGetAsEntry?.()).filter(Boolean).map((e) => [e, '']);
    await new Promise((done) => {
        // start entries while slots are free; finish when nothing is pending and nothing is running
        const pump = () => {
            while (active < parallel && pending.length && !failed) {
                const [entry, prefix] = pending.shift();
                active++;
                const job = entry.isFile
                    ? new Promise((ok, ko) => entry.file(ok, ko)).then((file) => {
                        out.push(Object.assign(file, { relPath: prefix + file.name }));
                        if (++found - last >= 500) { last = found; onProgress(found); }
                    })
                    : entry.isDirectory
                        ? readAll(entry.createReader()).then((cs) => { for (const c of cs) pending.push([c, prefix + entry.name + '/']); })
                        : Promise.resolve();
                job.catch((err) => { failed = err; }).finally(() => { active--; pump(); });
            }
            if (!active && (!pending.length || failed)) done();
        };
        pump();
    });
    if (failed) throw failed;
    onProgress(found);
    return out;
}

// Directories that have no child in the list. Creating them (with parents) creates the whole tree.
export function leafDirs(dirs) {
    const set = new Set(dirs);
    const hasChild = new Set();
    for (const d of dirs) {
        const parent = d.slice(0, d.lastIndexOf('/')) || '/';
        if (set.has(parent)) hasChild.add(parent);
    }
    return dirs.filter((d) => !hasChild.has(d));
}

export function batches(xs, n) {
    const out = [];
    for (let i = 0; i < xs.length; i += n) out.push(xs.slice(i, i + n));
    return out;
}

export const MKDIRS_BATCH = 2000; // = agent.MaxMkdirs

// Same result as planFolderUpload, but yields to the page every `slice` files so a 30,000-file folder never blocks input.
export async function planFolderUploadAsync(target, files, opts = {}, { slice = 2000, onProgress = () => {} } = {}) {
    const parts = [];
    for (let i = 0; i < files.length; i += slice) {
        parts.push(files.slice(i, i + slice));
    }
    // roots and conflicts must be decided over all files: plan the first file of every root up front
    const seen = new Set();
    const heads = files.filter((x) => { const r = String(x.relPath || x.name).split('/')[0]; if (seen.has(r)) return false; seen.add(r); return true; });
    const head = planFolderUpload(target, heads, opts);
    const fixed = { ...opts, taken: opts.taken || new Set() };
    const out = { dirs: new Set(), files: [], roots: head.roots, renamed: head.renamed, skippedRoots: head.skippedRoots, skipped: 0, bytes: 0 };
    let done = 0;
    for (const p of parts) {
        // rewrite each part's roots exactly like the head plan decided, then plan the part without conflicts
        const mapped = [];
        for (const x of p) {
            const rel = String(x.relPath || x.name);
            const r = rel.split('/')[0];
            const to = head.renamed[r] || r;
            mapped.push({ ...x, relPath: to + rel.slice(r.length) });
        }
        // skipped roots: let the slice skip them with the same rule (taken + skip), so junk counts match the sync plan
        const skipTaken = new Set(head.skippedRoots);
        const sub = planFolderUpload(target, mapped, { ...fixed, taken: skipTaken, conflict: skipTaken.size ? 'skip' : 'overwrite' });
        for (const d of sub.dirs) out.dirs.add(d);
        for (const x of sub.files) out.files.push(x);
        out.skipped += sub.skipped;
        out.bytes += sub.bytes;
        done += p.length;
        onProgress(done, files.length);
        await new Promise((r) => setTimeout(r, 0));
    }
    const dirs = [...out.dirs].sort((a, b) => a.split('/').length - b.split('/').length || (a < b ? -1 : 1));
    return { ...out, dirs };
}
