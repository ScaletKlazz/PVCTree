import { defineConfig } from 'vite';
import vue from '@vitejs/plugin-vue';
import mockApi from './mock/plugin.js';

// VITE_MOCK=0 + VITE_GATEWAY=http://host:port proxies to a real gateway instead of the mock.
const useMock = process.env.VITE_MOCK !== '0';

export default defineConfig({
    plugins: [vue(), useMock && mockApi()],
    server: useMock ? {} : { proxy: { '/api': process.env.VITE_GATEWAY || 'http://127.0.0.1:8080' } },
});
