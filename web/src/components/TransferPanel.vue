<template>
    <aside v-if="summary.visible" class="float" :class="[open ? 'is-open' : 'is-collapsed', 'tone-' + summary.tone]" :aria-label="tr('tasks')">
        <button v-if="!open" class="pill" type="button" :aria-expanded="false" aria-controls="task-window" @click="open = true">
            <span class="ring" :class="{ spin: summary.indeterminate }" :style="ringStyle" aria-hidden="true"><i /></span>
            <span class="pill-text">
                <span class="pill-main">{{ summary.text }}</span>
                <span v-if="summary.current" class="pill-sub" :title="summary.current">{{ summary.current }}</span>
            </span>
            <el-icon class="chev"><ArrowUp /></el-icon>
        </button>
        <section v-else id="task-window" class="window" role="dialog" :aria-label="tr('taskList')">
            <header class="head">
                <span class="title">{{ tr('tasks') }}</span>
                <span class="meta" :class="'tone-' + summary.tone">{{ summary.text }}</span>
                <template v-if="bulk.canPause || bulk.canResume || bulk.canCancel">
                    <el-button v-if="bulk.canPause" link size="small" type="primary" @click="pauseAll(tasks)">{{ tr('pauseAll') }}</el-button>
                    <el-button v-else-if="bulk.canResume" link size="small" type="primary" @click="resumeAll(tasks)">{{ tr('resumeAll') }}</el-button>
                    <el-button v-if="bulk.canCancel" link size="small" type="danger" @click="confirmCancelAll">{{ tr('cancelAll') }}</el-button>
                </template>
                <el-button v-if="finished" link size="small" @click="clearFinished">{{ tr('clearFinished') }}</el-button>
                <button class="icon" type="button" :aria-label="tr('collapseTasks')" @click="open = false"><el-icon><ArrowDown /></el-icon></button>
            </header>
            <div v-if="summary.tone === 'active' && !summary.indeterminate" class="overall" :aria-label="tr('overallProgress', { pct: summary.pct })"><i :style="{ width: summary.pct + '%' }" /></div>
            <ul class="list">
            <li v-for="o in ops" :key="o.id" class="op" :class="'st-' + o.state">
                <div class="row">
                    <span class="name" :title="o.detail || o.name"><b>{{ operationLabel(o.kind) }}</b> {{ o.name }}<span v-if="o.detail" class="detail">{{ o.detail }}</span></span>
                    <span class="num size">{{ seconds(o) }}</span>
                    <span class="state">{{ opLabel(o) }}</span>
                    <span class="ops">
                        <el-button v-if="o.retryable" link type="primary" @click="$emit('retry-op', o.id)">{{ tr('retry') }}</el-button>
                        <el-button v-if="o.view && o.state === 'running'" link type="danger" @click="o.task.cancel()">{{ tr('cancel') }}</el-button>
                        <el-button v-if="['done', 'error', 'unknown'].includes(o.state)" link @click="$emit('dismiss-op', o.id)">{{ tr('dismiss') }}</el-button>
                    </span>
                </div>
                <div v-if="o.view && !o.view.indeterminate && o.state === 'running'" class="track" :aria-label="o.view.summary"><i class="fill" :style="{ width: o.view.pct + '%' }" /></div>
                <div v-else class="track" :class="{ indeterminate: o.state === 'running' }" :aria-label="opLabel(o)"><i /></div>
                <div v-if="o.view && o.detail" class="hint" :title="o.detail">{{ o.state === 'running' ? o.detail : o.view.summary }}</div>
                <div v-if="!o.view && o.state === 'running' && o.slow" class="hint">{{ tr(o.kind === 'delete' ? 'slowDelete' : 'slowOperation') }}</div>
                <div v-if="o.state === 'unknown'" class="hint warn">{{ tr('unknownHint') }}</div>
                <div v-if="o.state === 'error'" class="err">{{ o.message || tr('unknownError') }}</div>
            </li>
            <li v-for="t in tasks" :key="t.key" :class="'st-' + t.state">
                <div class="row">
                    <span class="name" :title="t.path"><b>{{ tr(t.group ? 'uploadFolder' : 'upload') }}</b> {{ t.name }}</span>
                    <span v-if="!t.group" class="num size">{{ formatBytes(t.sent) }} / {{ formatBytes(t.total) }}</span>
                    <span v-else class="size" />
                    <span class="state">{{ tr(t.state === 'error' ? 'failed' : t.state) }}</span>
                    <span class="ops">
                        <el-button v-if="t.state === 'uploading'" link type="primary" @click="t.task.pause()">{{ tr('pause') }}</el-button>
                        <el-button v-if="t.state === 'paused' || t.state === 'error'" link type="primary" @click="t.resume ? t.resume() : t.task.start()">{{ tr(t.state === 'error' ? 'retry' : 'resume') }}</el-button>
                        <el-button v-if="['uploading', 'paused', 'error', 'queued'].includes(t.state) && t.state !== 'preparing'" link type="danger" @click="t.cancel ? t.cancel() : t.task.cancel()">{{ tr('cancel') }}</el-button>
                        <el-button v-if="['done', 'cancelled'].includes(t.state)" link @click="$emit('dismiss', t.key)">{{ tr('dismiss') }}</el-button>
                    </span>
                </div>
                <el-progress :percentage="pct(t.sent, t.total)" :show-text="false" :stroke-width="3" :indeterminate="t.state === 'preparing'" :duration="1" :status="t.state === 'error' ? 'exception' : t.state === 'done' ? 'success' : ''" />
                <div v-if="t.group && t.count" class="hint num">{{ tr('filesProgress', { done: t.done, total: t.count }) }} · {{ formatBytes(t.sent) }} / {{ formatBytes(t.total) }}<template v-if="t.failed?.length"> · {{ tr('failedCount', { count: t.failed.length }) }}</template></div>
                <div v-if="t.stage" class="hint">{{ t.stage() }}</div>
                <div v-if="t.group && t.state === 'uploading' && t.current" class="hint" :title="t.current">{{ tr('uploadingFile', { path: t.current }) }}</div>
                <div v-if="t.state === 'uploading'" class="hint num">{{ t.speed === null ? tr('measuringSpeed') : formatSpeed(t.speed) }}<template v-if="t.group && t.fileRate > 0"> · {{ tr('fileRate', { rate: t.fileRate < 10 ? t.fileRate.toFixed(1) : Math.round(t.fileRate) }) }}</template><template v-if="etaSeconds(t) !== null"> · {{ tr('timeRemaining', { time: eta(t) }) }}</template></div>
                <div v-if="t.error" class="err">{{ errorText(t.error) }}</div>
                <div v-else-if="t.dirFailures?.length" class="err">{{ folderFailure(t.dirFailures, 'createDirsFailed') }}</div>
                <div v-else-if="t.failed?.length" class="err">{{ folderFailure(t.failed) }}</div>
            </li>
        </ul>
        </section>
    </aside>
</template>

<script setup>
import { computed, onBeforeUnmount, ref, watch } from 'vue';
import { ArrowDown, ArrowUp } from '@element-plus/icons-vue';
import { operationLabel, taskSummary } from '../taskSummary.js';
import { bulkState, pauseAll, resumeAll, cancelAll } from '../bulk.js';
import { ElMessageBox } from 'element-plus';
import { formatBytes } from '../status.js';
import { formatSpeed, etaSeconds } from '../speed.js';
import { errorText, tr } from '../i18n.js';
import { folderFailure } from '../folderUpload.js';

const props = defineProps({ tasks: Array, ops: { type: Array, default: () => [] } });
const emit = defineEmits(['dismiss', 'dismiss-op', 'retry-op']);
const open = ref(false); // collapsed by default: the pill shows progress
const summary = computed(() => taskSummary(props.tasks, props.ops));
// Bulk actions cover uploads only: move/copy/chmod jobs are cancelled one by one from their own row.
const bulk = computed(() => bulkState(props.tasks));
async function confirmCancelAll() {
    const n = props.tasks.filter((t) => ['uploading', 'queued', 'paused', 'error'].includes(t.state)).length;
    const ok = await ElMessageBox.confirm(tr('cancelAllBody', { count: n }), tr('cancelAllTitle'), { type: 'warning', confirmButtonText: tr('cancelAll'), cancelButtonText: tr('back') }).catch(() => false);
    if (ok) cancelAll(props.tasks);
}
// Conic ring: the share of uploaded bytes; a spinning arc when only byte-less operations run.
const ringStyle = computed(() => ({ '--p': (summary.value.indeterminate ? 25 : summary.value.pct) + '%' }));
const finished = computed(() => props.tasks.some((t) => ['done', 'cancelled'].includes(t.state)) || props.ops.some((o) => o.state === 'done'));
function clearFinished() {
    for (const t of props.tasks) if (['done', 'cancelled'].includes(t.state)) emit('dismiss', t.key);
    for (const o of props.ops) if (o.state === 'done') emit('dismiss-op', o.id);
}
const activeOps = computed(() => props.ops.filter((o) => o.state === 'running'));
const pct = (a, b) => (b ? Math.min(100, Math.round((a / b) * 100)) : 100);
const opLabel = (o) => o.view
    ? o.view.label + (o.state === 'running' ? ` ${o.view.pct}%` : '')
    : tr(({ queued: 'queued', running: o.slow ? 'processing' : 'submitting', done: 'done', error: 'failed', unknown: 'unknownResult' })[o.state]);

// Ticks once per second only while an operation is running, so the elapsed time stays live.
const tick = ref(0);
let timer = null;
watch(() => activeOps.value.length, (n) => {
    if (n && !timer) timer = setInterval(() => tick.value++, 1000);
    if (!n && timer) { clearInterval(timer); timer = null; }
}, { immediate: true });
onBeforeUnmount(() => timer && clearInterval(timer));
// Remaining time from the current speed, rounded so it does not jump every update.
const eta = (t) => {
    const s = Math.max(0, etaSeconds(t) ?? 0);
    if (s < 60) return tr('seconds', { value: Math.ceil(s) });
    if (s < 3600) return tr('minutes', { value: Math.ceil(s / 60) });
    return tr('hours', { value: (s / 3600).toFixed(1) });
};
const seconds = (o) => {
    tick.value;
    const ms = o.startedAt && o.state === 'running' ? Date.now() - o.startedAt : o.elapsed;
    return tr('seconds', { value: (ms / 1000).toFixed(ms < 10000 ? 1 : 0) });
};

// Stay collapsed for routine progress; open by itself only when something newly needs the user's attention.
watch(() => summary.value.tone, (t, prev) => { if (t === 'attention' && prev !== 'attention') open.value = true; });
// Esc collapses the window.
const onKey = (e) => { if (e.key === 'Escape' && open.value) open.value = false; };
window.addEventListener('keydown', onKey);
onBeforeUnmount(() => window.removeEventListener('keydown', onKey));
</script>

<style scoped>
.float { position: fixed; right: 20px; bottom: 20px; z-index: 2000; font-size: var(--fs-body, 12px); }
.pill { all: unset; box-sizing: border-box; display: flex; align-items: center; gap: 10px; max-width: 360px; min-width: 220px; padding: 8px 12px 8px 10px; background: #fff; border: 1px solid var(--c-border); border-radius: 20px; box-shadow: 0 6px 20px rgba(15, 23, 42, 0.12); cursor: pointer; }
.pill:hover { border-color: var(--c-primary); }
.pill:focus-visible { outline: 2px solid var(--c-primary); outline-offset: 2px; }
.pill-text { display: flex; flex-direction: column; min-width: 0; flex: 1; line-height: 1.35; }
.pill-main { font-weight: 600; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.pill-sub { color: var(--c-text-3); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.tone-attention .pill-main, .meta.tone-attention { color: #8a6417; }
.tone-attention .pill { border-color: var(--c-warning); }
.tone-done .pill-main { color: var(--c-success); }
.ring { --p: 0%; flex-shrink: 0; width: 22px; height: 22px; border-radius: 50%; background: conic-gradient(var(--ring, var(--c-primary)) var(--p), var(--c-th-bg) 0); display: grid; place-items: center; }
.ring i { width: 14px; height: 14px; border-radius: 50%; background: #fff; }
.tone-done .ring { --ring: var(--c-success); }
.tone-attention .ring { --ring: var(--c-warning); }
.ring.spin { animation: spin 0.9s linear infinite; }
@keyframes spin { to { transform: rotate(360deg); } }
.chev { color: var(--c-text-3); flex-shrink: 0; }
.window { width: 440px; max-height: min(60vh, 520px); display: flex; flex-direction: column; background: #fff; border: 1px solid var(--c-border); border-radius: 8px; box-shadow: 0 12px 32px rgba(15, 23, 42, 0.16); overflow: hidden; }
.head { display: flex; flex-wrap: wrap; align-items: center; gap: var(--s-2); padding: 10px 12px; border-bottom: 1px solid var(--c-border); }
.title { font-weight: 600; }
.head .el-button + .el-button { margin-left: 0; }
.meta { color: var(--c-text-3); flex: 1; min-width: 0; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.icon { all: unset; display: grid; place-items: center; width: 24px; height: 24px; border-radius: 4px; color: var(--c-text-3); cursor: pointer; }
.icon:hover { background: var(--c-th-bg); }
.icon:focus-visible { outline: 2px solid var(--c-primary); }
.overall { height: 3px; background: var(--c-th-bg); }
.overall i { display: block; height: 100%; background: var(--c-primary); transition: width 0.3s ease; }
.list { list-style: none; margin: 0; padding: var(--s-3); overflow: auto; display: grid; gap: var(--s-2); }
li { background: #fff; border: 1px solid var(--c-border); border-radius: var(--r-panel); padding: var(--s-2) var(--s-3); display: grid; gap: 6px; }
.row { display: grid; grid-template-columns: minmax(0, 1fr) auto auto auto; gap: var(--s-2); align-items: center; }
.name { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.name b { font-weight: 600; margin-right: 4px; }
.detail { color: var(--c-text-3); margin-left: 6px; }
.size, .state { color: var(--c-text-3); white-space: nowrap; }
.st-error .state, .err { color: var(--c-error); }
.st-unknown .state { color: #8a6417; }
.st-done .state { color: var(--c-success); }
.st-running .state, .st-uploading .state { color: var(--c-primary); }
.ops { display: flex; gap: var(--s-2); }
.ops .el-button + .el-button { margin-left: 0; }
.hint { color: var(--c-text-3); line-height: 1.5; }
.hint, .err { overflow-wrap: anywhere; }
.hint.warn { color: #8a6417; }
.track { height: 3px; border-radius: 2px; background: var(--c-th-bg); overflow: hidden; position: relative; }
.track i { position: absolute; inset: 0; background: var(--c-text-3); }
.track i.fill { right: auto; background: var(--c-primary); transition: width 0.3s ease; }
.st-done .track i { background: var(--c-success); }
.st-error .track i { background: var(--c-error); }
.st-unknown .track i { background: var(--c-warning); }
.track.indeterminate i { background: var(--c-primary); width: 30%; animation: slide 1.1s ease-in-out infinite; }
@keyframes slide { from { transform: translateX(-100%); } to { transform: translateX(340%); } }
@media (prefers-reduced-motion: reduce) { .ring.spin, .track.indeterminate i { animation: none; } .track.indeterminate i { width: 100%; opacity: 0.5; } }
@media (max-width: 560px) {
    .window { width: calc(100vw - 24px); }
    .float { right: 12px; bottom: 12px; }
    .row { grid-template-columns: minmax(0, 1fr) auto auto; }
    .row .name { grid-column: 1 / -1; }
}
</style>
