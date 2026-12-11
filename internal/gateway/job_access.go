package gateway

import (
	"context"
	"time"

	"pvc-gateway/internal/coordinator"
)

type jobAccess struct {
	pvc  *pctx
	need string
}

type jobAccessKey struct{}

// withJobAccess checks current grants and PVC policy throughout an operation,
// including while an agent is blocked and emits no progress. Bindings also pin
// the original PV identity; a rebound PVC cannot inherit an old job.
func (s *Server) withJobAccess(parent context.Context, owner string, access []jobAccess, run func(context.Context) error) error {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	check := func() error {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		u := s.users.Load().ByName(owner)
		if u == nil {
			cancel(errForbidden)
			return errForbidden
		}
		for _, a := range access {
			p, err := s.forPVC(u, a.pvc.info.UID, a.need)
			if err == nil && (p.info.Unbound || p.info.PVUID != a.pvc.info.PVUID) {
				err = coordinator.ErrNotBound
			}
			if err != nil {
				cancel(err)
				return err
			}
		}
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	ctx = context.WithValue(ctx, jobAccessKey{}, check)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(s.cfg.PolicyCheckInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if check() != nil {
					return
				}
			}
		}
	}()
	err := run(ctx)
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	cancel(nil)
	<-done
	return err
}

func checkJobAccess(ctx context.Context) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if check, ok := ctx.Value(jobAccessKey{}).(func() error); ok {
		return check()
	}
	return nil
}
