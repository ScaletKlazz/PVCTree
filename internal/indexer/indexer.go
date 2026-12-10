package indexer

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
)

type dirIndex struct {
	entries   []Entry // sorted by cmpEntry
	coverage  Coverage
	stale     bool
	rev       uint64
	bytes     int64
	tick      uint64 // LRU clock
	scannedAt time.Time
}

type call struct {
	gen    uint64
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	refs   int
	err    error
	wave   *wave // nil: no prefetch below this scan
	bg     bool  // a prefetch: waits for a background slot, nobody waits on it
}

type pvcIndex struct {
	key       Key
	dirs      map[string]*dirIndex // ponytail: keyed by full path; dir rename is O(indexed dirs). Move to ID tree if benchmarks demand.
	inflight  map[string]*call
	revSeq    uint64
	gen       uint64
	bytes     int64 // committed + staging
	entries   int64 // committed + staging
	built     bool
	deleted   bool
	deletedAt time.Time
}

// Indexer holds all PVC indexes of one process.
// ponytail: one mutex guards metadata; no IO, RPC or sorting happens under it. Shard per PVC if contention shows up.
type Indexer struct {
	cfg     Config
	scanner Scanner
	mu      sync.Mutex
	pvcs    map[Key]*pvcIndex
	used    int64
	tick    uint64
	bg      chan struct{} // background prefetch scans running at once
}

// prefetchParallel bounds background scans per process so prefetch never crowds out the scans users wait for.
const prefetchParallel = 4

// wave is the prefetch budget of one user access: every background scan it causes, at any depth, draws from it.
type wave struct{ left int }

func New(cfg Config, s Scanner) *Indexer {
	cfg.defaults()
	return &Indexer{cfg: cfg, scanner: s, pvcs: map[Key]*pvcIndex{}, bg: make(chan struct{}, prefetchParallel)}
}

func (ix *Indexer) Epoch() string { return ix.cfg.Epoch }

// Register creates a lightweight placeholder; no memory is allocated for entries.
func (ix *Indexer) Register(k Key) error {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if p := ix.pvcs[k]; p != nil {
		if p.deleted {
			return ErrPVCDeleted
		}
		return nil
	}
	ix.pvcs[k] = &pvcIndex{key: k, dirs: map[string]*dirIndex{}, inflight: map[string]*call{}}
	return nil
}

func (ix *Indexer) lookup(k Key) (*pvcIndex, error) {
	p := ix.pvcs[k]
	switch {
	case p == nil:
		return nil, ErrNotRegistered
	case p.deleted:
		return nil, ErrPVCDeleted
	}
	return p, nil
}

func cleanPath(p string) string { return path.Clean("/" + p) }

func (ix *Indexer) clampLimit(n int) int {
	if n <= 0 {
		return ix.cfg.DefaultLimit
	}
	return min(n, ix.cfg.MaxLimit)
}

// Query lists one directory. Unindexed directories are never reported as empty.
func (ix *Indexer) Query(ctx context.Context, req QueryRequest) (Page, error) {
	p := cleanPath(req.Path)
	limit := ix.clampLimit(req.Limit)
	var cur *cursor
	if req.Cursor != "" {
		c, err := ix.decodeCursor(req.Cursor)
		if err != nil {
			return Page{}, err
		}
		cur = &c
	}
	scanned := false
	for range 4 {
		ix.mu.Lock()
		pvc, err := ix.lookup(req.Key)
		if err != nil {
			ix.mu.Unlock()
			return Page{}, err
		}
		d := pvc.dirs[p]
		if cur != nil {
			if err := ix.checkCursor(*cur, req, pvc, p, d); err != nil {
				ix.mu.Unlock()
				return Page{}, err
			}
		}
		if d != nil && (cur != nil || scanned || req.Consistency != ConsistencyLive) {
			pg := ix.page(pvc, p, d, cur, limit, req.Scope)
			if scanned {
				pg.Source = SourceLive
			}
			ix.mu.Unlock()
			return pg, nil
		}
		if req.Consistency == ConsistencyIndexOnly {
			pg := ix.missPage(pvc, p)
			ix.mu.Unlock()
			return pg, nil
		}
		c := ix.startScan(pvc, p, req.Consistency == ConsistencyLive && !scanned)
		ix.mu.Unlock()
		if err := ix.wait(ctx, c); err != nil && !errors.Is(err, errSuperseded) && !errors.Is(err, ErrBudgetExceeded) {
			return Page{}, err
		}
		scanned = true
	}
	ix.mu.Lock()
	defer ix.mu.Unlock()
	pvc, err := ix.lookup(req.Key)
	if err != nil {
		return Page{}, err
	}
	return ix.missPage(pvc, p), nil
}

// Refresh rescans a directory, superseding any scan already running for it.
func (ix *Indexer) Refresh(ctx context.Context, k Key, dir string) error {
	ix.mu.Lock()
	pvc, err := ix.lookup(k)
	if err != nil {
		ix.mu.Unlock()
		return err
	}
	c := ix.startScan(pvc, cleanPath(dir), true)
	ix.mu.Unlock()
	if err := ix.wait(ctx, c); err != nil && !errors.Is(err, errSuperseded) {
		return err
	}
	return nil
}

func (ix *Indexer) missPage(pvc *pvcIndex, p string) Page {
	return Page{Path: p, Status: StatusIndexMiss, Coverage: CoverageUnindexed, Generation: pvc.gen, Epoch: ix.cfg.Epoch, Entries: []Entry{}}
}

func (ix *Indexer) page(pvc *pvcIndex, p string, d *dirIndex, cur *cursor, limit int, scope string) Page {
	ix.tick++
	d.tick = ix.tick
	start := 0
	if cur != nil {
		start, _ = slices.BinarySearchFunc(d.entries, *cur, func(e Entry, c cursor) int {
			if cmpPos(e, c.Dir, c.Name) <= 0 {
				return -1
			}
			return 1
		})
	}
	end := min(start+limit, len(d.entries))
	pg := Page{
		Path: p, Status: StatusOK, Source: SourceIndex, Coverage: d.coverage, Freshness: FreshnessFresh,
		Revision: d.rev, Generation: pvc.gen, Epoch: ix.cfg.Epoch, ScannedAt: d.scannedAt,
		Entries: slices.Clone(d.entries[start:end]), HasMore: end < len(d.entries),
	}
	if pg.Entries == nil {
		pg.Entries = []Entry{}
	}
	if d.stale {
		pg.Freshness = FreshnessStale
	}
	if pg.HasMore {
		last := d.entries[end-1]
		pg.NextCursor = ix.encodeCursor(cursor{
			Epoch: ix.cfg.Epoch, UID: pvc.key.PVCUID, Gen: pvc.gen, Path: p, Rev: d.rev,
			Dir: last.Type == TypeDir, Name: last.Name, Scope: scope, Exp: ix.cfg.Now().Add(ix.cfg.CursorTTL).Unix(),
		})
	}
	return pg
}

// startScan joins the in-flight scan of a directory, or starts a new one (force supersedes it).
func (ix *Indexer) startScan(pvc *pvcIndex, p string, force bool) *call {
	if c := pvc.inflight[p]; c != nil {
		if !force {
			c.refs++
			return c
		}
		c.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &call{gen: pvc.gen, ctx: ctx, cancel: cancel, done: make(chan struct{}), refs: 1, wave: &wave{left: ix.cfg.PrefetchMaxDirs}}
	pvc.inflight[p] = c
	go ix.runScan(pvc, p, c)
	return c
}

// prefetch starts background scans of p's subdirectories that sit within PrefetchDepth and are not cached or being scanned.
// Caller holds mu, right after committing p.
func (ix *Indexer) prefetch(pvc *pvcIndex, p string, w *wave) {
	if w == nil || depthOf(p)+1 > ix.cfg.PrefetchDepth { // children at depth PrefetchDepth are still cached
		return
	}
	for _, e := range pvc.dirs[p].entries {
		if e.Type != TypeDir {
			continue
		}
		if w.left <= 0 {
			return
		}
		cp := path.Join(p, e.Name)
		if pvc.dirs[cp] != nil || pvc.inflight[cp] != nil {
			continue
		}
		w.left--
		ctx, cancel := context.WithCancel(context.Background())
		c := &call{gen: pvc.gen, ctx: ctx, cancel: cancel, done: make(chan struct{}), wave: w, bg: true}
		pvc.inflight[cp] = c
		go ix.runScan(pvc, cp, c)
	}
}

// Settle waits until no scan of any PVC is running (prefetch included) or ctx ends. Tests use it; shutdown may too.
func (ix *Indexer) Settle(ctx context.Context) error {
	for {
		ix.mu.Lock()
		var c *call
		for _, p := range ix.pvcs {
			for _, x := range p.inflight {
				c = x
				break
			}
			if c != nil {
				break
			}
		}
		ix.mu.Unlock()
		if c == nil {
			return nil
		}
		select {
		case <-c.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// depthOf counts levels below the root: "/" is 0, "/a" is 1, "/a/b" is 2.
func depthOf(p string) int {
	if p == "/" {
		return 0
	}
	return strings.Count(p, "/")
}

func (ix *Indexer) wait(ctx context.Context, c *call) error {
	select {
	case <-c.done:
		return c.err
	case <-ctx.Done():
	}
	ix.mu.Lock()
	c.refs--
	last := c.refs == 0
	ix.mu.Unlock()
	if last {
		c.cancel()
		<-c.done // scan has released its staging budget
	}
	return ctx.Err()
}

// runScan builds a staging copy, then commits it atomically if it is still current.
func (ix *Indexer) runScan(pvc *pvcIndex, p string, c *call) {
	defer close(c.done)
	defer c.cancel()
	if c.bg {
		select {
		case ix.bg <- struct{}{}:
			defer func() { <-ix.bg }()
		case <-c.ctx.Done(): // superseded or the PVC went away while queued
		}
	}
	var staged []Entry
	var bytes int64
	err := ix.scanner.Scan(c.ctx, pvc.key, p, func(batch []Entry) error {
		n := batchBytes(batch)
		ix.mu.Lock()
		err := ix.reserve(pvc, n, int64(len(batch)), p)
		ix.mu.Unlock()
		if err != nil {
			return err
		}
		bytes += n
		staged = append(staged, batch...)
		return nil
	})
	partial := errors.Is(err, ErrBudgetExceeded)
	if partial {
		err = nil
	}
	if err == nil {
		slices.SortFunc(staged, cmpEntry)
	}

	ix.mu.Lock()
	defer ix.mu.Unlock()
	old := pvc.dirs[p]
	current := pvc.inflight[p] == c
	if current {
		delete(pvc.inflight, p)
	}
	switch {
	case pvc.deleted:
		c.err = ErrPVCDeleted
	case !current || pvc.gen != c.gen:
		c.err = errSuperseded
	case err != nil:
		c.err = err
	case partial && old != nil && old.coverage == CoverageComplete:
		c.err = ErrBudgetExceeded // keep the complete old version
	}
	if c.err != nil {
		ix.release(pvc, bytes, int64(len(staged)))
		return
	}
	if old != nil {
		ix.release(pvc, old.bytes, int64(len(old.entries)))
	}
	cov := CoverageComplete
	if partial {
		cov = CoveragePartial
	}
	pvc.revSeq++
	ix.tick++
	pvc.dirs[p] = &dirIndex{entries: staged, coverage: cov, rev: pvc.revSeq, bytes: bytes, tick: ix.tick, scannedAt: ix.cfg.Now()}
	pvc.built = true
	ix.evictToSoft(pvc, p)
	if pvc.dirs[p] != nil { // still there after eviction
		ix.prefetch(pvc, p, c.wave)
	}
}

// reserve admits bytes/entries, LRU-evicting other directories first. Caller holds mu.
func (ix *Indexer) reserve(pvc *pvcIndex, bytes, entries int64, exclude string) error {
	for {
		if pvc.deleted {
			return ErrPVCDeleted
		}
		pvcOver := pvc.bytes+bytes > ix.cfg.MaxBytesPerPVC || pvc.entries+entries > ix.cfg.MaxEntriesPerPVC
		globalOver := ix.used+bytes > ix.cfg.MaxBytes
		if !pvcOver && !globalOver {
			pvc.bytes += bytes
			pvc.entries += entries
			ix.used += bytes
			return nil
		}
		scope := (*pvcIndex)(nil)
		if pvcOver {
			scope = pvc
		}
		vp, vd := ix.lru(scope, pvc, exclude)
		if vp == nil {
			return ErrBudgetExceeded
		}
		ix.drop(vp, vd)
	}
}

func (ix *Indexer) release(pvc *pvcIndex, bytes, entries int64) {
	pvc.bytes -= bytes
	pvc.entries -= entries
	ix.used -= bytes
}

// lru finds the least recently used committed directory, within scope (nil = all PVCs).
// ponytail: linear scan over all directories; use a heap if eviction shows up in profiles.
func (ix *Indexer) lru(scope, exPVC *pvcIndex, exPath string) (*pvcIndex, string) {
	var vp *pvcIndex
	var vd string
	var best uint64
	consider := func(p *pvcIndex) {
		for dp, d := range p.dirs {
			if p == exPVC && dp == exPath {
				continue
			}
			if vp == nil || d.tick < best {
				vp, vd, best = p, dp, d.tick
			}
		}
	}
	if scope != nil {
		consider(scope)
	} else {
		for _, p := range ix.pvcs {
			consider(p)
		}
	}
	return vp, vd
}

func (ix *Indexer) drop(pvc *pvcIndex, p string) {
	if d := pvc.dirs[p]; d != nil {
		ix.release(pvc, d.bytes, int64(len(d.entries)))
		delete(pvc.dirs, p)
	}
}

func (ix *Indexer) evictToSoft(pvc *pvcIndex, keep string) {
	limit := int64(ix.cfg.SoftWatermark * float64(ix.cfg.MaxBytes))
	for ix.used > limit {
		vp, vd := ix.lru(nil, pvc, keep)
		if vp == nil {
			return
		}
		ix.drop(vp, vd)
	}
}

// Evict drops one directory; the next access rebuilds it on demand.
func (ix *Indexer) Evict(k Key, dir string) error {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	pvc, err := ix.lookup(k)
	if err != nil {
		return err
	}
	ix.drop(pvc, cleanPath(dir))
	return nil
}

// EvictPVC drops the whole index and bumps its generation (old cursors and scans become invalid).
func (ix *Indexer) EvictPVC(k Key) error {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	pvc, err := ix.lookup(k)
	if err != nil {
		return err
	}
	ix.clear(pvc)
	pvc.gen++
	return nil
}

// Delete tombstones the PVC: access is revoked immediately and the UID cannot be re-registered for Config.TombstoneTTL.
// Expired tombstones are dropped here and by PruneTombstones.
func (ix *Indexer) Delete(k Key) error {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	pvc := ix.pvcs[k]
	if pvc == nil {
		pvc = &pvcIndex{key: k, dirs: map[string]*dirIndex{}, inflight: map[string]*call{}}
		ix.pvcs[k] = pvc
	}
	ix.clear(pvc)
	pvc.deleted = true
	pvc.deletedAt = ix.cfg.Now()
	ix.pruneLocked()
	return nil
}

func (ix *Indexer) pruneLocked() (n int) {
	now := ix.cfg.Now()
	for k, p := range ix.pvcs {
		if p.deleted && !now.Before(p.deletedAt.Add(ix.cfg.TombstoneTTL)) {
			delete(ix.pvcs, k)
			n++
		}
	}
	return n
}

// PruneTombstones drops tombstones older than TombstoneTTL and returns how many. Call it on a timer.
func (ix *Indexer) PruneTombstones() int {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return ix.pruneLocked()
}

func (ix *Indexer) clear(pvc *pvcIndex) {
	for _, c := range pvc.inflight {
		c.cancel()
	}
	for p := range pvc.dirs {
		ix.drop(pvc, p)
	}
}

func (ix *Indexer) Status(k Key) (PVCStatus, error) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	pvc := ix.pvcs[k]
	if pvc == nil {
		return PVCStatus{}, ErrNotRegistered
	}
	st := PVCStatus{Generation: pvc.gen, Directories: len(pvc.dirs), Scanning: len(pvc.inflight)}
	for _, d := range pvc.dirs {
		st.Entries += int64(len(d.entries))
		st.Bytes += d.bytes
	}
	switch {
	case pvc.deleted:
		st.State = StateTombstoned
	case len(pvc.dirs) > 0:
		st.State = StateReady
	case pvc.built:
		st.State = StateEvicted
	default:
		st.State = StateUninitialized
	}
	return st, nil
}

func (ix *Indexer) Stats() Stats {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	s := Stats{UsedBytes: ix.used}
	for _, p := range ix.pvcs {
		if !p.deleted {
			s.PVCs++
		}
		s.Directories += int64(len(p.dirs))
		for _, d := range p.dirs {
			s.Entries += int64(len(d.entries))
		}
	}
	return s
}

// ApplyChange updates indexed parents after a successful file operation.
// Unindexed parents are ignored. If memory cannot be admitted the parent is marked Stale.
func (ix *Indexer) ApplyChange(k Key, ch Change) error {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	pvc, err := ix.lookup(k)
	if err != nil {
		return err
	}
	p := cleanPath(ch.Path)
	switch ch.Type {
	case ChangeCreated, ChangeModified:
		e := ch.Entry
		e.Name = path.Base(p)
		return ix.upsert(pvc, path.Dir(p), e)
	case ChangeDeleted:
		ix.removeName(pvc, path.Dir(p), path.Base(p))
		ix.dropTree(pvc, p)
	case ChangeRenamed:
		np := cleanPath(ch.NewPath)
		e, ok := ix.removeName(pvc, path.Dir(p), path.Base(p))
		if !ok {
			e = ch.Entry
		}
		e.Name = path.Base(np)
		ix.dropTree(pvc, np)
		ix.moveTree(pvc, p, np)
		return ix.upsert(pvc, path.Dir(np), e)
	}
	return nil
}

func find(d *dirIndex, name string) (int, bool) {
	for _, isDir := range []bool{true, false} {
		i, ok := slices.BinarySearchFunc(d.entries, name, func(e Entry, n string) int { return cmpPos(e, isDir, n) })
		if ok {
			return i, true
		}
	}
	return 0, false
}

func (ix *Indexer) bump(pvc *pvcIndex, d *dirIndex) {
	pvc.revSeq++
	d.rev = pvc.revSeq
}

func (ix *Indexer) upsert(pvc *pvcIndex, parent string, e Entry) error {
	d := pvc.dirs[parent]
	if d == nil {
		return nil
	}
	delta, n := entryBytes(e), int64(1)
	i, exists := find(d, e.Name)
	if exists {
		delta -= entryBytes(d.entries[i])
		n = 0
	}
	if delta > 0 || n > 0 {
		if err := ix.reserve(pvc, max(delta, 0), n, parent); err != nil {
			d.stale = true
			return err
		}
	}
	if delta < 0 {
		ix.release(pvc, -delta, 0)
	}
	if exists {
		d.entries = slices.Delete(d.entries, i, i+1)
	}
	j, _ := slices.BinarySearchFunc(d.entries, e, cmpEntry)
	d.entries = slices.Insert(d.entries, j, e) // ponytail: O(n) copy per change; segment huge dirs if needed
	d.bytes += delta
	ix.bump(pvc, d)
	return nil
}

func (ix *Indexer) removeName(pvc *pvcIndex, parent, name string) (Entry, bool) {
	d := pvc.dirs[parent]
	if d == nil {
		return Entry{}, false
	}
	i, ok := find(d, name)
	if !ok {
		return Entry{}, false
	}
	e := d.entries[i]
	d.entries = slices.Delete(d.entries, i, i+1)
	d.bytes -= entryBytes(e)
	ix.release(pvc, entryBytes(e), 1)
	ix.bump(pvc, d)
	return e, true
}

func under(p, root string) bool {
	return p == root || root == "/" || strings.HasPrefix(p, root+"/")
}

func (ix *Indexer) dropTree(pvc *pvcIndex, root string) {
	for p := range pvc.dirs {
		if under(p, root) {
			ix.drop(pvc, p)
		}
	}
}

func (ix *Indexer) moveTree(pvc *pvcIndex, from, to string) {
	for p, d := range pvc.dirs {
		if under(p, from) && from != "/" {
			delete(pvc.dirs, p)
			pvc.dirs[to+strings.TrimPrefix(p, from)] = d
		}
	}
}
