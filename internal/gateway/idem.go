package gateway

import (
	"net/http"
	"sync"
	"time"
)

// idemCache replays the first response for an Idempotency-Key (per user). Only definitive answers (below 500, not 429)
// are kept, for ttl, in a FIFO of bounded size.
// ponytail: in memory and per process, lost on restart; a duplicate arriving after a gateway restart executes again.
type idemCache struct {
	mu    sync.Mutex
	m     map[string]*idemEntry
	order []orderItem
	max   int
	ttl   time.Duration
	now   func() time.Time
}

type orderItem struct {
	key string
	e   *idemEntry
}

type idemEntry struct {
	fp     string
	status int
	body   []byte
	ctype  string
	exp    time.Time
	done   chan struct{}
}

func newIdem(max int, ttl time.Duration, now func() time.Time) *idemCache {
	return &idemCache{m: map[string]*idemEntry{}, max: max, ttl: ttl, now: now}
}

func (c *idemCache) len() int { c.mu.Lock(); defer c.mu.Unlock(); return len(c.m) }

// begin returns the entry for key. owner means the caller must execute and call finish; otherwise wait on e.done.
// conflict: the key was used for a different request.
func (c *idemCache) begin(key, fp string) (e *idemEntry, owner, conflict bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e = c.m[key]; e != nil {
		select {
		case <-e.done:
			if !c.now().Before(e.exp) {
				delete(c.m, key)
				e = nil
			}
		default:
		}
	}
	if e != nil {
		return e, false, e.fp != fp
	}
	for len(c.m) >= c.max && len(c.order) > 0 {
		it := c.order[0]
		c.order = c.order[1:]
		if c.m[it.key] == it.e {
			delete(c.m, it.key)
		}
	}
	e = &idemEntry{fp: fp, done: make(chan struct{})}
	c.m[key] = e
	c.order = append(c.order, orderItem{key, e})
	return e, true, false
}

func (c *idemCache) finish(key string, e *idemEntry, status int, body []byte, ctype string) {
	c.mu.Lock()
	if status >= 500 || status == http.StatusTooManyRequests {
		if c.m[key] == e {
			delete(c.m, key) // transient: the retry must execute
		}
	} else {
		e.status, e.body, e.ctype, e.exp = status, body, ctype, c.now().Add(c.ttl)
	}
	c.mu.Unlock()
	close(e.done)
}

// capture records what a handler wrote so it can be replayed.
type capture struct {
	http.ResponseWriter
	status int
	body   []byte
}

func (c *capture) WriteHeader(s int) {
	if c.status == 0 {
		c.status = s
	}
	c.ResponseWriter.WriteHeader(s)
}

func (c *capture) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	if len(c.body) < 1<<20 {
		c.body = append(c.body, b...)
	}
	return c.ResponseWriter.Write(b)
}
