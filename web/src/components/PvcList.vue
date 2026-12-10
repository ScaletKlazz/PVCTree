<template>
    <aside class="pvc-list">
        <header>
            <h2>{{ tr('volumes') }}</h2>
            <span class="num count">{{ filtered.length }}</span>
        </header>
        <el-input v-model="q" :placeholder="tr('volumeSearch')" clearable :prefix-icon="Search" class="search" />
        <div v-if="loading" class="hint">{{ tr('loading') }}</div>
        <div v-else-if="!filtered.length" class="hint">{{ tr('noVolumes') }}</div>
        <ul v-else role="listbox" :aria-label="tr('pvcList')">
            <li
                v-for="p in filtered"
                :key="p.uid"
                role="option"
                tabindex="0"
                :aria-selected="p.uid === modelValue"
                :class="{ active: p.uid === modelValue, disabled: p.access === 'Deleting' }"
                @click="pick(p)"
                @keydown.enter="pick(p)"
            >
                <div class="row1">
                    <span class="name" :title="p.name">{{ p.name }}</span>
                    <span v-if="p.readOnly" class="tag">{{ tr('readOnly') }}</span>
                    <span v-if="notes[p.uid]" class="tag" :class="'pol-' + notes[p.uid].tone" :title="notes[p.uid].text">{{ notes[p.uid].short }}</span>
                </div>
                <div class="row2">
                    <span class="ns">{{ p.namespace }}</span>
                    <span class="num">{{ formatBytes(p.capacity) }} · {{ mode(p) }}</span>
                </div>
                <div class="row3">
                    <StateDot :view="connecting === p.uid && !['NodeServing', 'AgentServing'].includes(p.access) ? accessView.AgentStarting : accessView[p.access]" :value="p.access" />
                    <StateDot :view="indexView[p.index]" :value="p.index" class="ix" />
                    <span v-if="usage[p.uid]" class="use" :title="tr('volumeUsageHint')">{{ tr('volumeUsage', { count: usage[p.uid] }) }}</span>
                </div>
            </li>
        </ul>
    </aside>
</template>

<script setup>
import { computed, ref } from 'vue';
import { Search } from '@element-plus/icons-vue';
import StateDot from './StateDot.vue';
import { accessView, indexView, formatBytes } from '../status.js';
import { policyNote, can } from '../policy.js';
import { reactive, watch } from 'vue';
import { consumers } from '../api.js';
import { usageCount } from '../consumers.js';
import { tr } from '../i18n.js';

const props = defineProps({pvcs: Array, modelValue: String, loading: Boolean, connecting: { type: String, default: '' } });
const emit = defineEmits(['update:modelValue']);
const q = ref('');
const filtered = computed(() => {
    const s = q.value.trim().toLowerCase();
    return (props.pvcs || []).filter((p) => !s || p.name.includes(s) || p.namespace.includes(s));
});
const short = { ReadWriteMany: 'RWX', ReadWriteOnce: 'RWO', ReadOnlyMany: 'ROX', ReadWriteOncePod: 'RWOP' };
const mode = (p) => p.accessModes.map((m) => short[m] || m).join('/');
const pick = (p) => p.access !== 'Deleting' && emit('update:modelValue', p.uid);
const notes = computed(() => Object.fromEntries(filtered.value.map((p) => [p.uid, policyNote(p)])));

// ponytail: one /consumers call per readable PVC when the list loads; batch into /pvcs if the list grows large.
const usage = reactive({});
function refreshUsage() {
    for (const p of props.pvcs || []) {
        if (!can(p, 'read') || p.access === 'Deleting') {
            delete usage[p.uid];
            continue;
        }
        consumers(p.uid).then((r) => {
            const v = usageCount(r.tasks);
            if (usage[p.uid] !== v) usage[p.uid] = v; // write only on change
        }).catch(() => {});
    }
}
watch(() => (props.pvcs || []).map((p) => p.uid).join(), refreshUsage, { immediate: true });
defineExpose({ refreshUsage });
</script>

<style scoped>
.pvc-list { display: flex; flex-direction: column; background: var(--c-sidebar); border-right: 1px solid var(--c-border); min-height: 0; min-width: 0; }
header { display: flex; align-items: baseline; gap: var(--s-2); padding: var(--s-4) var(--s-4) var(--s-2); }
h2 { margin: 0; font-size: var(--fs-section); font-weight: 600; }
.count { color: var(--c-text-3); }
.search { padding: 0 var(--s-3) var(--s-2); }
.hint { padding: var(--s-6) var(--s-4); color: var(--c-text-3); }
ul { list-style: none; margin: 0; padding: 0 var(--s-2) var(--s-3); overflow: auto; }
li { padding: var(--s-2) var(--s-3); border-radius: var(--r-panel); cursor: pointer; display: grid; gap: 3px; border: 1px solid transparent; transition: background var(--ease); }
li:hover { background: #fff; }
li:focus-visible { outline: 2px solid var(--c-primary); outline-offset: -2px; }
li.active { background: #fff; border-color: var(--c-border); box-shadow: inset 2px 0 0 var(--c-primary); }
li.disabled { cursor: not-allowed; opacity: 0.6; }
.row1 { display: flex; align-items: center; gap: var(--s-2); }
.name { font-weight: 600; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.pol-error { color: var(--c-error) !important; background: var(--c-error-bg) !important; }
.pol-warning { color: #8a6417 !important; background: var(--c-warning-bg) !important; }
.tag { flex-shrink: 0; font-size: 11px; color: var(--c-info); background: var(--c-info-bg); padding: 0 4px; border-radius: var(--r-base); }
.row2 { display: flex; flex-wrap: wrap; column-gap: var(--s-2); justify-content: space-between; color: var(--c-text-3); overflow-wrap: anywhere; }
.row3 { display: flex; flex-wrap: wrap; gap: 3px var(--s-2); align-items: center; }
.use { font-size: 11px; color: var(--c-success); background: var(--c-success-bg); padding: 0 4px; border-radius: var(--r-base); }
.ix { color: var(--c-text-3); }
</style>
