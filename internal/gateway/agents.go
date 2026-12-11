package gateway

import (
	"context"
	"net/http"
	"time"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/coordinator"
	"pvc-gateway/internal/indexer"
)

// NewTransport is the upstream transport for Agent calls. Fixed buffers, no compression and a response-header timeout
// keep per-request memory constant (docs/design-rwo-switch-zerocopy.md section 3).
func NewTransport() *http.Transport {
	return &http.Transport{
		DisableCompression:    true,
		ReadBufferSize:        32 << 10,
		WriteBufferSize:       32 << 10,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

// Agents turns routes into authenticated Agent clients and is the indexer's Scanner.
type Agents struct {
	r    Router
	http *http.Client
	now  func() time.Time
}

func NewAgents(r Router, hc *http.Client, now func() time.Time) *Agents {
	if hc == nil {
		hc = &http.Client{Transport: NewTransport()}
	}
	if now == nil {
		now = time.Now
	}
	return &Agents{r: r, http: hc, now: now}
}

func (a *Agents) client(rt coordinator.Route) *agent.Client {
	return &agent.Client{Base: "http://" + rt.Addr, HTTP: a.http}
}

// token signs a short-lived Agent token bound to the route's PVC UID and generation.
func (a *Agents) token(rt coordinator.Route, perm string) string {
	s := auth.Signer{Secret: a.r.TokenSecretFor(rt), Now: a.now}
	t, err := s.Sign(auth.AgentClaims{UID: rt.PVCUID, Perm: perm, Gen: rt.Gen, Exp: a.now().Add(time.Minute).Unix()})
	if err != nil {
		return "" // a weak secret fails closed: the agent rejects the empty token
	}
	return t
}

// Scan implements indexer.Scanner: resolve a scan route, hold a lease, stream the directory from the Agent.
func (a *Agents) Scan(ctx context.Context, k indexer.Key, dir string, emit func([]indexer.Entry) error) error {
	rt, err := a.r.Resolve(ctx, k.PVCUID, coordinator.DemandScan)
	if err != nil {
		return err
	}
	defer a.r.Release(k.PVCUID)
	defer a.r.Acquire(rt).Release()
	return a.client(rt).Scan(ctx, k.PVCUID, a.token(rt, auth.PermRead), dir, emit)
}

// Control runs a control call (fence, release) on the agent behind route r. The token carries gen, the generation
// the agent must enforce from now on.
func (a *Agents) Control(ctx context.Context, r coordinator.Route, gen uint64, fn func(c *agent.Client, uid, tok string) error) error {
	r.Gen = gen
	return fn(a.client(r), r.PVCUID, a.token(r, auth.PermFence))
}

func (a *Agents) Generation(ctx context.Context, r coordinator.Route) (uint64, error) {
	return a.client(r).Generation(ctx, r.PVCUID, a.token(r, auth.PermFence))
}
