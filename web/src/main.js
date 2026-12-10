import { createApp, h, watchEffect } from 'vue';
import ElementPlus, { ElConfigProvider } from 'element-plus';
import 'element-plus/dist/index.css';
import en from 'element-plus/es/locale/lang/en';
import zhCn from 'element-plus/es/locale/lang/zh-cn';
import './styles/tokens.css';
import App from './App.vue';
import { initLanguage, language, tr } from './i18n.js';

const cleanup = initLanguage(window);
const stopMetadata = watchEffect(() => {
    document.documentElement.lang = language.value;
    document.title = `pvcTree | ${tr('pageTitle')}`;
});
if (import.meta.hot) import.meta.hot.dispose(() => { cleanup(); stopMetadata(); });

createApp({
    render: () => h(ElConfigProvider, { locale: language.value === 'zh-CN' ? zhCn : en }, () => h(App)),
}).use(ElementPlus).mount('#app');
