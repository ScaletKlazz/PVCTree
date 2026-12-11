// Command gateway runs File Gateway, Mount Coordinator and In-Memory Indexer in one process.
// PVCGW_MODE=cluster (default) watches Kubernetes; PVCGW_MODE=local serves the PVCs of PVCGW_LOCAL_CONFIG through one agent.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/auth"
	"pvc-gateway/internal/coordinator"
	"pvc-gateway/internal/gateway"
	"pvc-gateway/internal/indexer"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int64) int64 {
	if v := os.Getenv(k); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			log.Fatalf("%s: %v", k, err)
		}
		return n
	}
	return def
}

func envDur(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			log.Fatalf("%s: %v", k, err)
		}
		return d
	}
	return def
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	agentSecret, cursorSecret := []byte(os.Getenv("PVCGW_AGENT_TOKEN_SECRET")), []byte(os.Getenv("PVCGW_CURSOR_SECRET"))
	if len(agentSecret) < 16 || len(cursorSecret) < 16 {
		return errors.New("PVCGW_AGENT_TOKEN_SECRET and PVCGW_CURSOR_SECRET must be at least 16 bytes")
	}
	usersFile := os.Getenv("PVCGW_USERS_FILE")
	if usersFile == "" {
		return errors.New("PVCGW_USERS_FILE is required")
	}
	ub, err := os.ReadFile(usersFile)
	if err != nil {
		return err
	}
	users, err := gateway.ParseUsers(ub)
	if err != nil {
		return err
	}
	var eb [8]byte
	_, _ = rand.Read(eb[:])
	clusterID := env("PVCGW_CLUSTER_ID", "default")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The coordinator, the agents adapter and the indexer reference each other; these variables close the loop.
	var ix *indexer.Indexer
	var router gateway.Router
	var nodes gateway.NodeReporter
	agents := gateway.NewAgents(routerFunc(func() gateway.Router { return router }), nil, nil)
	ix = indexer.New(indexer.Config{
		Epoch: hex.EncodeToString(eb[:]), CursorSecret: cursorSecret, CursorTTL: time.Minute,
		PrefetchDepth: int(envInt("PVCGW_INDEX_PREFETCH_DEPTH", 3)), PrefetchMaxDirs: int(envInt("PVCGW_INDEX_PREFETCH_MAX_DIRS", 256)),
		MaxBytes: envInt("PVCGW_INDEX_MAX_BYTES", 512<<20), MaxBytesPerPVC: envInt("PVCGW_INDEX_MAX_BYTES_PER_PVC", 128<<20),
		MaxEntriesPerPVC: envInt("PVCGW_INDEX_MAX_ENTRIES_PER_PVC", 1_000_000),
	}, agents)

	mode := env("PVCGW_MODE", "cluster")
	switch mode {
	case "local":
		cfg, err := agent.LoadLocalConfig(os.Getenv("PVCGW_LOCAL_CONFIG"))
		if err != nil {
			return err
		}
		sr, err := gateway.NewStaticRouter(cfg, agentSecret)
		if err != nil {
			return err
		}
		router = sr
		for _, p := range sr.PVCs() {
			if err := ix.Register(indexer.Key{ClusterID: clusterID, PVCUID: p.UID, PVUID: p.PVUID}); err != nil {
				return err
			}
		}
		log.Printf("local mode: %d PVCs via %s", len(cfg.PVCs), cfg.Agent)
	case "cluster":
		cs, err := kubeClient()
		if err != nil {
			return err
		}
		co := coordinator.New(coordinatorConfig(clusterID, agentSecret), cs, coordinator.Hooks{
			OnRegistered: func(p coordinator.PVCInfo) {
				if err := ix.Register(indexer.Key{ClusterID: clusterID, PVCUID: p.UID, PVUID: p.PVUID}); err != nil {
					log.Printf("index register %s: %v", p.UID, err)
				}
			},
			OnDeleted: func(p coordinator.PVCInfo) {
				if err := ix.Delete(indexer.Key{ClusterID: clusterID, PVCUID: p.UID, PVUID: p.PVUID}); err != nil {
					log.Printf("index delete %s: %v", p.UID, err)
				}
			},
			OnPolicyRevoked: policyRevokedHook(ix, clusterID, log.Printf),
			Generation: func(ctx context.Context, route coordinator.Route) (uint64, error) {
				return agents.Generation(ctx, route)
			},
			Fence: func(ctx context.Context, old coordinator.Route, newGen uint64) error {
				return agents.Control(ctx, old, newGen, func(c *agent.Client, uid, tok string) error { return c.Fence(ctx, uid, tok) })
			},
			ReleaseVolume: func(ctx context.Context, old coordinator.Route, uid string) error {
				return agents.Control(ctx, old, old.Gen, func(c *agent.Client, uid, tok string) error { return c.Release(ctx, uid, tok) })
			},
		})
		router, nodes = co, co
		go func() {
			if err := co.Run(ctx); err != nil {
				log.Fatalf("coordinator: %v", err)
			}
		}()
	default:
		return fmt.Errorf("PVCGW_MODE must be cluster or local (got %q)", mode)
	}

	srv := gateway.New(gateway.Config{
		Router: router, Users: users, Indexer: ix, Agents: agents, Nodes: nodes, ClusterID: clusterID,
		AgentSecret: agentSecret, CursorSecret: cursorSecret,
		ChunkSize: envInt("PVCGW_CHUNK_SIZE", 1<<20), ResumeWait: envDur("PVCGW_RESUME_WAIT", time.Minute),
		MaxTransfers: int(envInt("PVCGW_MAX_TRANSFERS", 64)), MaxTransfersPerPVC: int(envInt("PVCGW_MAX_TRANSFERS_PER_PVC", 32)),
	})
	go srv.Run(ctx)
	hs := &http.Server{Addr: env("PVCGW_LISTEN", ":8080"), Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	}()
	log.Printf("gateway (%s mode) listening on %s", mode, hs.Addr)
	if err := hs.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// listEnv reads a comma separated list: trimmed, empty items and duplicates dropped, order kept.
func listEnv(k string) (out []string) {
	for _, s := range strings.Split(os.Getenv(k), ",") {
		if s = strings.TrimSpace(s); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func coordinatorConfig(clusterID string, agentSecret []byte) coordinator.Config {
	maxActive, maxPerNS := agentQuota()
	return coordinator.Config{
		ClusterID: clusterID, AgentImage: env("PVCGW_AGENT_IMAGE", ""), AgentPort: int(envInt("PVCGW_AGENT_PORT", 8090)), TokenSecret: agentSecret,
		IdleTTL: envDur("PVCGW_AGENT_IDLE_TTL", 0), StartupTimeout: envDur("PVCGW_AGENT_STARTUP_TIMEOUT", time.Minute),
		Debounce: envDur("PVCGW_MOUNT_DEBOUNCE", 3*time.Second), DrainTimeout: envDur("PVCGW_DRAIN_TIMEOUT", 30*time.Second),
		FenceTimeout: envDur("PVCGW_FENCE_TIMEOUT", 10*time.Second), NodeSyncInterval: envDur("PVCGW_NODE_SYNC_INTERVAL", 30*time.Second), TombstoneTTL: envDur("PVCGW_TOMBSTONE_TTL", 24*time.Hour),
		MaxActive: maxActive, MaxPerNamespace: maxPerNS, MaxCreateRetries: 3,
		Namespace: os.Getenv("PVCGW_NAMESPACE"), ImagePullSecrets: listEnv("PVCGW_AGENT_IMAGE_PULL_SECRETS"), WatchNamespaces: listEnv("PVCGW_WATCH_NAMESPACES"),
	}
}

func kubeClient() (kubernetes.Interface, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		if cfg, err = clientcmd.BuildConfigFromFlags("", os.Getenv("KUBECONFIG")); err != nil {
			return nil, fmt.Errorf("no in-cluster config and KUBECONFIG failed: %w", err)
		}
	}
	// client-go defaults to 5 QPS / burst 10. The coordinator's reconciles share it; keep it well above what a busy page causes.
	cfg.QPS = float32(envInt("PVCGW_KUBE_QPS", 50))
	cfg.Burst = int(envInt("PVCGW_KUBE_BURST", 100))
	return kubernetes.NewForConfig(cfg)
}

// routerFunc lets Agents be built before the router exists.
type routerFunc func() gateway.Router

func (f routerFunc) PVCs() []coordinator.PVCInfo                { return f().PVCs() }
func (f routerFunc) PVC(uid string) (coordinator.PVCInfo, bool) { return f().PVC(uid) }
func (f routerFunc) Resolve(ctx context.Context, uid string, d coordinator.Demand) (coordinator.Route, error) {
	return f().Resolve(ctx, uid, d)
}
func (f routerFunc) Release(uid string)                             { f().Release(uid) }
func (f routerFunc) TokenSecretFor(r coordinator.Route) []byte      { return f().TokenSecretFor(r) }
func (f routerFunc) Acquire(r coordinator.Route) *coordinator.Lease { return f().Acquire(r) }
func (f routerFunc) Consumers(ctx context.Context, uid string) ([]coordinator.Task, error) {
	return f().Consumers(ctx, uid)
}

var _ = auth.PermFence

// policyRevokedHook evicts the PVC's index when allow-read turns false. Evict, not Delete: the UID stays registered and the index is
// rebuilt when the label goes back to true (Delete would tombstone the PVC for the whole retention window).
func policyRevokedHook(ix *indexer.Indexer, clusterID string, logf func(string, ...any)) func(coordinator.PVCInfo) {
	return func(p coordinator.PVCInfo) {
		k := indexer.Key{ClusterID: clusterID, PVCUID: p.UID, PVUID: p.PVUID}
		if err := ix.EvictPVC(k); err != nil {
			logf("index evict of %s after a policy change: %v", p.UID, err)
		}
	}
}

// agentQuota: concurrent temporary agents allowed cluster-wide and per namespace. Agents are long-lived
// (no idle reclaim), so these caps are what bounds them.
func agentQuota() (global, perNamespace int) {
	return int(envInt("PVCGW_AGENT_MAX_ACTIVE", 500)), int(envInt("PVCGW_AGENT_MAX_PER_NAMESPACE", 50))
}
