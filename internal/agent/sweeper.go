package agent

import (
	"context"
	"log"
	"sync"
	"time"
)

// UploadSweeper deletes abandoned upload temp files on a schedule. The gateway forgets sessions when it restarts, so nothing else
// ever removes ".pvcgw-uploads/<id>" for them.
type UploadSweeper struct {
	Ops     Ops
	TTL     time.Duration
	Volumes func() []Volume
	Now     func() time.Time
	Tick    <-chan time.Time // nil: every hour
	Logf    func(string, ...any)
	OnSweep func(uid string, n int) // tests
}

// Run sweeps once at start and then on every tick until ctx ends.
func (s *UploadSweeper) Run(ctx context.Context) {
	tick := s.Tick
	if tick == nil {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		tick = t.C
	}
	logf := s.Logf
	if logf == nil {
		logf = log.Printf
	}
	now := s.Now
	if now == nil {
		now = time.Now
	}
	for {
		for _, v := range s.Volumes() {
			n, err := s.Ops.SweepUploads(v, s.TTL, now())
			if err != nil {
				logf("upload sweep of volume %s failed: %v", v.UID, err)
			} else if n > 0 {
				logf("upload sweep: removed %d abandoned temp file(s) from volume %s", n, v.UID)
			}
			if s.OnSweep != nil {
				s.OnSweep(v.UID, n)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick:
		}
	}
}

// lazySweep remembers when each volume was last swept from an upload call.
type lazySweep struct {
	mu   sync.Mutex
	last map[string]time.Time
}

// sweepLazily runs from upload calls: at most once per SweepEvery per volume (default 1h), so volumes served by a node agent,
// whose volume list changes with the mount reports, are covered without a separate list. It never delays or fails the upload.
func (s *Server) sweepLazily(v Volume) {
	ttl := s.UploadTTL
	if ttl <= 0 {
		return
	}
	every := s.SweepEvery
	if every <= 0 {
		every = time.Hour
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	t := now()
	s.sweep.mu.Lock()
	if s.sweep.last == nil {
		s.sweep.last = map[string]time.Time{}
	}
	if last, ok := s.sweep.last[v.UID]; ok && t.Sub(last) < every {
		s.sweep.mu.Unlock()
		return
	}
	s.sweep.last[v.UID] = t
	s.sweep.mu.Unlock()
	if n, err := s.Ops.SweepUploads(v, ttl, t); err != nil {
		log.Printf("upload sweep of volume %s failed: %v", v.UID, err)
	} else if n > 0 {
		log.Printf("upload sweep: removed %d abandoned temp file(s) from volume %s", n, v.UID)
	}
}
