<template>
    <section class="consumers" :aria-label="tr('workloads')">
        <div class="head">
            <button class="toggle" type="button" :aria-expanded="open" @click="open = !open">
                <span class="title">{{ tr('workloads') }}</span>
                <span v-if="loading" class="meta">{{ tr('loading') }}</span>
                <span v-else-if="error" class="meta err">{{ tr('workloadsFailed', { reason: errorText(error) }) }}</span>
                <span v-else-if="!sum.tasks" class="meta">{{ tr('noWorkloads') }}</span>
                <span v-else class="meta num">{{ workloadSummary }}</span>
                <el-icon class="chev"><ArrowDown /></el-icon>
            </button>
            <el-button class="refresh" link :icon="Refresh" :aria-label="tr('refreshWorkloads')" @click="load" />
        </div>
        <div v-show="open && tasks.length" class="body">
            <table>
                <thead>
                    <tr><th>{{ tr('workload') }}</th><th>Pod</th><th>{{ tr('state') }}</th><th>{{ tr('node') }}</th><th>{{ tr('mountPath') }}</th><th>{{ tr('startedAt') }}</th></tr>
                </thead>
                <tbody>
                    <template v-for="t in tasks" :key="t.kind + '/' + t.name">
                        <tr v-for="(p, i) in t.pods" :key="p.name">
                            <td v-if="i === 0" :rowspan="t.pods.length" class="task">
                                <span class="name" :title="t.name">{{ t.name }}</span>
                                <span class="kind">{{ kindLabel(t.kind, t.apiVersion) }}</span>
                            </td>
                            <td class="mono" :title="p.name">{{ p.name }}</td>
                            <td><StateDot :view="podView(p)" /></td>
                            <td class="mono">{{ p.node || '—' }}</td>
                            <td class="mono">
                                <div v-for="m in p.mounts" :key="m.container + m.mountPath" class="mnt" :title="tr('containerMount', { name: m.container, path: mountLabel(m) })"><span class="path">{{ mountLabel(m) }}</span><span v-if="m.readOnly" class="ro">{{ tr('readOnly') }}</span></div>
                            </td>
                            <td class="num muted">{{ p.startedAt ? formatTime(Date.parse(p.startedAt) / 1000).slice(5) : '—' }}</td>
                        </tr>
                    </template>
                </tbody>
            </table>
        </div>
    </section>
</template>

<script setup>
import { computed, ref, watch } from 'vue';
import { ArrowDown, Refresh } from '@element-plus/icons-vue';
import StateDot from './StateDot.vue';
import { consumers } from '../api.js';
import { kindLabel, mountLabel, podView, summarize } from '../consumers.js';
import { formatTime } from '../status.js';
import { errorText, tr } from '../i18n.js';

const props = defineProps({ uid: String });
const tasks = ref([]);
const loading = ref(false);
const error = ref(null);
const open = ref(false);
const sum = computed(() => summarize(tasks.value));
const workloadSummary = computed(() => [
    tr('workloadsCount', { count: sum.value.tasks }),
    tr('podsCount', { count: sum.value.pods }),
    tr('runningCount', { count: sum.value.running }),
].join(' · '));
let seq = 0;

async function load() {
    if (!props.uid) return;
    const s = ++seq;
    loading.value = true;
    error.value = null;
    try {
        const r = await consumers(props.uid);
        if (s !== seq) return;
        tasks.value = r.tasks || [];
        open.value = tasks.value.length > 0 && tasks.value.length <= 3;
    } catch (e) {
        if (s !== seq) return;
        tasks.value = [];
        error.value = e;
    } finally {
        if (s === seq) loading.value = false;
    }
}

watch(() => props.uid, load, { immediate: true });
defineExpose({ load });
</script>

<style scoped>
.consumers { border-bottom: 1px solid var(--c-border); background: var(--c-panel); }
.head { display: flex; align-items: center; gap: var(--s-3); min-height: 34px; padding: 0 var(--s-4); }
.toggle { all: unset; display: flex; flex: 1; min-width: 0; align-items: center; flex-wrap: wrap; gap: 2px var(--s-3); padding: 6px 0; cursor: pointer; }
.toggle:focus-visible { outline: 2px solid var(--c-primary); outline-offset: 2px; }
.title { font-weight: 600; }
.meta { color: var(--c-text-3); }
.err { color: var(--c-error); }
.refresh { flex-shrink: 0; }
.chev { margin-left: auto; color: var(--c-text-3); transition: transform var(--ease); }
.toggle[aria-expanded='true'] .chev { transform: rotate(180deg); }
.body { max-height: 220px; overflow: auto; padding: 0 var(--s-4) var(--s-3); }
table { width: 100%; min-width: 540px; border-collapse: collapse; table-layout: fixed; }
th { text-align: left; font-weight: 600; color: var(--c-text-2); background: var(--c-th-bg); padding: 6px var(--s-2); position: sticky; top: 0; }
td { padding: 6px var(--s-2); border-top: 1px solid var(--c-border); vertical-align: top; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
th:nth-child(1) { width: 18%; } th:nth-child(2) { width: 28%; } th:nth-child(3) { width: 84px; } th:nth-child(4) { width: 72px; } th:nth-child(6) { width: 96px; }
.task { display: table-cell; }
.task .name { display: block; font-weight: 600; overflow: hidden; text-overflow: ellipsis; }
.task .kind { color: var(--c-text-3); font-size: 11px; }
.mono { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 11.5px; }
.muted { color: var(--c-text-3); }
.mnt { display: flex; gap: 6px; align-items: center; min-width: 0; }
.mnt .path { overflow: hidden; text-overflow: ellipsis; }
.ro { flex-shrink: 0; font-family: inherit; font-size: 11px; color: var(--c-info); background: var(--c-info-bg); padding: 0 4px; border-radius: var(--r-base); }
</style>
