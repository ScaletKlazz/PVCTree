<template>
    <span class="state" :class="'tone-' + (view?.tone || 'neutral')" :title="view?.hint || ''">
        <i />{{ view?.label || value }}
    </span>
</template>

<script setup>
defineProps({ view: Object, value: String });
</script>

<style scoped>
.state { display: inline-flex; align-items: center; gap: 4px; color: var(--c-text-2); white-space: nowrap; }
.state i { width: 6px; height: 6px; border-radius: 50%; background: var(--c-text-3); }
.tone-success i { background: var(--c-success); }
.tone-warning i { background: var(--c-warning); }
.tone-error i { background: var(--c-error); }
.tone-info i { background: var(--c-primary); }
.tone-error { color: var(--c-error); }
</style>
