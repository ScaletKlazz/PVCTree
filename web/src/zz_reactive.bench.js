import { bench, describe } from 'vitest';
import { reactive, ref, computed } from 'vue';
import { taskSummary } from './taskSummary.js';
// what enqueue() does per file: a reactive item unshifted into a reactive array, while a computed summary depends on it
describe('enqueue 30000 files', () => {
    bench('reactive unshift x30000 + summary', () => {
        const transfers = ref([]);
        const s = computed(() => taskSummary(transfers.value, []));
        for (let i = 0; i < 30000; i++) {
            transfers.value.unshift(reactive({ key: i, state: 'queued', sent: 0, total: 1, name: 'f' + i }));
            if (i % 500 === 0) s.value; // the page re-renders while files are being added
        }
    }, { iterations: 1, warmupIterations: 0, time: 0 });
    bench('reactive push batch x30000', () => {
        const transfers = ref([]);
        const items = Array.from({ length: 30000 }, (_, i) => reactive({ key: i, state: 'queued', sent: 0, total: 1, name: 'f' + i }));
        transfers.value = items.reverse().concat(transfers.value);
        computed(() => taskSummary(transfers.value, [])).value;
    }, { iterations: 1, warmupIterations: 0, time: 0 });
});
