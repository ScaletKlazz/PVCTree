// Package indexer keeps a per-PVC, in-memory, discardable index of directory metadata.
// It never persists anything: the real filesystem stays the source of truth.
package indexer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unsafe"
)

// Key identifies one PVC index. A re-created PVC has a new UID and therefore a new index.
type Key struct {
	ClusterID string `json:"clusterId"`
	PVCUID    string `json:"pvcUid"`
	PVUID     string `json:"pvUid"`
}

type EntryType uint8

const (
	TypeFile EntryType = iota + 1
	TypeDir
	TypeSymlink
	TypeOther
)

var typeNames = [...]string{"", "file", "directory", "symlink", "other"}

func (t EntryType) String() string {
	if int(t) < len(typeNames) && t != 0 {
		return typeNames[t]
	}
	return "unknown"
}

func (t EntryType) MarshalText() ([]byte, error) { return []byte(t.String()), nil }

func (t *EntryType) UnmarshalText(b []byte) error {
	for i := 1; i < len(typeNames); i++ {
		if typeNames[i] == string(b) {
			*t = EntryType(i)
			return nil
		}
	}
	return fmt.Errorf("unknown entry type %q", b)
}

// Entry is one directory member. Paths are never stored per entry.
type Entry struct {
	Name    string    `json:"name"`
	Type    EntryType `json:"type"`
	Size    int64     `json:"size,omitempty"`
	ModTime int64     `json:"mtime,omitempty"` // unix seconds
	Mode    uint32    `json:"mode,omitempty"`
}

// ponytail: logical size estimate (struct + name bytes); calibrate against HeapInuse in the benchmark.
func entryBytes(e Entry) int64 { return int64(unsafe.Sizeof(e)) + int64(len(e.Name)) }

func batchBytes(es []Entry) (n int64) {
	for _, e := range es {
		n += entryBytes(e)
	}
	return n
}

// cmpEntry orders directories first, then by raw name bytes.
func cmpEntry(a, b Entry) int { return cmpPos(a, b.Type == TypeDir, b.Name) }

func cmpPos(e Entry, isDir bool, name string) int {
	if d := e.Type == TypeDir; d != isDir {
		if d {
			return -1
		}
		return 1
	}
	return strings.Compare(e.Name, name)
}

// Scanner reads one directory level from the current Agent and emits it in batches.
// It must stop and return emit's error when emit fails, and honour ctx cancellation.
type Scanner interface {
	Scan(ctx context.Context, key Key, dir string, emit func([]Entry) error) error
}

type Config struct {
	Epoch            string // new value per process start
	CursorSecret     []byte
	CursorTTL        time.Duration
	MaxBytes         int64   // global budget, staging included
	MaxBytesPerPVC   int64   // staging included
	MaxEntriesPerPVC int64   // staging included
	SoftWatermark    float64 // fraction of MaxBytes; LRU-evict above it after each commit
	DefaultLimit     int
	MaxLimit         int
	// TombstoneTTL is how long a deleted PVC UID is remembered and rejected (default 24h). After that a late Register or Query
	// for it is indistinguishable from an unknown UID: UIDs are never reused by Kubernetes, so only a request that outlives the
	// window by more than that could be confused.
	TombstoneTTL time.Duration
	// PrefetchDepth is how many directory levels below the volume root are cached without being opened ("/a" is level 1,
	// "/a/b" level 2): scanning a directory above that depth scans its subdirectories in the background. Deeper directories
	// enter the cache only when someone opens them. 0 = 3; negative = off (only what is opened).
	PrefetchDepth int
	// PrefetchMaxDirs caps the background scans one user access may start (a wide directory must not fan out into
	// thousands of scans). 0 = 256.
	PrefetchMaxDirs int
	Now             func() time.Time
}

func (c *Config) defaults() {
	if c.CursorTTL == 0 {
		c.CursorTTL = time.Minute
	}
	if c.SoftWatermark == 0 {
		c.SoftWatermark = 0.75
	}
	if c.DefaultLimit == 0 {
		c.DefaultLimit = 200
	}
	if c.MaxLimit == 0 {
		c.MaxLimit = 1000
	}
	if c.TombstoneTTL == 0 {
		c.TombstoneTTL = 24 * time.Hour
	}
	if c.PrefetchDepth == 0 {
		c.PrefetchDepth = 3
	}
	if c.PrefetchMaxDirs == 0 {
		c.PrefetchMaxDirs = 256
	}
	if c.Now == nil {
		c.Now = time.Now
	}
}

type (
	Consistency string
	Status      string
	Source      string
	Coverage    string
	Freshness   string
	State       string
	ChangeType  string
)

const (
	ConsistencyPreferIndex Consistency = "prefer-index"
	ConsistencyIndexOnly   Consistency = "index-only"
	ConsistencyLive        Consistency = "live"

	StatusOK        Status = "OK"
	StatusIndexMiss Status = "IndexMiss"

	SourceIndex Source = "memory-index"
	SourceLive  Source = "live"

	CoverageUnindexed Coverage = "Unindexed"
	CoveragePartial   Coverage = "Partial"
	CoverageComplete  Coverage = "Complete"

	FreshnessFresh Freshness = "Fresh"
	FreshnessStale Freshness = "Stale"

	StateUninitialized State = "Uninitialized"
	StateReady         State = "Ready"
	StateEvicted       State = "Evicted"
	StateTombstoned    State = "Tombstoned"

	ChangeCreated  ChangeType = "Created"
	ChangeModified ChangeType = "Modified"
	ChangeDeleted  ChangeType = "Deleted"
	ChangeRenamed  ChangeType = "Renamed"
)

var (
	ErrNotRegistered  = errors.New("pvc index not registered")
	ErrPVCDeleted     = errors.New("pvc deleted")
	ErrCursorInvalid  = errors.New("cursor invalid")
	ErrCursorExpired  = errors.New("cursor expired")
	ErrBudgetExceeded = errors.New("index memory budget exceeded")
	errSuperseded     = errors.New("scan superseded")
)

type QueryRequest struct {
	Key         Key
	Path        string
	Cursor      string
	Limit       int
	Consistency Consistency
	Scope       string // caller permission scope; cursors are bound to it
}

type Page struct {
	Path       string    `json:"path"`
	Status     Status    `json:"status"`
	Source     Source    `json:"source,omitempty"`
	Coverage   Coverage  `json:"coverage"`
	Freshness  Freshness `json:"freshness,omitempty"`
	Revision   uint64    `json:"indexRevision,omitempty"`
	Generation uint64    `json:"indexGeneration"`
	Epoch      string    `json:"indexerEpoch"`
	ScannedAt  time.Time `json:"scannedAt,omitzero"`
	Entries    []Entry   `json:"entries"`
	HasMore    bool      `json:"hasMore"`
	NextCursor string    `json:"nextCursor,omitempty"`
}

// Change is an incremental update after a successful file operation.
// Entry.Name is ignored; the name comes from Path / NewPath.
type Change struct {
	Type    ChangeType
	Path    string
	NewPath string
	Entry   Entry
}

type Stats struct {
	UsedBytes   int64 `json:"usedBytes"` // committed + staging
	Entries     int64 `json:"entries"`   // committed
	Directories int64 `json:"directories"`
	PVCs        int   `json:"pvcs"`
}

type PVCStatus struct {
	State       State  `json:"state"`
	Generation  uint64 `json:"generation"`
	Directories int    `json:"directories"`
	Entries     int64  `json:"entries"`
	Bytes       int64  `json:"bytes"`
	Scanning    int    `json:"scanning"`
}
