import { computed, readonly, ref } from 'vue';
import { messages } from './messages.js';

const STORAGE_KEY = 'pvcgw.language';
const OPTIONS = ['auto', 'en', 'zh-CN'];
const preference = ref('auto');
const browserLanguage = ref('en');

export const languagePreference = readonly(preference);
export const language = computed(() => preference.value === 'auto' ? browserLanguage.value : preference.value);

export function detectLanguage(languages = []) {
    for (const tag of languages) {
        const base = String(tag).toLowerCase().split('-')[0];
        if (base === 'zh') return 'zh-CN';
        if (base === 'en') return 'en';
    }
    return 'en';
}

export function initLanguage(browser) {
    const syncBrowser = () => {
        const nav = browser.navigator;
        browserLanguage.value = detectLanguage(nav.languages?.length ? nav.languages : [nav.language]);
    };
    try {
        const saved = browser.localStorage.getItem(STORAGE_KEY);
        preference.value = OPTIONS.includes(saved) ? saved : 'auto';
    } catch {
        preference.value = 'auto';
    }
    syncBrowser();
    browser.addEventListener('languagechange', syncBrowser);
    return () => browser.removeEventListener('languagechange', syncBrowser);
}

export function setLanguage(option, browser = globalThis.window) {
    if (!OPTIONS.includes(option)) return;
    preference.value = option;
    try {
        if (option === 'auto') browser?.localStorage.removeItem(STORAGE_KEY);
        else browser?.localStorage.setItem(STORAGE_KEY, option);
    } catch {
        // The in-page preference still works if storage is blocked.
    }
}

export function translate(locale, key, values = {}) {
    if (!Object.hasOwn(messages, key)) return key;
    const text = messages[key][locale === 'zh-CN' ? 1 : 0];
    const variants = text.split('|');
    const message = variants.length === 1 || Number(values.count) === 1 ? variants[0] : variants[1];
    return message.replace(/\{(\w+)\}/g, (match, name) => Object.hasOwn(values, name) ? String(values[name]) : match);
}

export const tr = (key, values) => translate(language.value, key, values);

export function errorText(error) {
    const code = typeof error === 'string' ? error : error?.code;
    const key = 'error.' + code;
    if (Object.hasOwn(messages, key)) return tr(key);
    const status = error?.status;
    if (status === 401) return tr('error.unauthorized');
    if (status === 403) return tr('error.forbidden');
    return code || status ? tr('codedError', { code: code || status }) : tr('unknownError');
}
