package indexer

import (
	"errors"
	"testing"
	"time"
)

func TestTombstonePrunedAfterTTL(t *testing.T) {
	ix, clk := newTestIndexer(t, newFakeFS(), func(c *Config) { c.TombstoneTTL = time.Hour })
	if err := ix.Delete(key1); err != nil {
		t.Fatal(err)
	}
	if ix.PruneTombstones() != 0 {
		t.Fatal("nothing is due yet")
	}
	clk.advance(59 * time.Minute)
	if err := ix.Register(key1); !errors.Is(err, ErrPVCDeleted) {
		t.Fatalf("inside the window a late registration is rejected: %v", err)
	}
	if ix.PruneTombstones() != 0 {
		t.Fatal("still inside the window")
	}
	clk.advance(2 * time.Minute)
	if n := ix.PruneTombstones(); n != 1 {
		t.Fatalf("pruned %d, want 1", n)
	}
	if _, err := ix.Status(key1); !errors.Is(err, ErrNotRegistered) {
		t.Fatalf("after the window the UID is unknown: %v", err)
	}
	if st, err := ix.Status(key2); err != nil || st.State == StateTombstoned {
		t.Fatalf("other PVCs are untouched: %+v %v", st, err)
	}
	ix.mu.Lock()
	n := len(ix.pvcs)
	ix.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d entries left", n)
	}
	if s := ix.Stats(); s.PVCs != 1 {
		t.Fatalf("%+v", s)
	}
}

func TestTombstonePrunedOnNextDelete(t *testing.T) { // no separate ticker is needed for a quiet system to stay bounded
	ix, clk := newTestIndexer(t, newFakeFS(), func(c *Config) { c.TombstoneTTL = time.Hour })
	_ = ix.Delete(key1)
	clk.advance(2 * time.Hour)
	_ = ix.Delete(key2) // deleting another PVC sweeps expired tombstones on the way
	ix.mu.Lock()
	_, have1 := ix.pvcs[key1]
	_, have2 := ix.pvcs[key2]
	ix.mu.Unlock()
	if have1 || !have2 {
		t.Fatalf("key1 present=%v key2 present=%v", have1, have2)
	}
}

func TestTombstoneDefaultTTLIs24h(t *testing.T) {
	var c Config
	c.defaults()
	if c.TombstoneTTL != 24*time.Hour {
		t.Fatalf("%v", c.TombstoneTTL)
	}
}
