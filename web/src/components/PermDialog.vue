<template>
    <el-dialog :model-value="modelValue" :title="tr('ownership')" width="min(480px, calc(100% - 24px))" append-to-body @update:model-value="$emit('update:modelValue', $event)" @open="init">
        <p class="what">{{ what }}<span v-if="single && single.mode" class="num cur">{{ modeString(single.mode, single.type) }}<template v-if="single.uid !== undefined"> · uid {{ single.uid }} gid {{ single.gid }}</template></span></p>
        <el-form label-position="top" @submit.prevent>
            <el-form-item>
                <template #label><el-checkbox v-model="setMode">{{ tr('changePermissions') }}</el-checkbox></template>
                <div class="grid" :class="{ off: !setMode }">
                    <span />
                    <span v-for="action in actions" :key="action" class="h">{{ tr(action) }}</span>
                    <template v-for="(who, k) in whoLabel" :key="k">
                        <span class="who">{{ tr(who) }}</span>
                        <el-checkbox v-for="(action, i) in actions" :key="action" v-model="bits[k][i]" :disabled="!setMode" :aria-label="`${tr(who)}: ${tr(action)}`" />
                    </template>
                </div>
                <div class="octal">
                    <el-input v-model="octal" :disabled="!setMode" class="num" style="width: 110px; flex-shrink: 0" :aria-label="tr('octal')" @input="fromOctal" />
                    <span class="hint">{{ tr('octalHint') }}</span>
                </div>
            </el-form-item>
            <el-form-item>
                <template #label><el-checkbox v-model="setOwner">{{ tr('changeOwner') }}</el-checkbox></template>
                <div class="ids">
                    <el-input v-model="uid" :disabled="!setOwner" :placeholder="tr('idHint', { id: 'UID' })" class="num" aria-label="UID" />
                    <el-input v-model="gid" :disabled="!setOwner" :placeholder="tr('idHint', { id: 'GID' })" class="num" aria-label="GID" />
                </div>
            </el-form-item>
            <el-form-item v-if="hasDir">
                <el-checkbox v-model="recursive">{{ tr('recursive') }}</el-checkbox>
            </el-form-item>
            <p v-if="error" class="err" role="alert">{{ error }}</p>
        </el-form>
        <template #footer>
            <el-button @click="$emit('update:modelValue', false)">{{ tr('cancel') }}</el-button>
            <el-button type="primary" :disabled="!!error" @click="submit">{{ tr('apply') }}</el-button>
        </template>
    </el-dialog>
</template>

<script setup>
import { computed, reactive, ref } from 'vue';
import { bitsFromMode, modeFromBits, modeString, parseMode, validateChmod } from '../perm.js';
import { tr } from '../i18n.js';

const props = defineProps({ modelValue: Boolean, items: Array });
const emit = defineEmits(['update:modelValue', 'submit']);
const whoLabel = { u: 'owner', g: 'group', o: 'other' };
const actions = ['read', 'write', 'execute'];
const single = computed(() => (props.items.length === 1 ? props.items[0] : null));
const what = computed(() => single.value ? single.value.full : tr('selected', { count: props.items.length }));
const hasDir = computed(() => props.items.some((r) => r.type === 'directory'));
const setMode = ref(true);
const setOwner = ref(false);
const bits = reactive({ u: [true, true, true], g: [true, false, true], o: [true, false, true] });
const special = ref(0);
const octalText = ref('');
const uid = ref('');
const gid = ref('');
const recursive = ref(false); // default off: changing a whole tree must be a deliberate choice

const octal = computed({
    get: () => octalText.value || (special.value | modeFromBits(bits)).toString(8).padStart(3, '0'),
    set: (v) => (octalText.value = v),
});
function fromOctal(v) {
    const m = parseMode(v);
    if (m === null) return;
    Object.assign(bits, bitsFromMode(m));
    special.value = m & 0o7000;
}
function init() {
    const m = (single.value?.mode ?? 0o755) & 0o7777;
    Object.assign(bits, bitsFromMode(m));
    special.value = m & 0o3000;
    octalText.value = '';
    setMode.value = true;
    setOwner.value = false;
    uid.value = '';
    gid.value = '';
    recursive.value = false;
}
const req = computed(() => ({
    mode: setMode.value ? octal.value : undefined,
    uid: setOwner.value && uid.value !== '' ? uid.value : undefined,
    gid: setOwner.value && gid.value !== '' ? gid.value : undefined,
}));
const error = computed(() => validateChmod(req.value));
function submit() {
    const r = req.value;
    emit('submit', {
        mode: r.mode,
        uid: r.uid === undefined ? undefined : Number(r.uid),
        gid: r.gid === undefined ? undefined : Number(r.gid),
        recursive: hasDir.value && recursive.value,
    });
    emit('update:modelValue', false);
}
</script>

<style scoped>
.what { margin: 0 0 var(--s-3); color: var(--c-text-2); word-break: break-all; }
.cur { margin-left: var(--s-3); color: var(--c-text-3); font-family: ui-monospace, Menlo, Consolas, monospace; }
.grid { display: grid; grid-template-columns: 56px repeat(3, 56px); align-items: center; row-gap: 2px; }
.grid.off { opacity: 0.6; }
.grid .h { color: var(--c-text-3); font-size: 11px; }
.who { color: var(--c-text-2); }
.octal { display: flex; align-items: center; gap: var(--s-3); margin-top: var(--s-2); width: 100%; }
.ids { display: grid; grid-template-columns: 1fr 1fr; gap: var(--s-3); width: 100%; }
.hint { color: var(--c-text-3); font-size: 11px; line-height: 1.5; }
.err { margin: var(--s-2) 0 0; color: var(--c-error); }
</style>
