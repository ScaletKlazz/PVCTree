package gateway

import "sync"

// slots caps concurrent transfers globally and per PVC, so gateway memory (one pooled buffer per transfer) stays bounded.
type slots struct {
	mu     sync.Mutex
	max    int
	maxPer int
	n      int
	per    map[string]int
}

func newSlots(max, maxPer int) *slots { return &slots{max: max, maxPer: maxPer, per: map[string]int{}} }

func (s *slots) acquire(uid string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if (s.max > 0 && s.n >= s.max) || (s.maxPer > 0 && s.per[uid] >= s.maxPer) {
		return false
	}
	s.n++
	s.per[uid]++
	return true
}

func (s *slots) release(uid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n--
	if s.per[uid]--; s.per[uid] <= 0 {
		delete(s.per, uid)
	}
}

func (s *slots) active() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}
