<template>
    <el-dialog :model-value="modelValue" :title="title" width="min(560px, calc(100% - 24px))" append-to-body @update:model-value="$emit('update:modelValue', $event)" @open="init">
        <p class="what">{{ what }}</p>
        <el-form label-position="top" @submit.prevent>
            <el-form-item :label="tr('destinationPVC')">
                <el-select v-model="dstUid" filterable :placeholder="tr('choosePVC')" style="width: 100%" @change="onPvc">
                    <el-option v-for="p in targets" :key="p.uid" :value="p.uid" :label="p.name" :disabled="!!p.disabledReason">
                        <span>{{ p.name }}</span><span class="opt-meta">{{ p.namespace }}<template v-if="p.disabledReason"> · {{ p.disabledReason }}</template></span>
                    </el-option>
                </el-select>
            </el-form-item>
            <el-form-item :label="tr('destinationDir')">
                <div class="picker">
                    <el-tree v-if="dstUid" :key="dstUid" lazy :load="load" :props="{ label: 'name', isLeaf: 'leaf' }" node-key="path" highlight-current :expand-on-click-node="false" :default-expanded-keys="['/']" @current-change="(d) => (dstDir = d.path)" />
                </div>
                <div class="chosen num">{{ dstDir }}</div>
            </el-form-item>
            <el-form-item :label="tr('ifExists')">
                <el-radio-group v-model="conflict">
                    <el-radio value="rename">{{ tr('renameExample', { name: example }) }}</el-radio>
                    <el-radio value="skip">{{ tr('skip') }}</el-radio>
                    <el-radio value="overwrite">{{ tr('overwrite') }}</el-radio>
                </el-radio-group>
            </el-form-item>
            <p v-if="!dstUid" class="err" role="alert">{{ tr('noWritablePVC') }}</p>
            <p v-if="error" class="err" role="alert">{{ error }}</p>
        </el-form>
        <template #footer>
            <el-button @click="$emit('update:modelValue', false)">{{ tr('cancel') }}</el-button>
            <el-button type="primary" :disabled="!!error || !dstUid" @click="submit">{{ tr(kind === 'move' ? 'move' : 'copy') }}</el-button>
        </template>
    </el-dialog>
</template>

<script setup>
import { computed, ref } from 'vue';
import { listFiles } from '../api.js';
import { defaultTarget, targetOptions } from '../transfer.js';
import { conflictName } from '../perm.js';
import { tr } from '../i18n.js';

const props = defineProps({ modelValue: Boolean, kind: String, srcUid: String, items: Array, pvcs: Array });
const emit = defineEmits(['update:modelValue', 'submit']);
const dstUid = ref('');
const dstDir = ref('/');
const conflict = ref('rename');

const title = computed(() => tr(props.kind === 'move' ? 'moveTo' : 'copyTo'));
const what = computed(() => props.items.length === 1 ? props.items[0].full : tr('selected', { count: props.items.length }));
const example = computed(() => conflictName(props.items[0]?.name || 'a.bin', new Set([props.items[0]?.name || 'a.bin'])));
const targets = computed(() => targetOptions(props.pvcs));
const error = computed(() => {
    if (dstUid.value !== props.srcUid) return '';
    const d = dstDir.value.replace(/\/$/, '') + '/';
    const bad = props.items.find((r) => r.type === 'directory' && (d === r.full + '/' || d.startsWith(r.full + '/')));
    if (bad) return tr(props.kind === 'move' ? 'invalidMove' : 'invalidCopy', { name: bad.name });
    if (props.kind === 'move' && props.items.every((r) => r.full.slice(0, r.full.lastIndexOf('/')) + '/' === d || (d === '/' && !r.full.slice(1).includes('/')))) return tr('sameDestination');
    return '';
});

function init() {
    dstUid.value = defaultTarget(props.srcUid, targets.value);
    dstDir.value = '/';
    conflict.value = 'rename';
}
function onPvc() {
    dstDir.value = '/';
}
async function load(node, resolve) {
    const path = node.level === 0 ? '/' : node.data.path;
    if (node.level === 0) return resolve([{ name: targets.value.find((p) => p.uid === dstUid.value)?.name || '/', path: '/', leaf: false }]);
    try {
        const pg = await listFiles(dstUid.value, { path, limit: 500 });
        resolve((pg.entries || []).filter((e) => e.type === 'directory').map((e) => ({ name: e.name, path: (path === '/' ? '' : path) + '/' + e.name, leaf: false })));
    } catch {
        resolve([]);
    }
}
function submit() {
    emit('submit', { kind: props.kind, dst: { uid: dstUid.value, dir: dstDir.value }, conflict: conflict.value });
    emit('update:modelValue', false);
}
</script>

<style scoped>
.what { margin: 0 0 var(--s-3); color: var(--c-text-2); word-break: break-all; }
.opt-meta { float: right; color: var(--c-text-3); font-size: 11px; }
.picker { width: 100%; height: 220px; overflow: auto; border: 1px solid var(--c-border); border-radius: var(--r-base); padding: 4px 0; }
.chosen { margin-top: 6px; color: var(--c-text-3); word-break: break-all; }
.err { margin: var(--s-2) 0 0; color: var(--c-error); }
:deep(.el-radio) { max-width: 100%; margin-right: var(--s-4); white-space: normal; height: auto; min-height: 28px; }
:deep(.el-radio__label) { overflow-wrap: anywhere; }
</style>
