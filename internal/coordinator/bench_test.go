package coordinator

import (
	"context"
	"fmt"
	"testing"
)

// Resolve/Release and Acquire run once per gateway request (per 1 MiB part for transfers); PVC lookups run on every
// authorisation; PVCs on every list refresh (every 30s per open page).

func benchFix(b *testing.B) *fix {
	b.Helper()
	f := newFix(b)
	f.std()
	f.rec("uid-1")
	f.workload("n1", "198.51.100.1:8090", 7)
	f.rec("uid-1")
	if _, err := f.c.Resolve(context.Background(), "uid-1", DemandLive); err != nil {
		b.Fatal(err)
	}
	f.c.Release("uid-1")
	return f
}

func BenchmarkResolveRelease(b *testing.B) {
	f := benchFix(b)
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		rt, err := f.c.Resolve(ctx, "uid-1", DemandLive)
		if err != nil {
			b.Fatal(err)
		}
		f.c.Acquire(rt).Release()
		f.c.Release("uid-1")
	}
}

func BenchmarkResolveParallel(b *testing.B) {
	f := benchFix(b)
	ctx := context.Background()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			rt, err := f.c.Resolve(ctx, "uid-1", DemandLive)
			if err != nil {
				b.Error(err)
				return
			}
			f.c.Acquire(rt).Release()
			f.c.Release("uid-1")
		}
	})
}

func BenchmarkPVC(b *testing.B) {
	f := benchFix(b)
	b.ReportAllocs()
	for b.Loop() {
		if _, ok := f.c.PVC("uid-1"); !ok {
			b.Fatal("missing")
		}
	}
}

func BenchmarkPVCs(b *testing.B) {
	for _, n := range []int{10, 1000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			f := newFix(b, func(c *Config) { c.MaxActive, c.MaxPerNamespace = 10_000, 10_000 })
			for i := range n {
				pv, uid := fmt.Sprintf("pv-%d", i), fmt.Sprintf("uid-%d", i)
				f.add(mkPV(pv, "pvu-"+uid), mkPVC(fmt.Sprintf("data-%d", i), uid, pv))
				f.rec(uid)
			}
			if got := len(f.c.PVCs()); got != n {
				b.Fatalf("%d pvcs", got)
			}
			b.ReportAllocs()
			for b.Loop() {
				_ = f.c.PVCs()
			}
		})
	}
}

func BenchmarkParsePolicy(b *testing.B) {
	labels := map[string]string{"app": "x", "pvc-gateway.io/allow-write": "false", "pvc-gateway.io/allow-read": "true", "team": "llm"}
	b.ReportAllocs()
	for b.Loop() {
		_ = ParsePolicy(labels)
	}
}
