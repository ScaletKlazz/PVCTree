// Dev-only mock of the gateway API (docs/api.md). All names and sizes below are demo data.
// Token for the mock: "demo".
const now = Math.floor(Date.now() / 1000);
const iso = (secAgo) => new Date((now - secAgo) * 1000).toISOString();

const f = (name, size, ago = 3600) => ({ name, type: 'file', size, mtime: now - ago });
const d = (name, ago = 3600) => ({ name, type: 'directory', mtime: now - ago });

function bigDir(n) {
    const out = [];
    for (let i = 0; i < n; i++) out.push(f(`img_${String(i).padStart(6, '0')}.jpg`, 80_000 + ((i * 7919) % 120_000), 86400 * 3));
    return out;
}

const trees = {
    'uid-datasets': {
        '/': [d('train'), d('val'), d('labels'), f('README.md', 2_410), f('dataset.tar', 27_917_287_424, 86400 * 9)],
        '/train': [d('images'), d('masks'), f('manifest.jsonl', 18_204_113)],
        '/train/images': bigDir(100_000),
        '/train/masks': [f('m_000001.png', 12_301), f('m_000002.png', 12_877)],
        '/val': [d('images'), f('manifest.jsonl', 2_004_113)],
        '/val/images': bigDir(5_000),
        '/labels': [f('classes.txt', 21_870), f('synsets.json', 104_221)],
    },
    'uid-ckpt': {
        '/': [d('run-0412'), d('run-0415'), f('latest', 9, 600)],
        '/run-0412': [f('step-10000.safetensors', 13_476_839_424, 86400 * 2), f('step-20000.safetensors', 13_476_839_424, 86400)],
    },
    'uid-models': {
        '/': [d('qwen2-7b'), d('bge-m3'), f('LICENSE', 11_357)],
        '/qwen2-7b': [f('config.json', 663), f('model-00001-of-00004.safetensors', 3_945_441_440), f('model-00002-of-00004.safetensors', 3_864_726_320), f('tokenizer.json', 7_028_015)],
    },
    'uid-hang': { '/': [d('shards'), f('index.parquet', 402_118_221)] },
    'uid-work': { '/': [d('big-dataset'), d('hang-nfs-share'), f('notes.md', 812)], '/big-dataset': [f('a.bin', 1)], '/hang-nfs-share': [f('x.bin', 1)] },
};

const pvcs = [
    { uid: 'uid-datasets', namespace: 'team-vision', name: 'datasets-imagenet', capacity: 2 * 1024 ** 4, accessModes: ['ReadWriteMany'], readOnly: false, access: 'NodeServing', index: 'Ready', policy: { mount: true, read: true, write: false, invalid: ['pvc-gateway.io/allow-write'] } },
    { uid: 'uid-ckpt', namespace: 'team-llm', name: 'ckpt-llama-sft', capacity: 512 * 1024 ** 3, accessModes: ['ReadWriteOnce'], readOnly: false, access: 'Dormant', index: 'Stale', policy: { mount: false, read: true, write: true, invalid: [] } },
    { uid: 'uid-vault', namespace: 'team-llm', name: 'secrets-vault', capacity: 10 * 1024 ** 3, accessModes: ['ReadWriteOnce'], readOnly: false, access: 'Dormant', index: 'Uninitialized', policy: { mount: true, read: false, write: false, invalid: [] } },
    { uid: 'uid-work', namespace: 'user-alice', name: 'scratch-work', capacity: 100 * 1024 ** 3, accessModes: ['ReadWriteMany'], readOnly: false, access: 'NodeServing', index: 'Ready' },
    { uid: 'uid-unbound', namespace: 'user-alice', name: 'pending-wffc', capacity: 0, accessModes: ['ReadWriteOnce'], readOnly: false, access: 'Unbound', index: 'Uninitialized' },
    { uid: 'uid-notebook', namespace: 'user-alice', name: 'notebook-workspace', capacity: 50 * 1024 ** 3, accessModes: ['ReadWriteOnce'], readOnly: false, access: 'AgentStarting', index: 'Uninitialized' },
    { uid: 'uid-models', namespace: 'shared', name: 'models-hub', capacity: 1024 ** 4, accessModes: ['ReadOnlyMany'], readOnly: true, access: 'NodeServing', index: 'Partial' },
    { uid: 'uid-hang', namespace: 'team-vision', name: 'scratch-nfs', capacity: 200 * 1024 ** 3, accessModes: ['ReadWriteMany'], readOnly: false, access: 'Unavailable', index: 'Stale' },
    { uid: 'uid-old', namespace: 'team-llm', name: 'tmp-eval-0301', capacity: 20 * 1024 ** 3, accessModes: ['ReadWriteOnce'], readOnly: false, access: 'Deleting', index: 'Tombstoned' },
];

const sort = (es) => es.slice().sort((a, b) => (a.type === b.type ? (a.name < b.name ? -1 : 1) : a.type === 'directory' ? -1 : 1));
const send = (res, status, body) => {
    res.statusCode = status;
    if (body === undefined) return res.end();
    res.setHeader('Content-Type', 'application/json');
    res.end(JSON.stringify(body));
};
const err = (res, status, code, message) => send(res, status, { code, message });
const split = (p) => [p.slice(0, p.lastIndexOf('/')) || '/', p.slice(p.lastIndexOf('/') + 1)];
const online = (pvc) => pvc.access === 'NodeServing' || pvc.access === 'AgentServing';
const readBody = (req) => new Promise((r) => { const cs = []; req.on('data', (c) => cs.push(c)); req.on('end', () => r(Buffer.concat(cs))); });

function files(pvc, url) {
    const path = url.searchParams.get('path') || '/';
    const limit = Math.min(Number(url.searchParams.get('limit') || 200), 1000);
    const cur = url.searchParams.get('cursor');
    const offset = cur ? Number(atob(cur)) : 0;
    const base = { path, filesystemAvailable: online(pvc), indexerEpoch: 'mock-epoch', indexGeneration: 1 };
    if (pvc.access === 'AgentStarting') return [200, { ...base, status: 'WaitingForMount', coverage: 'Unindexed', entries: [], hasMore: false }];
    const es = trees[pvc.uid]?.[path];
    if (!es) return [200, { ...base, status: 'IndexMiss', coverage: 'Unindexed', entries: [], hasMore: false }];
    const all = sort(es);
    const page = all.slice(offset, offset + limit);
    return [200, {
        ...base,
        status: 'OK',
        source: online(pvc) ? 'live' : 'memory-index',
        coverage: pvc.index === 'Partial' && path === '/' ? 'Partial' : 'Complete',
        freshness: pvc.index === 'Stale' ? 'Stale' : 'Fresh',
        indexRevision: 1024,
        scannedAt: iso(pvc.index === 'Stale' ? 3 * 3600 : 90),
        entries: page,
        hasMore: offset + limit < all.length,
        nextCursor: offset + limit < all.length ? btoa(String(offset + limit)) : undefined,
    }];
}

const uploads = new Map();
const jobsMock = new Map();
const pod = (name, extra = {}) => ({ name, node: 'node18', phase: 'Running', ready: true, terminating: false, startedAt: iso(7200), mounted: true, mounts: [{ container: 'main', mountPath: '/data', subPath: '', readOnly: false }], ...extra });
const consumersOf = {
    'uid-datasets': [
        { kind: 'Job', apiVersion: 'batch.volcano.sh/v1alpha1', name: 'resnet50-train', pods: [pod('resnet50-train-worker-0'), pod('resnet50-train-worker-1', { node: 'node19' }), pod('resnet50-train-worker-2', { phase: 'Pending', ready: false, node: '', startedAt: '' })] },
        { kind: 'Deployment', apiVersion: 'apps/v1', name: 'dataset-preview', pods: [pod('dataset-preview-7c9d-xk2lp', { mounts: [{ container: 'web', mountPath: '/srv/data', subPath: 'train', readOnly: true }] })] },
    ],
    'uid-models': [{ kind: 'Pod', apiVersion: 'v1', name: 'jupyter-alice', pods: [pod('jupyter-alice', { terminating: true })] }],
};
const dlTokens = new Map();

async function route(req, res, url) {
    const parts = url.pathname.split('/').filter(Boolean);
    if (parts[0] === 'dl') {
        const t = dlTokens.get(url.searchParams.get('t'));
        if (!t || t.exp < Date.now()) return err(res, 401, 'unauthorized', '下载链接已过期');
        res.setHeader('Content-Disposition', `attachment; filename*=UTF-8''${encodeURIComponent(t.path.split('/').pop())}`);
        res.setHeader('Content-Type', 'application/octet-stream');
        return res.end('mock file body for ' + t.path + '\n');
    }
    if (req.headers.authorization !== 'Bearer demo') return err(res, 401, 'unauthorized', '令牌无效');
    if (parts[0] === 'pvcs') return send(res, 200, pvcs);
    if (parts[0] === '__flip') { // dev only: change one PVC's state to exercise background refresh
        const p = pvcs.find((x) => x.uid === 'uid-work');
        p.access = p.access === 'NodeServing' ? 'Dormant' : 'NodeServing';
        return send(res, 200, { access: p.access });
    }
    const pvc = pvcs.find((p) => p.uid === parts[0]);
    if (!pvc) return err(res, 404, 'pvc_not_found', 'PVC 不存在');
    if (pvc.access === 'Deleting') return err(res, 410, 'pvc_deleted', 'PVC 正在删除，访问已撤销');
    if (pvc.access === 'Unbound' && parts[1] !== 'consumers') return err(res, 409, 'pvc_not_bound', 'PVC 尚未绑定存储');
    const pol = { mount: true, read: true, write: true, ...(pvc.policy || {}) };
    if (!pol.read) return err(res, 403, 'policy_read_denied', '该存储卷已禁止组件读取');
    if (req.method !== 'GET' && req.method !== 'DELETE' || (req.method === 'DELETE' && parts[1] === 'files')) {
        const isAbort = req.method === 'DELETE' && parts[1] === 'uploads';
        if (!pol.write && !isAbort && parts[1] !== 'download-url') return err(res, 403, 'policy_write_denied', '该存储卷已禁止组件写入');
    }
    const tree = (trees[pvc.uid] ||= {});
    const [op, id, sub, n] = parts.slice(1);
    const method = req.method;
    const wantsLive = url.searchParams.get('consistency') !== 'index-only';
    if (!pol.mount && !online(pvc) && op === 'files' && method === 'GET' && wantsLive) return err(res, 503, 'policy_mount_denied', '该存储卷禁止组件挂载');
    // Dev: a live read on a Dormant PVC "starts the agent"; it answers WaitingForMount for 8s, then serves.
    if (op === 'files' && method === 'GET' && url.searchParams.get('consistency') === 'live' && ['Dormant', 'AgentStarting'].includes(pvc.access) && pol.mount) {
        pvc.startedAt ||= Date.now();
        pvc.access = 'AgentStarting';
        if (Date.now() - pvc.startedAt < 8000) return send(res, 200, { path: url.searchParams.get('path') || '/', status: 'WaitingForMount', coverage: 'Unindexed', entries: [] });
        pvc.access = 'AgentServing';
    }

    const write = method !== 'GET';
    if (write && pvc.readOnly) return err(res, 423, 'read_only', '只读存储卷');
    if (write && !online(pvc) && op !== 'uploads' && op !== 'download-url') return err(res, 503, 'waiting_for_mount', '访问通道准备中');
    if (pvc.access === 'Unavailable' && (write || op === 'download-url')) return err(res, 503, 'quarantined', '存储卷 I/O 超时，已熔断');

    if (op === 'file' && method === 'PUT') { // one-request small-file upload
        const p = url.searchParams.get('path');
        await new Promise((done) => { req.on('data', () => {}); req.on('end', done); });
        const [dir, name] = split(p);
        const list = (tree[dir] ||= []);
        if (list.some((e) => e.name === name)) return err(res, 409, 'exists', '目标已存在');
        list.push(f(name, Number(req.headers['content-length'] || 0), 0));
        return send(res, 200, { entry: { name }, sha256: req.headers['x-content-sha256'] });
    }
    if (op === 'mkdirs' && method === 'POST') {
        const { paths } = JSON.parse(await readBody(req));
        const httpRes = res;
        const out = { created: 0, existed: 0, failed: [] };
        for (const p of paths) {
            const parts = p.split('/').filter(Boolean);
            for (let i = 0; i < parts.length; i++) {
                const dir = '/' + parts.slice(0, i).join('/');
                const name = parts[i];
                const list = (tree[dir === '/' ? '/' : dir] ||= []);
                if (list.some((e) => e.name === name)) { if (i === parts.length - 1) out.existed++; continue; }
                list.push(f(name, null, 0));
                tree['/' + parts.slice(0, i + 1).join('/')] ||= [];
                out.created++;
            }
        }
        return send(httpRes, 200, out);
    }
    if (op === 'jobs' && id) {
        const j = jobsMock.get(id);
        if (!j || j.uid !== pvc.uid) return err(res, 404, 'not_found', '任务不存在');
        if (method === 'DELETE') { j.state = 'cancelled'; return send(res, 200, j); }
        if (j.state === 'scanning') j.state = 'running';
        else if (j.state === 'running') {
            j.filesDone = Math.min(j.files, j.filesDone + 1);
            j.bytesDone = Math.round((j.bytes * j.filesDone) / j.files);
            j.current = j.paths[Math.min(j.filesDone, j.paths.length - 1)];
            if (j.filesDone >= j.files) { j.state = 'done'; j.current = ''; j.finish(); }
        }
        return send(res, 200, j);
    }
    if (op === 'jobs' && method === 'POST') {
        const b = JSON.parse(await readBody(req));
        const id = 'j' + Math.random().toString(36).slice(2, 8);
        const dstTree = (trees[b.dst.uid] ||= {});
        const j = { id, uid: pvc.uid, kind: b.kind, state: 'scanning', files: Math.max(3, b.paths.length * 3), filesDone: 0, bytes: 30 * 1024 * 1024, bytesDone: 0, skipped: 0, failed: [], current: '', paths: b.paths,
            finish: () => {
                for (const p of b.paths) {
                    const [dir, name] = split(p);
                    const e = (tree[dir] || []).find((x) => x.name === name);
                    if (!e) continue;
                    const list = (dstTree[b.dst.dir] ||= []);
                    let n = name;
                    if (list.some((x) => x.name === n)) { if (b.conflict === 'skip') { j.skipped++; continue; } if (b.conflict === 'rename') { const d = n.lastIndexOf('.'); const s = d > 0 ? n.slice(0, d) : n, x = d > 0 ? n.slice(d) : ''; for (let i = 1; list.some((y) => y.name === n); i++) n = s + ' (' + i + ')' + x; } else { list.splice(list.findIndex((x) => x.name === n), 1); } }
                    list.push({ ...e, name: n });
                    if (b.kind === 'move') tree[dir].splice(tree[dir].indexOf(e), 1);
                }
            } };
        jobsMock.set(id, j);
        return send(res, 200, j);
    }
    if (op === 'chmod' && method === 'POST') {
        const b = JSON.parse(await readBody(req));
        if (b.mode && !/^[0-7]{1,4}$/.test(b.mode)) return err(res, 400, 'invalid_mode', '权限值无效');
        for (const p of b.paths) { const [dir, name] = split(p); const e = (tree[dir] || []).find((x) => x.name === name); if (e && b.mode) e.mode = parseInt(b.mode, 8); }
        if (b.recursive) { const id = 'j' + Math.random().toString(36).slice(2, 8); const j = { id, uid: pvc.uid, kind: 'chmod', state: 'scanning', files: 6, filesDone: 0, bytes: 0, bytesDone: 0, skipped: 0, failed: [], current: '', paths: b.paths, finish: () => {} }; jobsMock.set(id, j); return send(res, 200, j); }
        return send(res, 200, { entries: [] });
    }
    if (op === 'consumers') return send(res, 200, { tasks: consumersOf[pvc.uid] || [] });
    if (op === 'files' && method === 'GET') return send(res, ...files(pvc, url));
    if (op === 'files' && method === 'DELETE') {
        const p = url.searchParams.get('path');
        // Demo timing: directory deletes take 6s; names containing "hang" never answer.
        if (p.includes('hang')) return;
        if (tree[p]) await new Promise((r) => setTimeout(r, 6000));
        const [dir, name] = split(p);
        if (!tree[dir]?.some((e) => e.name === name)) return err(res, 404, 'not_found', '文件不存在');
        tree[dir] = tree[dir].filter((e) => e.name !== name);
        for (const k of Object.keys(tree)) if (k === p || k.startsWith(p + '/')) delete tree[k];
        return send(res, 204);
    }
    if (op === 'mkdir') {
        const { path } = JSON.parse(await readBody(req));
        const [dir, name] = split(path);
        if (tree[dir]?.some((e) => e.name === name)) return err(res, 409, 'exists', '同名文件或目录已存在');
        (tree[dir] ||= []).push(d(name, 0));
        tree[path] = [];
        return send(res, 200, { name, type: 'directory', mtime: now });
    }
    if (op === 'rename') {
        const { from, to } = JSON.parse(await readBody(req));
        const [fd, fn] = split(from);
        const [td, tn] = split(to);
        if (tree[td]?.some((e) => e.name === tn)) return err(res, 409, 'exists', '目标已存在');
        const e = tree[fd]?.find((x) => x.name === fn);
        if (!e) return err(res, 404, 'not_found', '文件不存在');
        tree[fd] = tree[fd].filter((x) => x !== e);
        (tree[td] ||= []).push({ ...e, name: tn });
        for (const k of Object.keys(tree)) if (k === from || k.startsWith(from + '/')) { tree[to + k.slice(from.length)] = tree[k]; delete tree[k]; }
        return send(res, 200, { ...e, name: tn });
    }
    if (op === 'index' && id === 'search') {
        const q = (url.searchParams.get('q') || '').toLowerCase();
        const root = url.searchParams.get('path') || '/';
        const hits = [];
        let partial = false;
        for (const [dir, es] of Object.entries(tree)) {
            if (!(dir === root || root === '/' || dir.startsWith(root + '/'))) continue;
            for (const e of es) {
                const p = dir === '/' ? '/' + e.name : dir + '/' + e.name;
                if (e.type === 'directory' && !tree[p]) partial = true;
                if (e.name.toLowerCase().includes(q) && hits.length < 200) hits.push({ path: p, entry: e });
            }
        }
        return send(res, 200, { hits, coverage: partial ? 'Partial' : 'Complete', truncated: hits.length >= 200 });
    }
    if (op === 'download-url') {
        const { path: p } = JSON.parse(await readBody(req));
        const [dir, name] = split(p);
        if (!tree[dir]?.some((x) => x.name === name)) return err(res, 404, 'not_found', '文件不存在');
        const t = Math.random().toString(36).slice(2);
        dlTokens.set(t, { path: p, exp: Date.now() + 60_000 });
        return send(res, 200, { url: '/api/v1/pvc-files/dl?t=' + t, expiresAt: new Date(Date.now() + 60_000).toISOString() });
    }
    if (op === 'uploads') {
        if (!online(pvc)) return err(res, 503, 'waiting_for_mount', '访问通道准备中');
        if (!id && method === 'POST') {
            const { path, size, partSize = 1024 * 1024 } = JSON.parse(await readBody(req));
            const [dir, name] = split(path);
            if (tree[dir]?.some((e) => e.name === name)) return err(res, 409, 'exists', '目标已存在');
            const u = { uploadId: 'up-' + Math.random().toString(36).slice(2, 10), path, size, partSize, parts: [] };
            uploads.set(u.uploadId, u);
            return send(res, 200, u);
        }
        const u = uploads.get(id);
        if (!u) return err(res, 404, 'not_found', '上传会话不存在');
        if (!sub && method === 'GET') return send(res, 200, u);
        if (!sub && method === 'DELETE') { uploads.delete(id); return send(res, 204); }
        if (sub === 'parts' && method === 'PUT') {
            // Dev only: read the part slowly (~1 MiB/s) so progress inside a part is visible.
            await new Promise((done) => {
                req.on('data', () => {});
                req.on('end', () => { clearInterval(tick); done(); });
                req.pause(); // after the listener: adding 'data' switches the stream back to flowing mode
                const tick = setInterval(() => { req.resume(); setTimeout(() => req.pause(), 20); }, 200);
            });
            if (!u.parts.includes(Number(n))) u.parts.push(Number(n));
            return send(res, 204);
        }
        if (sub === 'complete') {
            const total = Math.max(1, Math.ceil(u.size / u.partSize));
            if (u.parts.length < total) return err(res, 409, 'incomplete', '分片不完整');
            const [dir, name] = split(u.path);
            (tree[dir] ||= []).push(f(name, u.size, 0));
            uploads.delete(id);
            return send(res, 200, { entry: { name, type: 'file', size: u.size, mtime: now }, sha256: 'mock' });
        }
    }
    err(res, 501, 'not_implemented_in_mock', '');
}

export default function mockApi() {
    return {
        name: 'pvc-gateway-mock',
        configureServer(server) {
            server.middlewares.use('/api/v1/pvc-files', (req, res) => {
                const url = new URL(req.url, 'http://mock');
                setTimeout(() => route(req, res, url).catch((e) => err(res, 500, 'mock_error', String(e))), 120);
            });
        },
    };
}
