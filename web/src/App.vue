<template>
    <header class="app-bar">
        <strong>pvcTree</strong>
        <LanguageSwitch />
    </header>
    <LoginGate v-if="!authed" @ok="onLogin" />
    <div v-else class="shell" @dragover.prevent="dragging = writable" @dragleave.self="dragging = false" @drop.prevent="onDrop">
        <PvcList ref="pvcListRef" v-model="uid" :pvcs="pvcs" :loading="false" :connecting="conn === 'connecting' ? uid : ''" />
        <DirTree ref="treeRef" :uid="uid" :root-label="pvc?.name" :current="path" @open="open" />

        <main class="files">
            <template v-if="pvc">
                <div class="toolbar">
                    <el-breadcrumb separator="/" :aria-label="tr('breadcrumb')">
                        <el-breadcrumb-item v-for="(c, i) in crumbs" :key="c.path">
                            <a v-if="i < crumbs.length - 1 || searching" @click="open(c.path)">{{ c.name }}</a>
                            <span v-else>{{ c.name }}</span>
                        </el-breadcrumb-item>
                    </el-breadcrumb>
                    <div v-if="selected.length" class="selbar" role="toolbar" :aria-label="tr('batchActions')">
                        <span class="num">{{ tr('selected', { count: selected.length }) }}</span>
                        <el-button :disabled="!writable" @click="openTransfer('move', selected)">{{ tr('moveTo') }}</el-button>
                        <el-button :disabled="!canRead" @click="openTransfer('copy', selected)">{{ tr('copyTo') }}</el-button>
                        <el-button :disabled="!writable" @click="openPerm(selected)">{{ tr('permissions') }}</el-button>
                        <el-button type="danger" :disabled="!writable" @click="removeSelected">{{ tr('delete') }}</el-button>
                        <el-button @click="sel.clear()">{{ tr('clearSelection') }}</el-button>
                    </div>
                    <div v-else class="actions">
                        <el-input v-model="query" :disabled="!canRead" class="search" :placeholder="tr('findFile')" :prefix-icon="Search" clearable @keyup.enter="runSearch" @clear="searching = false" />
                        <el-tooltip :content="writeHint" :disabled="writable" placement="bottom">
                            <span><el-dropdown split-button type="primary" :disabled="!writable" @click="fileInput.click()" @command="(c) => (c === 'dir' ? pickDir() : fileInput.click())">
                                <el-icon class="up-icon"><Upload /></el-icon>{{ tr('upload') }}
                                <template #dropdown><el-dropdown-menu><el-dropdown-item command="file">{{ tr('uploadFile') }}</el-dropdown-item><el-dropdown-item command="dir">{{ tr('uploadFolder') }}</el-dropdown-item></el-dropdown-menu></template>
                            </el-dropdown></span>
                        </el-tooltip>
                        <el-tooltip :content="writeHint" :disabled="writable" placement="bottom">
                            <span><el-button :icon="FolderAdd" :disabled="!writable" @click="createDir">{{ tr('newDir') }}</el-button></span>
                        </el-tooltip>
                        <el-tooltip :content="tr('refreshDir')" placement="bottom">
                            <el-button :icon="Refresh" :aria-label="tr('refresh')" :disabled="!canRead" @click="reload(); consumersRef?.load()" />
                        </el-tooltip>
                        <input ref="fileInput" type="file" multiple hidden @change="onPick" />
                        <input ref="dirInput" type="file" webkitdirectory multiple hidden @change="onPickDir" />
                    </div>
                </div>

                <div v-if="policy" class="status policy" :class="'tone-' + policy.tone" role="note">
                    <span class="lead">{{ policy.text }}</span>
                    <span class="meta">{{ tr('policyLabels') }}</span>
                </div>
                <ConsumersPanel v-if="canRead" ref="consumersRef" :uid="uid" />

                <div v-if="searching" class="status" role="status">
                    <span class="lead">{{ tr(searchTruncated ? 'foundLimited' : 'found', { query, count: hits.length }) }}</span>
                    <span v-if="searchTruncated" class="meta">{{ tr('narrowSearch', { count: hits.length }) }}</span>
                    <span class="meta">{{ tr(searchCoverage === 'Complete' ? 'searchedAll' : 'searchedIndex') }}</span>
                </div>
                <div v-else-if="conn === 'connecting' && !banner.lead" class="status tone-info" role="status">
                    <span class="lead"><i class="spin" />{{ tr('connecting') }}</span>
                    <span class="meta">{{ tr('firstMount') }}</span>
                </div>
                <div v-else-if="banner.lead" class="status" :class="'tone-' + banner.tone" role="status">
                    <span class="lead">{{ banner.lead }}</span>
                    <span v-for="m in banner.meta" :key="m" class="meta">{{ m }}</span>
                    <span v-if="conn === 'connecting'" class="connecting" role="status"><i class="spin" />{{ tr('connecting') }}</span>
                </div>

                <section class="table-wrap" v-loading="loading">
                    <div v-if="errorView" class="empty" :aria-busy="!!errorView.busy">
                        <i v-if="errorView.busy" class="spin big" />
                        <h3>{{ errorView.title }}</h3>
                        <p>{{ errorView.body }}</p>
                        <el-button v-if="errorView.action" type="primary" plain @click="errorView.action.run()">{{ errorView.action.label }}</el-button>
                    </div>
                    <div v-else-if="!loading && !tableRows.length" class="empty">
                        <h3>{{ tr(searching ? 'noMatches' : 'emptyDirectory') }}</h3>
                        <p v-if="searching && searchCoverage !== 'Complete'">{{ tr('searchIncomplete') }}</p>
                        <p v-else-if="!searching && writable">{{ tr('emptyUpload') }}</p>
                    </div>
                    <el-auto-resizer v-else>
                        <template #default="{ height, width }">
                            <el-table-v2
                                :columns="columns"
                                :data="tableRows"
                                :width="width"
                                :height="height"
                                :fixed="width < columnsWidth"
                                :row-height="40"
                                :header-height="36"
                                :row-key="'key'"
                                @end-reached="more"
                            />
                        </template>
                    </el-auto-resizer>
                    <div v-if="dragging" class="drop">{{ tr('dropTo', { path }) }}</div>
                </section>
                <footer class="foot num">
                    <template v-if="searching">{{ tr('shown', { count: hits.length }) }}</template>
                    <template v-else>{{ tr('loaded', { count: rows.length }) }}<span v-if="hasMore">{{ tr('scrollMore') }}</span></template>
                </footer>
            </template>
            <div v-else class="empty pick"><h3>{{ tr('selectVolume') }}</h3><p>{{ tr('selectVolumeHint') }}</p></div>
        </main>

        <TransferDialog v-model="dlg.transfer" :kind="dlg.kind" :src-uid="uid" :items="dlg.items" :pvcs="pvcs" @submit="runTransfer" />
        <PermDialog v-model="dlg.perm" :items="dlg.items" @submit="runPerm" />
        <TransferPanel :tasks="transfers" :ops="ops" @dismiss="dismiss" @dismiss-op="dismissOp" @retry-op="retryOp" />
    </div>
</template>

<script setup>
import { computed, h, reactive, ref, shallowRef, watch } from 'vue';
import { ElButton, ElCheckbox, ElIcon, ElMessage, ElMessageBox } from 'element-plus';
import { Selection, deleteSummary } from './selection.js';
import { Document, Folder, FolderAdd, Loading, Refresh, Search, Upload } from '@element-plus/icons-vue';
import LanguageSwitch from './components/LanguageSwitch.vue';
import PvcList from './components/PvcList.vue';
import DirTree from './components/DirTree.vue';
import LoginGate from './components/LoginGate.vue';
import TransferPanel from './components/TransferPanel.vue';
import ConsumersPanel from './components/ConsumersPanel.vue';
import TransferDialog from './components/TransferDialog.vue';
import PermDialog from './components/PermDialog.vue';
import { JobTask, jobView } from './jobs.js';
import { Limiter, MAX_SMALL_UPLOADS, limiterFor } from './limiter.js';
import { SpeedMeter } from './speed.js';
import { planFolderUploadAsync, filesFromDrop, leafDirs, batches, MKDIRS_BATCH } from './folder.js';
import { FolderUpload } from './folderUpload.js';
import { ElDropdown, ElDropdownMenu, ElDropdownItem } from 'element-plus';
import { MoreFilled } from '@element-plus/icons-vue';
import * as api from './api.js';
import { uuid } from './rand.js';
import { can, policyNote, defaultConsistency } from './policy.js';
import { mergeByKey, Poller } from './refresh.js';
import { connect, needsConnect } from './connect.js';
import { onBeforeUnmount } from 'vue';
import { DirPager } from './pager.js';
import { OpTask, removeWhenDone } from './ops.js';
import { UploadTask, DEFAULT_PART } from './upload.js';
import { banner as bannerOf, formatBytes, formatTime, joinPath, parentPath } from './status.js';
import { errorText, tr } from './i18n.js';
import { operationLabel } from './taskSummary.js';

const authed = ref(!!api.token.get());
const pvcs = ref([]);
const uid = ref('');
const path = ref('/');
const loading = ref(false);
const pager = shallowRef(null);
const rows = ref([]);
const page = ref({});
const failure = ref(null);
const treeRef = ref();
const consumersRef = ref();
// conn: '' | 'connecting' | 'connected' | 'failed' for the selected PVC. One loop at a time, cancelled on navigation.
const conn = ref('');
let connCtl = null;
function stopConnect() {
    connCtl?.abort();
    connCtl = null;
}
async function autoConnect() {
    const target = pvc.value;
    if (connCtl || !needsConnect(target, page.value)) return;
    const ctl = (connCtl = new AbortController());
    const owner = uid.value;
    const dir = path.value;
    const r = await connect({
        signal: ctl.signal,
        onState: (s) => { if (connCtl === ctl) conn.value = s; },
        fetchLive: () => api.listFiles(owner, { path: dir, consistency: 'live' }),
    });
    if (connCtl !== ctl) return;
    connCtl = null;
    if (r.ok) {
        const t = pvcs.value.find((p) => p.uid === owner);
        if (t && !['NodeServing', 'AgentServing'].includes(t.access)) t.access = 'AgentServing';
        if (owner === uid.value && dir === path.value) reload(undefined, { quiet: true });
    } else if (r.error && owner === uid.value && !rows.value.length) {
        failure.value = r.error;
    }
}
const pvcListRef = ref();
const fileInput = ref();
const dirInput = ref(null);
const dragging = ref(false);
const query = ref('');
const searching = ref(false);
const hits = ref([]);
const searchCoverage = ref('');
const searchTruncated = ref(false);
const transfers = ref([]);
const ops = ref([]);
const busy = computed(() => new Set(ops.value.filter((o) => o.state === 'running').map((o) => o.target)));

api.onUnauthorized.handler = () => { api.token.clear(); authed.value = false; poller.stop(); };

const pvc = computed(() => pvcs.value.find((p) => p.uid === uid.value));
const hasMore = computed(() => !!page.value.hasMore);
const policy = computed(() => (pvc.value ? policyNote(pvc.value) : null));
const canRead = computed(() => !!pvc.value && can(pvc.value, 'read'));
const writable = computed(() => !!pvc.value && can(pvc.value, 'write') && !!page.value.filesystemAvailable && pvc.value.access !== 'Unavailable');
const writeHint = computed(() => {
    if (!pvc.value) return '';
    if (!can(pvc.value, 'read')) return tr('policyRead');
    if (pvc.value.readOnly) return tr('readOnly');
    if (!can(pvc.value, 'write')) return tr('writeDisabledHint');
    if (pvc.value.access === 'Unavailable') return tr('writeQuarantined');
    if (!can(pvc.value, 'mount')) return tr('policyMount');
    return tr(conn.value === 'connecting' ? 'writeConnecting' : 'writeOffline');
});
const banner = computed(() => bannerOf(page.value, conn.value === 'connecting'));
const crumbs = computed(() => {
    const segs = path.value.split('/').filter(Boolean);
    return [{ name: pvc.value?.name, path: '/' }, ...segs.map((s, i) => ({ name: s, path: '/' + segs.slice(0, i + 1).join('/') }))];
});
const tableRows = computed(() => (searching.value
    ? hits.value.map((x) => ({ ...x.entry, key: x.path, full: x.path, loc: parentPath(x.path) }))
    : rows.value.map((e) => ({ ...e, key: e.name, full: joinPath(path.value, e.name) }))));

const errorView = computed(() => {
    const live = { label: tr('liveRead'), run: () => reload('live') };
    if (failure.value) {
        const c = failure.value.code;
        if (c === 'pvc_deleted') return { title: tr('deletingPVC'), body: tr('accessRevoked') };
        if (c === 'pvc_not_bound') return { title: tr('unboundPVC'), body: tr('unboundHint') };
        if (c === 'policy_read_denied') return { title: tr('policyRead'), body: tr('readDisabledHint') };
        if (c === 'policy_mount_denied') return { title: tr('error.policy_mount_denied'), body: tr('mountDeniedIndex'), action: { label: tr('browseIndex'), run: () => reload('index-only') } };
        if (c === 'quarantined' || c === 'timeout') return { title: tr('ioUnavailable'), body: tr('ioRetry'), action: { label: tr('retry'), run: () => reload() } };
        if (c === 'waiting_for_mount') return { title: tr('connecting'), body: tr('loadingMount'), busy: true };
        if (c === 'connect_timeout') return { title: tr('connectFailed'), body: tr('connectFailedHint'), action: { label: tr('reconnect'), run: () => reload('live') } };
        if (c === 'not_found') return { title: tr('missingDir'), body: tr('missingDirHint'), action: { label: tr('goUp'), run: () => open(parentPath(path.value)) } };
        return { title: tr('loadFailed'), body: errorText(failure.value), action: { label: tr('retry'), run: () => reload() } };
    }
    if (searching.value) return null;
    if (page.value.status === 'IndexMiss' && pvc.value && !can(pvc.value, 'mount')) return { title: tr('noIndexAvailable'), body: tr('mountDeniedNoIndex') };
    if (page.value.status === 'IndexMiss' && conn.value === 'connecting') return { title: tr('connecting'), body: tr('connectingNoIndex'), busy: true };
    if (page.value.status === 'IndexMiss') return { title: tr('noIndex'), body: tr('offlineNoIndex'), action: live };
    if (page.value.status === 'WaitingForMount') return { title: tr('connecting'), body: tr('loadingMount'), busy: true };
    return null;
});

const nameCell = (r) => h('span', { class: 'cell-name' + (r.type === 'directory' ? ' dir' : ''), title: r.full, onClick: () => r.type === 'directory' && open(r.full) }, [
    h(ElIcon, null, () => h(r.type === 'directory' ? Folder : Document)),
    h('span', { class: 'txt' }, r.name),
    r.loc && h('span', { class: 'loc' }, r.loc),
    busy.value.has(r.full) && h(ElIcon, { class: 'row-busy is-loading', title: tr('operationPending'), role: 'status', 'aria-label': tr('operationPending') }, () => h(Loading)),
]);
// Multi-select: a row can be selected when the volume is writable and no operation is running on it.
const sel = reactive(new Selection());
const selectable = (r) => writable.value && !busy.value.has(r.full);
const selected = computed(() => (sel.version, sel.items()));
watch(tableRows, (rs) => sel.prune(rs));
watch([uid, path, searching], () => sel.clear());
watch(writable, (w) => { if (!w) sel.clear(); });

const columns = computed(() => [
    {
        key: 'sel', width: 44, align: 'center',
        headerCellRenderer: () => {
            sel.version;
            const st = sel.headerState(tableRows.value, selectable);
            return h(ElCheckbox, {
                modelValue: st === 'all', indeterminate: st === 'some', disabled: !writable.value || !tableRows.value.length,
                'aria-label': tr('selectAll'), onChange: () => sel.toggleAll(tableRows.value, selectable),
            });
        },
        cellRenderer: ({ rowData: r }) => {
            sel.version;
            return h('span', { onClick: (e) => { e.stopPropagation(); if (selectable(r)) sel.toggle(r, { range: e.shiftKey, rows: tableRows.value }); } }, [
                h(ElCheckbox, { modelValue: sel.has(r), disabled: !selectable(r), 'aria-label': tr('selectEntry', { name: r.name }), style: 'pointer-events: none' }),
            ]);
        },
    },
    { key: 'name', title: tr('name'), dataKey: 'name', width: 250, minWidth: 120, flexGrow: 1, cellRenderer: ({ rowData }) => nameCell(rowData) },
    { key: 'size', title: tr('size'), dataKey: 'size', width: 90, align: 'right', cellRenderer: ({ rowData: r }) => h('span', { class: 'num' }, r.type === 'directory' ? '—' : formatBytes(r.size)) },
    { key: 'mtime', title: tr('modified'), dataKey: 'mtime', width: 135, cellRenderer: ({ rowData: r }) => h('span', { class: 'num muted' }, formatTime(r.mtime)) },
    {
        key: 'ops', title: tr('actions'), width: 216, minWidth: 208,
        cellRenderer: ({ rowData: r }) => h('span', { class: 'ops' }, [
            r.type === 'file' && h(ElButton, { link: true, type: 'primary', disabled: !canRead.value || (!page.value.filesystemAvailable && !searching.value), onClick: () => doDownload(r) }, () => tr('download')),
            h(ElButton, { link: true, type: 'primary', disabled: !writable.value || busy.value.has(r.full), onClick: () => doRename(r) }, () => tr('rename')),
            h(ElButton, { link: true, type: 'danger', disabled: !writable.value || busy.value.has(r.full), onClick: () => doRemove(r) }, () => tr('delete')),
            h(ElDropdown, { trigger: 'click', onCommand: (c) => rowCommand(c, r) }, {
                default: () => h(ElButton, { link: true, 'aria-label': tr('moreActions'), icon: MoreFilled }),
                dropdown: () => h(ElDropdownMenu, null, () => [
                    h(ElDropdownItem, { command: 'move', disabled: !writable.value || busy.value.has(r.full) }, () => tr('moveTo')),
                    h(ElDropdownItem, { command: 'copy', disabled: !canRead.value || busy.value.has(r.full) }, () => tr('copyTo')),
                    h(ElDropdownItem, { command: 'perm', disabled: !writable.value || busy.value.has(r.full) }, () => tr('ownership')),
                ]),
            }),
        ]),
    },
]);
const columnsWidth = computed(() => columns.value.reduce((total, column) => total + column.width, 0));

function onLogin(list) {
    pvcs.value = list;
    authed.value = true;
    uid.value = list.find((p) => p.access !== 'Deleting')?.uid || '';
    poller.start();
}

// Every 30s the PVC list is refreshed in place: objects keep their identity, so the selection,
// expanded tree, scroll position and panels stay. Only changed fields are re-rendered.
window.addEventListener('keydown', (e) => { if (e.key === 'Escape' && sel.size && !document.querySelector('.el-overlay')) sel.clear(); });
const REFRESH_MS = 30_000;
const poller = new Poller(async () => {
    const before = pvc.value && { access: pvc.value.access, policy: JSON.stringify(pvc.value.policy) };
    mergeByKey(pvcs.value, await api.listPvcs(), 'uid');
    pvcListRef.value?.refreshUsage();
    const cur = pvc.value;
    if (!cur) return;
    // Re-list the open directory quietly only when the selected PVC's channel or policy changed.
    if (before && (before.access !== cur.access || before.policy !== JSON.stringify(cur.policy))) reload(undefined, { quiet: true });
}, REFRESH_MS);
onBeforeUnmount(() => poller.stop());

// quiet: refresh in the background after a file operation, keeping the current rows on screen.
async function reload(consistency, { quiet = false } = {}) {
    if (!uid.value) return;
    if (!canRead.value) {
        pager.value = null;
        rows.value = [];
        page.value = {};
        failure.value = { code: 'policy_read_denied', message: '' };
        loading.value = false;
        return;
    }
    const c = consistency ?? defaultConsistency(pvc.value);
    const p = new DirPager(({ cursor }) => api.listFiles(uid.value, { path: path.value, cursor, consistency: c }));
    pager.value = p;
    if (!quiet) loading.value = true;
    failure.value = null;
    try {
        await p.load();
        if (pager.value !== p) return;
        rows.value = p.rows;
        page.value = p.page;
        autoConnect();
    } catch (e) {
        if (pager.value !== p) return;
        failure.value = e;
        if (e.code === 'waiting_for_mount') autoConnect();
        rows.value = [];
        page.value = {};
    } finally {
        if (pager.value === p) loading.value = false;
    }
}

async function more() {
    const p = pager.value;
    if (!p || searching.value || !p.hasMore) return;
    try {
        const r = await p.more();
        if (pager.value !== p) return;
        if (r === 'restarted') ElMessage.info(tr('directoryReloaded'));
        rows.value = p.rows;
        page.value = p.page;
    } catch (e) {
        ElMessage.error(tr('loadMoreFailed', { reason: errorText(e) }));
    }
}

function open(p) {
    searching.value = false;
    path.value = p;
}

async function runSearch() {
    if (!query.value.trim()) return (searching.value = false);
    loading.value = true;
    try {
        const sp = await api.search(uid.value, path.value, query.value.trim());
        hits.value = sp.hits;
        searchCoverage.value = sp.coverage;
        searchTruncated.value = sp.truncated;
        searching.value = true;
    } catch (e) {
        ElMessage.error(tr('searchFailed', { reason: errorText(e) }));
    } finally {
        loading.value = false;
    }
}

const nameRule = (v) => (!v || v.includes('/') || v === '.' || v === '..' ? tr('nameRule') : true);

async function createDir() {
    const { value } = await ElMessageBox.prompt(tr('dirName'), tr('newDir'), { inputValidator: nameRule, confirmButtonText: tr('create'), cancelButtonText: tr('cancel') }).catch(() => ({}));
    if (!value) return;
    const target = joinPath(path.value, value);
    track('mkdir', value, target, (k) => api.mkdir(uid.value, target, k), () => tr('created', { name: value }));
}

async function doRename(r) {
    const { value } = await ElMessageBox.prompt(tr('newName'), tr('renameEntry', { name: r.name }), { inputValue: r.name, inputValidator: nameRule, confirmButtonText: tr('confirm'), cancelButtonText: tr('cancel') }).catch(() => ({}));
    if (!value || value === r.name) return;
    track('rename', r.name, r.full, (k) => api.rename(uid.value, r.full, joinPath(parentPath(r.full), value), k), () => tr('renamed', { name: value }), `→ ${value}`);
}

async function confirmDelete(items) {
    const { title, body } = deleteSummary(items);
    return ElMessageBox.confirm(body, title, { type: 'warning', confirmButtonText: tr('delete'), confirmButtonClass: 'el-button--danger', cancelButtonText: tr('cancel') }).catch(() => false);
}

function trackDelete(r, context) {
    return track('delete', r.name, r.full, (k) => api.removeFile(context.uid, r.full, k), () => tr('deleted', { name: r.name }), r.type === 'directory' ? () => tr('directory') : '', context);
}

async function doRemove(r) {
    const context = { uid: uid.value, dir: path.value };
    if (await confirmDelete([r])) trackDelete(r, context);
}

// Each item is its own tracked operation, so one failure does not hide the others' results.
// ponytail: at most 4 deletes in flight; a server-side batch endpoint would cut round trips for very large selections.
async function removeSelected() {
    const context = { uid: uid.value, dir: path.value };
    const items = selected.value.filter(selectable);
    if (!items.length || !(await confirmDelete(items))) return;
    sel.clear();
    const queue = [...items];
    const worker = async () => {
        for (let r; (r = queue.shift()); ) {
            const item = trackDelete(r, context);
            if (item.state === 'running') await new Promise((res) => { const stop = watch(() => item.state, (s) => { if (s !== 'running') { stop(); res(); } }); });
        }
    };
    await Promise.all(Array.from({ length: Math.min(4, items.length) }, worker));
}

const dlg = reactive({ transfer: false, perm: false, kind: 'copy', items: [] });
function openTransfer(kind, items) { Object.assign(dlg, { kind, items: [...items], transfer: true }); }
function openPerm(items) { Object.assign(dlg, { items: [...items], perm: true }); }
function rowCommand(c, r) { if (c === 'perm') openPerm([r]); else openTransfer(c, [r]); }

const selectionName = (items) => items.length === 1 ? items[0].name : tr('itemsCount', { count: items.length });
// A job shows in the floating task window like any other operation: polled until done, then the list refreshes.
function trackJob(job, label, dirs) {
    const owner = uid.value;
    const started = Date.now();
    const item = reactive({
        id: 'job-' + job.id, kind: job.kind, target: '', state: 'running', slow: false, elapsed: 0, startedAt: started, retryable: false, job, task: null,
        get name() { return label(); },
        get view() { return jobView(this.job); },
        get detail() { return this.job.current || this.view.summary; },
        get message() {
            const failed = this.job.failed || [];
            const reasons = failed.slice(0, 3).map((f) => `${f.path}: ${errorText(f.code)}`).join(tr('errorSeparator'));
            return reasons + (failed.length > 3 ? tr('moreFailures', { count: failed.length - 3 }) : '');
        },
    });
    const t = new JobTask({
        api: api.jobs, job,
        onChange: (j) => {
            item.job = j;
            if (!item.endedAt) item.elapsed = Date.now() - started;
            if (item.view.terminal) {
                if (!item.endedAt) item.endedAt = Date.now();
                item.state = j.state === 'done' && !(j.failed || []).length ? 'done' : j.state === 'cancelled' ? 'done' : 'error';
                if (item.state === 'done') { ElMessage.success(tr('completedAction', { action: operationLabel(j.kind), summary: item.view.summary })); removeWhenDone(item, () => dismissOp(item.id)); }
                for (const d of dirs) if (d.uid === owner || d.uid === uid.value) refreshAfterChange(d.uid, d.dir);
            }
        },
    });
    item.task = { retry: () => {}, cancel: () => t.cancel() };
    ops.value.unshift(item);
    t.start();
}

async function runTransfer({ kind, dst, conflict }) {
    const items = dlg.items;
    sel.clear();
    try {
        const job = await api.jobs.create(uid.value, { kind, paths: items.map((r) => r.full), dst, conflict });
        const target = `${pvcs.value.find((p) => p.uid === dst.uid)?.name || ''}:${dst.dir}`;
        trackJob(job, () => `${selectionName(items)} → ${target}`, [{ uid: uid.value, dir: path.value }, { uid: dst.uid, dir: dst.dir }]);
    } catch (e) {
        ElMessage.error(tr('failedAction', { action: operationLabel(kind), reason: errorText(e) }));
    }
}

async function runPerm(req) {
    const items = dlg.items;
    sel.clear();
    const paths = items.map((r) => r.full);
    if (!req.recursive) {
        track('chmod', () => selectionName(items), paths[0], (k) => api.chmod(uid.value, { paths, ...req }, k), () => tr('permissionsUpdated'));
        return;
    }
    try {
        const job = await api.chmod(uid.value, { paths, ...req });
        trackJob(job, () => selectionName(items), [{ uid: uid.value, dir: path.value }]);
    } catch (e) {
        ElMessage.error(tr('failedAction', { action: operationLabel('chmod'), reason: errorText(e) }));
    }
}

async function doDownload(r) {
    try {
        await api.download(uid.value, r.full, r.name);
    } catch (e) {
        ElMessage.error(tr('downloadFailed', { reason: errorText(e) }));
    }
}

// Runs a file operation in the task panel instead of blocking the page; the affected row shows a spinner.
function track(kind, name, target, run, okMsg, detail = '', context = { uid: uid.value, dir: path.value }) {
    const owner = context.uid;
    const dir = context.dir;
    const item = reactive({
        id: '', kind, target, state: 'queued', slow: false, elapsed: 0, retryable: false, error: null, task: null,
        get name() { return typeof name === 'function' ? name() : name; },
        get detail() { return typeof detail === 'function' ? detail() : detail; },
        get message() { return this.error ? errorText(this.error) : ''; },
    });
    const task = new OpTask({
        kind, name: item.name, detail: item.detail,
        run,
        onChange: (t) => {
            Object.assign(item, { id: t.id, state: t.state, slow: t.slow, retryable: t.retryable, error: t.error });
            if (t.state === 'done') {
                ElMessage.success(okMsg());
                refreshAfterChange(owner, dir);
                removeWhenDone(item, () => dismissOp(item.id));
            }
            if (t.state === 'error' || t.state === 'unknown') refreshAfterChange(owner, dir);
        },
    });
    Object.defineProperty(item, 'elapsed', { get: () => task.elapsed, enumerable: true });
    item.task = task;
    item.id = task.id;
    ops.value.unshift(item);
    task.start();
    return item;
}

async function refreshAfterChange(owner, dir) {
    if (owner !== uid.value) return;
    if (searching.value) await runSearch();
    if (dir === path.value) await reload(undefined, { quiet: true });
    treeRef.value?.refresh(dir);
}

function retryOp(id) { ops.value.find((o) => o.id === id)?.task.retry(); }
function dismissOp(id) { ops.value = ops.value.filter((o) => o.id !== id); }

const uploads = new Limiter(); // files bigger than one part
const smallUploads = new Limiter(MAX_SMALL_UPLOADS); // one-part files: one request each
const poolFor = (file) => limiterFor(file.size, DEFAULT_PART, { big: uploads, small: smallUploads });
function enqueue(files, targets) {
    const added = [];
    files.forEach((file, i) => {
        const target = targets ? targets[i] : joinPath(path.value, file.name);
        const owner = uid.value;
        const dir = path.value;
        const item = reactive({ key: uuid(), name: file.name, path: target, state: 'queued', sent: 0, total: file.size, error: '', task: null, speed: null });
        const meter = new SpeedMeter();
        item.task = new UploadTask({
            api: api.uploads, uid: owner, path: target, file,
            onProgress: (s) => {
                Object.assign(item, { state: s.state, sent: s.sent, error: s.error });
                // Speed over the last few seconds; only while bytes are moving (paused, queued and finished show none).
                if (s.state === 'uploading') { const now = performance.now(); meter.sample(now, s.sent); item.speed = meter.rate(now); }
                else { meter.reset(); item.speed = null; }
                if (s.state === 'done' && owner === uid.value && dir === path.value) reload();
            },
        });
        // Through the limiter: at most 5 files upload at once, the rest show "排队" until a slot frees up.
        const runner = { run: () => item.task.start() };
        const pool = poolFor(file);
        item.resume = () => { if (pool.waiting(runner)) return; item.hold = false; item.state = 'queued'; pool.add(runner); };
        item.cancel = () => { pool.remove(runner); item.task.cancel(); };
        // "全部暂停" on a file still waiting for a slot: take it out of the queue and show it as paused (nothing was sent yet).
        item.holdQueued = () => { pool.remove(runner); item.state = 'paused'; };
        added.push(item);
        pool.add(runner);
    });
    // one assignment instead of one unshift per file: unshift on a reactive array re-indexes everything each time (O(n²))
    transfers.value = added.reverse().concat(transfers.value);
}
function onPick(e) { enqueue([...e.target.files]); e.target.value = ''; }

// Folder upload: create the directory tree first (parents before children), then queue the files like any other upload.
// A top-level folder that already exists asks for 重命名 / 合并 / 跳过 first; only known OS junk (.DS_Store, Thumbs.db…) is skipped.
async function uploadFolder(files) {
    if (!files.length) return;
    const owner = uid.value;
    const dir = path.value;
    const taken = new Set(rows.value.map((r) => r.name));
    const roots = [...new Set(files.map((f) => String(f.relPath || f.webkitRelativePath || f.name).split('/')[0]))];
    const clash = roots.filter((r) => taken.has(r));
    let conflict = 'rename';
    if (clash.length) {
        conflict = await ElMessageBox.confirm(tr('folderConflictBody', { names: clash.join(tr('listSeparator')) }), tr('folderConflictTitle'), {
            distinguishCancelAndClose: true, confirmButtonText: tr('uploadRenamed'), cancelButtonText: tr('mergeFolders'), type: 'warning',
        }).then(() => 'rename', (act) => (act === 'cancel' ? 'overwrite' : null));
        if (!conflict) return;
    }
    // the entry shows up at once and tells what it is doing, so a big folder never looks stuck
    const entry = reactive({
        key: uuid(), group: true, names: roots, state: 'preparing', stage: () => tr('planFiles', { count: files.length }),
        get name() { return this.names.length === 1 ? this.names[0] : tr('foldersCount', { count: this.names.length }); },
        get path() { return this.names.length === 1 ? joinPath(dir, this.names[0]) : dir; },
        count: 0, done: 0, sent: 0, total: 0, failed: [], current: '', error: null, dirFailures: [], speed: null, task: { pause() {}, cancel() {} },
    });
    transfers.value = [entry, ...transfers.value];
    await new Promise((r) => setTimeout(r, 0)); // let the entry render before the planning work
    const plan = await planFolderUploadAsync(dir, files.map((f) => ({ name: f.name, size: f.size, relPath: f.relPath || f.webkitRelativePath || f.name, raw: f })), { taken, conflict },
        { onProgress: (n, total) => { entry.stage = () => tr('planProgress', { done: n, total }); } });
    if (!plan.files.length) { entry.state = 'done'; entry.stage = () => tr('emptyFolderUpload'); return; }
    Object.assign(entry, { names: plan.roots.map((r) => plan.renamed[r] || r), count: plan.files.length, total: plan.bytes });
    // directories: one request per 2000 leaves; the agent creates the parents
    const leaves = leafDirs(plan.dirs);
    const chunks = batches(leaves, MKDIRS_BATCH);
    const key = uuid();
    try {
        for (const [i, b] of chunks.entries()) {
            entry.stage = () => tr('creatingDirs', { done: Math.min((i + 1) * MKDIRS_BATCH, leaves.length), total: leaves.length, dirs: plan.dirs.length });
            const r = await api.mkdirs(owner, b, key + '-' + i);
            if (r.failed?.length) { Object.assign(entry, { state: 'error', stage: null, dirFailures: r.failed }); return; }
        }
    } catch (e) {
        Object.assign(entry, { state: 'error', stage: null, error: e });
        return;
    }
    if (owner === uid.value && dir === path.value) reload(undefined, { quiet: true });
    entry.stage = null;
    const meter = new SpeedMeter();
    const fileMeter = new SpeedMeter(10000); // files per second over 10 s: small files are latency-bound
    const g = new FolderUpload({
        name: entry.name, items: plan.files.map((x) => ({ file: x.file.raw, path: x.path })), limiter: uploads, limiterFor: poolFor,
        makeTask: ({ path: p, file, onProgress }) => new UploadTask({ api: api.uploads, uid: owner, path: p, file, onProgress }),
        onChange: (s) => {
            Object.assign(entry, { state: s.state, sent: s.sent, done: s.done, failed: s.failed, current: s.current });
            if (s.state === 'uploading') { const now = performance.now(); meter.sample(now, s.sent); entry.speed = meter.rate(now); fileMeter.sample(now, s.done); entry.fileRate = fileMeter.rate(now); }
            else { meter.reset(); fileMeter.reset(); entry.speed = null; entry.fileRate = null; }
            if ((s.state === 'done' || s.state === 'error') && owner === uid.value && dir === path.value) reload(undefined, { quiet: true });
        },
    });
    Object.assign(entry, { task: g.task, resume: () => g.resume(), cancel: () => g.cancel(), holdQueued: () => g.pause() });
    g.start();
    if (plan.skipped) ElMessage.info(tr('skippedSystem', { count: plan.skipped }));
}
// The browser reads the whole chosen folder before "change" fires; for tens of thousands of files that takes a while and the
// page cannot see progress. Show that it is waiting, from the moment the dialog closes until the list arrives.
let pickWait = null;
function pickDir() {
    dirInput.value.click();
    const onFocus = () => {
        window.removeEventListener('focus', onFocus);
        setTimeout(() => {
            if (pickWait || !dirInput.value || dirInput.value.files?.length) return;
            pickWait = reactive({ key: uuid(), group: true, get name() { return tr('readFolder'); }, path: path.value, state: 'preparing', stage: () => tr('readingFolderHint'), count: 0, done: 0, sent: 0, total: 0, failed: [], task: { pause() {}, cancel() {} } });
            transfers.value = [pickWait, ...transfers.value];
        }, 300);
    };
    window.addEventListener('focus', onFocus);
    dirInput.value.addEventListener('cancel', () => clearPickWait(), { once: true }); // dialog closed without a choice
}
function clearPickWait() {
    if (pickWait) transfers.value = transfers.value.filter((t) => t !== pickWait);
    pickWait = null;
}
function onPickDir(e) { const files = [...e.target.files]; e.target.value = ''; clearPickWait(); uploadFolder(files); }
async function onDrop(e) {
    dragging.value = false;
    if (!writable.value) return;
    const items = [...(e.dataTransfer.items || [])];
    const hasDir = items.some((it) => it.webkitGetAsEntry?.()?.isDirectory);
    if (!hasDir) { enqueue([...e.dataTransfer.files].filter((f) => f.size || f.type)); return; }
    const reading = reactive({ key: uuid(), group: true, get name() { return tr('readFolder'); }, path: path.value, state: 'preparing', stage: () => tr('readingFolder'), count: 0, done: 0, sent: 0, total: 0, failed: [], task: { pause() {}, cancel() {} } });
    transfers.value = [reading, ...transfers.value];
    const all = await filesFromDrop(items, { onProgress: (n) => { reading.stage = () => tr('foundFiles', { count: n }); } });
    transfers.value = transfers.value.filter((t) => t !== reading);
    const loose = all.filter((f) => !f.relPath.includes('/')); // files dropped next to the folders
    if (loose.length) enqueue(loose);
    uploadFolder(all.filter((f) => f.relPath.includes('/')));
}
function dismiss(key) { transfers.value = transfers.value.filter((t) => t.key !== key); }

watch(uid, () => { stopConnect(); conn.value = ''; path.value = '/'; searching.value = false; query.value = ''; reload(); });
watch(path, () => { stopConnect(); reload(); });
if (authed.value) api.listPvcs().then(onLogin).catch(() => {});
if (import.meta.env.DEV) window.__pvcgw = { enqueue, uploadFolder, refreshNow: () => poller.run() }; // dev-only hooks for browser checks
</script>

<style scoped>
.app-bar { display: flex; justify-content: space-between; align-items: center; height: 40px; padding: 0 var(--s-4); background: var(--c-panel); border-bottom: 1px solid var(--c-border); }
.app-bar strong { font-size: var(--fs-section); }
.shell { display: grid; grid-template-columns: 260px 245px minmax(0, 1fr); grid-template-rows: minmax(0, 1fr); height: calc(100dvh - 40px); }
.files { display: flex; flex-direction: column; min-width: 0; min-height: 0; background: var(--c-panel); }
.up-icon { margin-right: 4px; vertical-align: -2px; }
.selbar { display: flex; align-items: center; flex-wrap: wrap; gap: var(--s-2); }
.selbar .el-button + .el-button { margin-left: 0; }
.selbar .num { color: var(--c-text-2); margin-right: var(--s-2); }
.toolbar { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: var(--s-3); padding: var(--s-3) var(--s-4); border-bottom: 1px solid var(--c-border); }
.toolbar :deep(.el-breadcrumb) { font-size: var(--fs-section); min-width: 0; display: flex; flex-wrap: nowrap; overflow: hidden; }
.toolbar :deep(.el-breadcrumb__item) { float: none; display: inline-flex; white-space: nowrap; }
.toolbar :deep(.el-breadcrumb__item:last-child) { min-width: 0; }
.toolbar :deep(.el-breadcrumb__item:last-child .el-breadcrumb__inner) { overflow: hidden; text-overflow: ellipsis; }
.toolbar a { cursor: pointer; color: var(--c-text-2); }
.toolbar a:hover { color: var(--c-primary); }
.actions { display: flex; gap: var(--s-2); align-items: center; flex-wrap: wrap; max-width: 100%; }
.search { width: 200px; max-width: 100%; }
.status { display: flex; gap: var(--s-2) var(--s-4); align-items: center; flex-wrap: wrap; overflow-wrap: anywhere; padding: 6px var(--s-4); background: var(--c-th-bg); color: var(--c-text-2); border-bottom: 1px solid var(--c-border); min-height: 30px; }
.status.tone-warning { background: var(--c-warning-bg); color: #8a6417; }
.status .lead { font-weight: 600; }
.status .meta { color: var(--c-text-3); }
.connecting { margin-left: auto; display: inline-flex; align-items: center; gap: 6px; color: var(--c-primary); }
.spin { display: inline-block; width: 10px; height: 10px; margin-right: 6px; border: 2px solid var(--c-slight); border-top-color: var(--c-primary); border-radius: 50%; animation: spin 0.8s linear infinite; vertical-align: -1px; }
.spin.big { width: 22px; height: 22px; border-width: 3px; margin: 0 0 var(--s-3); }
@keyframes spin { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) { .spin { animation: none; } }
.status.policy.tone-error { background: var(--c-error-bg); color: var(--c-error); }
.status.policy.tone-info { background: var(--c-slight); color: var(--c-info); }
.status .live { margin-left: auto; }
.table-wrap { flex: 1; min-height: 0; position: relative; overflow: hidden; }
.table-wrap :deep(.el-table-v2__header-row) { background: var(--c-th-bg); color: var(--c-text-2); }
.table-wrap :deep(.el-table-v2__row:hover) { background: var(--c-row-selected); }
:deep(.cell-name) { display: inline-flex; align-items: center; gap: 8px; min-width: 0; }
:deep(.cell-name .txt) { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
:deep(.cell-name .el-icon) { color: var(--c-text-3); flex-shrink: 0; }
:deep(.cell-name.dir) { cursor: pointer; }
:deep(.cell-name.dir:hover) { color: var(--c-primary); }
:deep(.cell-name .loc) { color: var(--c-text-3); }
:deep(.muted) { color: var(--c-text-3); }
:deep(.row-busy) { flex-shrink: 0; font-size: 14px; color: var(--c-primary); }
@media (prefers-reduced-motion: reduce) { :deep(.row-busy.is-loading) { animation: none; } }
:deep(.ops) { display: inline-flex; align-items: center; gap: var(--s-3); }
:deep(.ops .el-button + .el-button) { margin-left: 0; }
.foot { padding: 0 var(--s-4); line-height: 32px; color: var(--c-text-3); border-top: 1px solid var(--c-border); }
.empty { display: grid; place-content: center; justify-items: center; gap: var(--s-2); height: 100%; color: var(--c-text-2); text-align: center; padding: var(--s-6); }
.empty h3 { margin: 0; font-size: var(--fs-section); color: var(--c-text); }
.empty p { margin: 0; max-width: 360px; color: var(--c-text-3); line-height: 1.6; }
.drop { position: absolute; inset: var(--s-3); border: 1px dashed var(--c-primary); background: rgb(22 100 255 / 6%); color: var(--c-primary); display: grid; place-items: center; font-size: var(--fs-section); border-radius: var(--r-panel); pointer-events: none; }
@media (max-width: 1100px) {
    .shell { grid-template-columns: 210px 180px minmax(0, 1fr); }
}
@media (max-width: 760px) {
    .shell { grid-template-columns: repeat(2, minmax(0, 1fr)); grid-template-rows: min(28dvh, 210px) auto; min-height: calc(100dvh - 40px); height: auto; }
    .files { grid-column: 1 / -1; border-top: 1px solid var(--c-border); }
    .table-wrap { min-height: 300px; }
    .search { width: 100%; }
}
</style>
