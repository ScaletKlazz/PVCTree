package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"time"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/coordinator"
)

// withSourceReadLease renews only while the job remains authorized. File bytes
// still travel directly between agents; only lease metadata passes the gateway.
func (s *Server) withSourceReadLease(parent context.Context, route coordinator.Route, path string, run func(context.Context, string) error) error {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return err
	}
	id, key := newID(), hex.EncodeToString(secret[:])
	ag := s.cfg.Agents
	c := ag.client(route)
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	renew := func() error {
		if err := checkJobAccess(ctx); err != nil {
			return err
		}
		return c.RenewReadLease(ctx, route.PVCUID, ag.token(route, auth.PermRead), id, path, key)
	}
	if err := renew(); err != nil {
		return err
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := c.DeleteReadLease(cleanup, route.PVCUID, ag.token(route, auth.PermRead), id); err != nil {
			s.cfg.Logf("read lease cleanup for %s failed: %v", route.PVCUID, err)
		}
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(s.cfg.ReadLeaseRenewInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := renew(); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	err := run(ctx, agent.ReadLeaseToken(id, key))
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	cancel(nil)
	<-done
	return err
}
