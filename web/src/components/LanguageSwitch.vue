<template>
    <el-dropdown trigger="click" @command="setLanguage($event)">
        <el-button size="small" :aria-label="tr('language')">
            <span :lang="language">{{ language === 'zh-CN' ? '简体中文' : 'English' }}</span>
            <el-icon class="chevron"><ArrowDown /></el-icon>
        </el-button>
        <template #dropdown>
            <el-dropdown-menu>
                <el-dropdown-item v-for="option in options" :key="option.value" :command="option.value"
                                  :aria-current="languagePreference === option.value ? 'true' : undefined">
                    <span :lang="option.lang">{{ option.label || tr('followBrowser') }}</span>
                    <el-icon v-if="languagePreference === option.value" class="check" aria-hidden="true"><Check /></el-icon>
                </el-dropdown-item>
            </el-dropdown-menu>
        </template>
    </el-dropdown>
</template>

<script setup>
import { ArrowDown, Check } from '@element-plus/icons-vue';
import { language, languagePreference, setLanguage, tr } from '../i18n.js';

const options = [
    { value: 'auto' },
    { value: 'en', lang: 'en', label: 'English' },
    { value: 'zh-CN', lang: 'zh-CN', label: '简体中文' },
];
</script>

<style scoped>
.chevron { margin-left: var(--s-2); }
.check { margin-left: var(--s-2); color: var(--c-primary); }
</style>
