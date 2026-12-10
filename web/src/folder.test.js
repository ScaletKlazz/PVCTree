import { describe, expect, it } from 'vitest';
import { planFolderUpload, planFolderUploadAsync, isJunk, leafDirs, batches, filesFromDrop } from './folder.js';

// What <input webkitdirectory> and the drag-and-drop walker give us: File-like objects with a relative path.
const f = (rel, size = 1) => ({ name: rel.split('/').pop(), size, relPath: rel });

describe('planFolderUpload', () => {
    it('creates every directory once, parents before children, and maps files under the target dir', () => {
        const p = planFolderUpload('/data', [f('ds/a.txt'), f('ds/sub/b.txt'), f('ds/sub/deep/c.txt'), f('ds/sub/d.txt')]);
        expect(p.dirs).toEqual(['/data/ds', '/data/ds/sub', '/data/ds/sub/deep']);
        expect(p.files.map((x) => x.path)).toEqual(['/data/ds/a.txt', '/data/ds/sub/b.txt', '/data/ds/sub/deep/c.txt', '/data/ds/sub/d.txt']);
        expect(p.roots).toEqual(['ds']);
        expect(p.bytes).toBe(4);
    });

    it('works at the volume root', () => {
        const p = planFolderUpload('/', [f('ds/a.txt')]);
        expect(p.dirs).toEqual(['/ds']);
        expect(p.files[0].path).toBe('/ds/a.txt');
    });

    it('skips OS junk and reports how many were skipped', () => {
        const p = planFolderUpload('/', [f('ds/.DS_Store'), f('ds/Thumbs.db'), f('ds/__MACOSX/x'), f('ds/desktop.ini'), f('ds/ok.txt'), f('ds/._ok.txt')]);
        expect(p.files.map((x) => x.path)).toEqual(['/ds/ok.txt']);
        expect(p.skipped).toBe(5);
        expect(p.dirs).toEqual(['/ds']); // __MACOSX is not created
    });

    it('keeps ordinary dotfiles (only known junk is dropped)', () => {
        expect(planFolderUpload('/', [f('ds/.gitignore'), f('ds/.env')]).files.length).toBe(2);
    });

    it('several top-level folders dropped at once', () => {
        expect(planFolderUpload('/', [f('a/x'), f('b/y')]).roots).toEqual(['a', 'b']);
    });

    it('renames a top-level folder that already exists (default), skips or merges on request', () => {
        const files = [f('ds/a.txt'), f('ds/sub/b.txt')];
        const taken = new Set(['ds', 'ds (1)']);
        const r = planFolderUpload('/', files, { taken, conflict: 'rename' });
        expect(r.dirs).toEqual(['/ds (2)', '/ds (2)/sub']);
        expect(r.files.map((x) => x.path)).toEqual(['/ds (2)/a.txt', '/ds (2)/sub/b.txt']);
        expect(r.renamed).toEqual({ ds: 'ds (2)' });
        const s = planFolderUpload('/', files, { taken, conflict: 'skip' });
        expect(s.files).toEqual([]);
        expect(s.skippedRoots).toEqual(['ds']);
        const o = planFolderUpload('/', files, { taken, conflict: 'overwrite' });
        expect(o.dirs).toEqual(['/ds', '/ds/sub']); // existing directories are reused (mkdir "exists" is fine)
        expect(o.files[0].path).toBe('/ds/a.txt');
    });

    it('rejects path tricks from a crafted drop', () => {
        expect(planFolderUpload('/', [f('ds/../../etc/passwd'), f('ds/./ok.txt')]).files.map((x) => x.path)).toEqual(['/ds/ok.txt']);
    });

    it('isJunk', () => {
        for (const n of ['.DS_Store', 'Thumbs.db', 'desktop.ini', '._foo']) expect(isJunk(n)).toBe(true);
        for (const n of ['.env', 'thumbs.png', 'a.txt']) expect(isJunk(n)).toBe(false);
    });
});

describe('mkdir batching', () => {
    it('sends only leaf directories: the server creates their parents', () => {
        expect(leafDirs(['/ds', '/ds/a', '/ds/a/b', '/ds/c', '/e'])).toEqual(['/ds/a/b', '/ds/c', '/e']);
        expect(leafDirs(['/ds', '/ds2'])).toEqual(['/ds', '/ds2']); // a sibling with a common prefix is not a child
    });
    it('splits into batches of at most n', () => {
        expect(batches([1, 2, 3, 4, 5], 2)).toEqual([[1, 2], [3, 4], [5]]);
        expect(batches([], 2)).toEqual([]);
    });
});

describe('planFolderUploadAsync', () => {
    it('gives the same plan as the sync version, also with conflicts, across slices', async () => {
        const files = [];
        for (let i = 0; i < 50; i++) files.push(f('ds/s' + (i % 7) + '/f' + i), f('other/x' + i));
        files.push(f('ds/.DS_Store'));
        for (const conflict of ['rename', 'skip', 'overwrite']) {
            const opts = { taken: new Set(['ds']), conflict };
            const a = planFolderUpload('/t', files, opts);
            const b = await planFolderUploadAsync('/t', files, opts, { slice: 7 });
            expect(b.dirs).toEqual(a.dirs);
            expect(b.files.map((x) => x.path).sort()).toEqual(a.files.map((x) => x.path).sort());
            expect([b.renamed, b.skippedRoots, b.skipped, b.bytes]).toEqual([a.renamed, a.skippedRoots, a.skipped, a.bytes]);
        }
    });
});

// A fake FileSystemEntry tree whose file() calls take `ms` each, like Chromium reading from disk.
function fakeTree(dirs, filesPer, ms) {
    let inflight = 0, peak = 0;
    const file = (name) => ({ isFile: true, isDirectory: false, name, file: (ok) => { inflight++; peak = Math.max(peak, inflight); setTimeout(() => { inflight--; ok({ name, size: 1 }); }, ms); } });
    const dir = (name, children) => ({ isFile: false, isDirectory: true, name, createReader: () => { let given = false; return { readEntries: (ok) => setTimeout(() => { const b = given ? [] : children; given = true; ok(b); }, 0) }; } });
    const root = dir('ds', Array.from({ length: dirs }, (_, i) => dir('d' + i, Array.from({ length: filesPer }, (_, j) => file('f' + j)))));
    return { items: [{ webkitGetAsEntry: () => root }], peak: () => peak };
}

describe('filesFromDrop', () => {
    it('reads files concurrently, keeps relative paths, and reports progress', async () => {
        const t = fakeTree(20, 10, 5); // 200 files, 5 ms each: serial would take ~1 s
        const seen = [];
        const start = Date.now();
        const files = await filesFromDrop(t.items, { onProgress: (n) => seen.push(n) });
        expect(files.length).toBe(200);
        expect(files.map((f) => f.relPath)).toContain('ds/d7/f3');
        expect(t.peak()).toBeGreaterThan(8); // not one at a time
        expect(Date.now() - start).toBeLessThan(600);
        expect(seen.at(-1)).toBe(200);
    });
});
