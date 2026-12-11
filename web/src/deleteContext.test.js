import { readFileSync } from 'node:fs';
import { parse, compileScript } from 'vue/compiler-sfc';
import { reactive, ref, watch } from 'vue';
import { describe, expect, it, vi } from 'vitest';
import { OpTask } from './ops.js';

// Exercise the actual SFC handlers and operation retries without mounting the
// unrelated file browser, dialogs, and network polling.
const { descriptor } = parse(readFileSync(new URL('./App.vue', import.meta.url), 'utf8'));
const ast = compileScript(descriptor, { id: 'delete-context-test' }).scriptSetupAst;
const handlers = ['track', 'trackDelete', 'removeSelected', 'doRemove'].map((name) => {
    const node = ast.find((n) => n.type === 'FunctionDeclaration' && n.id.name === name);
    return descriptor.scriptSetup.content.slice(node.start, node.end);
}).join('\n');
const deferred = () => {
    let resolve, reject;
    const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
    return { promise, resolve, reject };
};

function setup(count = 6) {
    const uid = ref('volume-A'), path = ref('/original'), ops = ref([]);
    const selected = ref(Array.from({ length: count }, (_, i) => ({ name: `file${i}`, full: `/original/file${i}`, type: 'file' })));
    const confirmation = deferred(), requests = [];
    const api = { removeFile: vi.fn((volume, file, key) => {
        const pending = deferred();
        requests.push({ volume, file, key, ...pending });
        return pending.promise;
    }) };
    const refreshAfterChange = vi.fn();
    const deps = { uid, path, ops, selected, reactive, watch, OpTask, api, selectable: () => true,
        sel: { clear: vi.fn() }, confirmDelete: () => confirmation.promise, tr: () => '',
        ElMessage: { success: vi.fn() }, refreshAfterChange, removeWhenDone: vi.fn(), dismissOp: vi.fn(), errorText: () => '' };
    const methods = new Function(...Object.keys(deps), `${handlers}\nreturn { removeSelected, doRemove };`)(...Object.values(deps));
    return { ...deps, ...methods, requests, confirmation };
}

describe('delete volume binding', () => {
    it('pins all queued deletes before confirmation, even after two volume changes', async () => {
        const f = setup();
        const pending = f.removeSelected();
        f.uid.value = 'volume-B'; f.path.value = '/elsewhere';
        f.confirmation.resolve(true);
        await vi.waitFor(() => expect(f.requests).toHaveLength(4));
        f.uid.value = 'volume-C';
        f.requests.slice(0, 4).forEach((r) => r.resolve());
        await vi.waitFor(() => expect(f.requests).toHaveLength(6));
        f.requests.slice(4).forEach((r) => r.resolve());
        await pending;
        expect(f.requests.every((r) => r.volume === 'volume-A')).toBe(true);
        expect(f.refreshAfterChange.mock.calls.every(([uid, dir]) => uid === 'volume-A' && dir === '/original')).toBe(true);
    });

    it('retries a failed delete on the original volume with the original key', async () => {
        const f = setup(1);
        const pending = f.doRemove(f.selected.value[0]);
        f.confirmation.resolve(true);
        await pending;
        f.requests[0].reject(new Error('connection lost'));
        await vi.waitFor(() => expect(f.ops.value[0].state).toBe('unknown'));
        f.uid.value = 'volume-B';
        const retry = f.ops.value[0].task.retry();
        expect(f.requests[1].volume).toBe('volume-A');
        expect(f.requests[1].key).toBe(f.requests[0].key);
        f.requests[1].resolve();
        await retry;
    });
});
