// Row selection for the file table. Keyed by full path, so search results from different folders never collide.
// The reactive owner wraps this in reactive() and reads `version` to re-render.
import { tr } from './i18n.js';

export class Selection {
    constructor() {
        this.map = new Map();
        this.anchor = null; // full path of the last clicked row, for shift-click ranges
        this.version = 0;
    }

    get size() {
        return this.map.size;
    }

    has(r) {
        return this.map.has(r.full);
    }

    items() {
        return [...this.map.values()];
    }

    bump() {
        this.version++;
    }

    toggle(r, { range = false, rows = [] } = {}) {
        if (range && this.anchor) {
            const a = rows.findIndex((x) => x.full === this.anchor);
            const b = rows.findIndex((x) => x.full === r.full);
            if (a >= 0 && b >= 0) {
                for (const x of rows.slice(Math.min(a, b), Math.max(a, b) + 1)) this.map.set(x.full, x);
                this.anchor = r.full;
                return this.bump();
            }
        }
        if (this.map.has(r.full)) this.map.delete(r.full);
        else this.map.set(r.full, r);
        this.anchor = r.full;
        this.bump();
    }

    headerState(rows, selectable = () => true) {
        const pick = rows.filter(selectable);
        const n = pick.filter((r) => this.map.has(r.full)).length;
        return !n ? 'none' : n === pick.length ? 'all' : 'some';
    }

    toggleAll(rows, selectable = () => true) {
        const pick = rows.filter(selectable);
        if (this.headerState(rows, selectable) === 'all') for (const r of pick) this.map.delete(r.full);
        else for (const r of pick) this.map.set(r.full, r);
        this.bump();
    }

    prune(rows) {
        const keep = new Set(rows.map((r) => r.full));
        let changed = false;
        for (const k of this.map.keys()) if (!keep.has(k)) { this.map.delete(k); changed = true; }
        if (changed) this.bump();
    }

    clear() {
        if (!this.map.size) return;
        this.map.clear();
        this.anchor = null;
        this.bump();
    }
}

export function deleteSummary(items) {
    if (items.length === 1) {
        const r = items[0];
        return { title: tr('deleteEntry', { name: r.name }), body: tr(r.type === 'directory' ? 'deleteFolderWarning' : 'deleteFileWarning') };
    }
    const dirs = items.filter((r) => r.type === 'directory').length;
    const files = items.length - dirs;
    const entries = [dirs && tr('foldersCount', { count: dirs }), files && tr('filesCount', { count: files })].filter(Boolean).join(tr('listSeparator'));
    const warning = tr(dirs ? 'deleteFoldersWarning' : 'deleteFileWarning');
    return { title: tr('deleteSelected', { count: items.length }), body: tr('contains', { entries, warning }) };
}
