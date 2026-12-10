// Cursor pagination for one directory. A newer load() discards responses of older ones,
// and an expired cursor (index rebuilt, directory changed) restarts from the first page.
export class DirPager {
    constructor(fetchPage) {
        this.fetchPage = fetchPage;
        this.rows = [];
        this.page = {};
        this.seq = 0;
        this.busy = false;
    }

    get hasMore() {
        return !!this.page.hasMore;
    }

    async load() {
        const seq = ++this.seq;
        this.busy = true;
        try {
            const pg = await this.fetchPage({});
            if (seq !== this.seq) return 'stale';
            this.page = pg;
            this.rows = pg.status === 'OK' ? pg.entries : [];
            return 'ok';
        } finally {
            if (seq === this.seq) this.busy = false;
        }
    }

    async more() {
        if (!this.hasMore || this.busy) return 'noop';
        const seq = this.seq;
        this.busy = true;
        try {
            const pg = await this.fetchPage({ cursor: this.page.nextCursor });
            if (seq !== this.seq) return 'stale';
            this.page = pg;
            this.rows = this.rows.concat(pg.entries);
            return 'ok';
        } catch (e) {
            if (e.code !== 'cursor_expired' || seq !== this.seq) throw e;
            this.busy = false;
            await this.load();
            return 'restarted';
        } finally {
            if (seq === this.seq) this.busy = false;
        }
    }
}
