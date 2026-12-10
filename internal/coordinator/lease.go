package coordinator

import "sync"

type leaseKey struct {
	uid string
	gen uint64
}

// Lease pins one route generation while a proxied chunk uses it. A nil *Lease is a valid no-op.
type Lease struct {
	once sync.Once
	fn   func()
}

// NewLease wraps a release function; routers other than the Coordinator (static, test) use it.
func NewLease(release func()) *Lease { return &Lease{fn: release} }

// Release is idempotent.
func (l *Lease) Release() {
	if l != nil && l.fn != nil {
		l.once.Do(l.fn)
	}
}

// Acquire records an in-flight request (one chunk of a transfer, or one short operation) on r.
// The caller must Release it when that request ends. While any lease of the PVC is open the temporary
// agent is not reclaimed for being idle, and a drain after a switch waits for the old generation's leases.
func (c *Coordinator) Acquire(r Route) *Lease {
	k := leaseKey{r.PVCUID, r.Gen}
	c.mu.Lock()
	c.leases[k]++
	c.mu.Unlock()
	return NewLease(func() {
		c.mu.Lock()
		c.leases[k]--
		idle := c.leases[k] <= 0
		if idle {
			delete(c.leases, k)
		}
		c.mu.Unlock()
		if idle { // lets a finished drain or an idle timer proceed
			c.queue.Add(k.uid)
		}
	})
}

func (c *Coordinator) leaseCount(uid string, gen uint64) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.leases[leaseKey{uid, gen}]
}

func (c *Coordinator) anyLeases(uid string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, n := range c.leases {
		if k.uid == uid && n > 0 {
			return true
		}
	}
	return false
}
