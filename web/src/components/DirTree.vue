<template>
    <nav class="dir-tree" :aria-label="tr('directoryTree')">
        <header><h2>{{ tr('directory') }}</h2></header>
        <el-tree
            v-if="uid"
            :key="uid"
            ref="tree"
            node-key="path"
            :props="{ label: 'name', isLeaf: 'leaf' }"
            lazy
            :load="load"
            :expand-on-click-node="false"
            :current-node-key="current"
            :default-expanded-keys="['/']"
            highlight-current
            @node-click="(n) => emit('open', n.path)"
        >
            <template #default="{ data }">
                <span class="node" :title="data.path">
                    <el-icon><FolderOpened v-if="data.path === current" /><Folder v-else /></el-icon>
                    <span>{{ data.name }}</span>
                    <span v-if="data.note" class="note">{{ tr(data.note) }}</span>
                </span>
            </template>
        </el-tree>
    </nav>
</template>

<script setup>
import { ref, watch } from 'vue';
import { Folder, FolderOpened } from '@element-plus/icons-vue';
import { listFiles } from '../api.js';
import { tr } from '../i18n.js';

const props = defineProps({ uid: String, rootLabel: String, current: String });
const emit = defineEmits(['open']);
const tree = ref();

// ponytail: el-tree (not el-tree-v2) because v2 has no lazy loading; directory-only trees stay small. Switch if a level has >5k dirs.
async function load(node, resolve) {
    if (node.level === 0) return resolve([{ name: props.rootLabel || '/', path: '/' }]);
    try {
        const pg = await listFiles(props.uid, { path: node.data.path, limit: 1000 });
        const dirs = pg.entries.filter((e) => e.type === 'directory').map((e) => ({ name: e.name, path: join(node.data.path, e.name) }));
        node.data.note = pg.status === 'OK' ? '' : pg.status === 'WaitingForMount' ? 'waitingMount' : 'notIndexed';
        resolve(dirs.length || pg.status !== 'OK' ? dirs : []);
    } catch {
        node.data.note = 'loadFailed';
        resolve([]);
    }
}

const join = (a, b) => (a === '/' ? '/' + b : a + '/' + b);
watch(() => props.current, (p) => tree.value?.setCurrentKey(p));

// Re-fetch children of a directory after mkdir / rename / delete.
function refresh(path) {
    const node = tree.value?.getNode(path);
    if (!node) return;
    node.loaded = false;
    if (node.expanded) node.expand();
}
defineExpose({ refresh });
</script>

<style scoped>
.dir-tree { display: flex; flex-direction: column; border-right: 1px solid var(--c-border); background: var(--c-panel); min-height: 0; min-width: 0; }
header { padding: var(--s-4) var(--s-4) var(--s-2); }
h2 { margin: 0; font-size: var(--fs-section); font-weight: 600; }
.el-tree { overflow: auto; padding: 0 var(--s-2) var(--s-3); --el-tree-node-content-height: 28px; --el-tree-node-hover-bg-color: var(--c-page-bg); }
:deep(.el-tree--highlight-current .el-tree-node.is-current > .el-tree-node__content) { background: var(--c-row-selected); color: var(--c-primary); }
.node { display: inline-flex; align-items: center; gap: 6px; overflow: hidden; }
.node .el-icon { color: var(--c-text-3); }
.node span { overflow: hidden; text-overflow: ellipsis; }
.note { color: var(--c-text-3); font-size: 11px; }
</style>
