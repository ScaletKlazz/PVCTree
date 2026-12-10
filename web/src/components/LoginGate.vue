<template>
    <div class="gate">
        <form class="card" @submit.prevent="submit">
            <h1>{{ tr('pageTitle') }}</h1>
            <p>{{ tr('signInHint') }}</p>
            <el-input v-model="input" type="password" show-password :placeholder="tr('token')" :aria-label="tr('token')" autofocus />
            <div v-if="error" class="err" role="alert">{{ error.status === 401 ? errorText(error) : tr('signInError', { reason: errorText(error) }) }}</div>
            <el-button type="primary" native-type="submit" :loading="busy" :disabled="!input">{{ tr('signIn') }}</el-button>
        </form>
    </div>
</template>

<script setup>
import { ref } from 'vue';
import { token, listPvcs } from '../api.js';
import { errorText, tr } from '../i18n.js';

const emit = defineEmits(['ok']);
const input = ref('');
const error = ref(null);
const busy = ref(false);
async function submit() {
    busy.value = true;
    error.value = null;
    token.set(input.value);
    try {
        emit('ok', await listPvcs());
    } catch (e) {
        token.clear();
        error.value = e;
    } finally {
        busy.value = false;
    }
}
</script>

<style scoped>
.gate { min-height: calc(100dvh - 40px); padding: var(--s-4); display: grid; place-items: center; background: var(--c-page-bg); }
.card { width: min(360px, 100%); display: grid; gap: var(--s-3); background: #fff; border: 1px solid var(--c-border); border-radius: var(--r-panel); padding: var(--s-6); }
h1 { margin: 0; font-size: var(--fs-title); }
p { margin: 0 0 var(--s-2); color: var(--c-text-3); line-height: 1.6; }
.err { color: var(--c-error); }
</style>
