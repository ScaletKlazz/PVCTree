// Command agent serves PVC filesystems: --mode=local|node|volume. The hidden subcommand "worker" is the
// hang-isolated child process the agent re-executes for metadata operations.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/auth"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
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

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			log.Fatalf("%s: %v", k, err)
		}
		return n
	}
	return def
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "worker" {
		if err := agent.ServeWorker(os.Stdin, os.Stdout, agent.LocalFS{}); err != nil {
			os.Exit(2)
		}
		return
	}
	mode := flag.String("mode", "", "local | node | volume")
	flag.Parse()
	if err := run(*mode); err != nil {
		log.Fatal(err)
	}
}

func run(mode string) error {
	secret := []byte(os.Getenv("PVCGW_AGENT_TOKEN_SECRET"))
	if len(secret) < 16 {
		return errors.New("PVCGW_AGENT_TOKEN_SECRET must be at least 16 bytes")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	pool := &agent.WorkerPool{
		Command:      func() *exec.Cmd { return exec.Command(exe, "worker") },
		Timeout:      envDur("PVCGW_OP_TIMEOUT", 5*time.Second),
		Quarantine:   envDur("PVCGW_QUARANTINE", 60*time.Second),
		StartTimeout: envDur("PVCGW_WORKER_START_TIMEOUT", 30*time.Second),
		MaxStuck:     envInt("PVCGW_MAX_STUCK_WORKERS", 8),
	}
	defer pool.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	uploadTTL := envDur("PVCGW_UPLOAD_TTL", 24*time.Hour) // 0 disables the sweep
	srv := &agent.Server{Ops: pool, Tokens: auth.Signer{Secret: secret}, ScanBatch: 512, UploadTTL: uploadTTL}
	listen := env("PVCGW_LISTEN", ":8090")
	switch mode {
	case "local":
		cfg, err := agent.LoadLocalConfig(os.Getenv("PVCGW_LOCAL_CONFIG"))
		if err != nil {
			return err
		}
		vols := map[string]agent.Volume{}
		for _, p := range cfg.PVCs {
			abs, err := filepath.Abs(p.Path)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(abs, 0o755); err != nil {
				return err
			}
			vols[p.UID] = agent.Volume{UID: p.UID, Path: abs, ReadOnly: p.ReadOnly}
		}
		srv.Volumes = func(uid string) (agent.Volume, bool) { v, ok := vols[uid]; return v, ok }
		srv.OnRelease = pool.Release
		go (&agent.UploadSweeper{Ops: pool, TTL: uploadTTL, Volumes: func() []agent.Volume {
			out := make([]agent.Volume, 0, len(vols))
			for _, v := range vols {
				out = append(out, v)
			}
			return out
		}}).Run(ctx)
		log.Printf("local mode: %d volumes", len(vols))
	case "volume":
		uid, p := os.Getenv("PVCGW_VOLUME_UID"), os.Getenv("PVCGW_VOLUME_PATH")
		if uid == "" || p == "" {
			return errors.New("PVCGW_VOLUME_UID and PVCGW_VOLUME_PATH are required")
		}
		v := agent.Volume{UID: uid, Path: p, ReadOnly: mountReadOnly(p), MountID: agent.OwnMountID(p)}
		if v.MountID == 0 {
			log.Printf("mount ID of %s unknown: the mount identity check is off", p)
		}
		srv.Volumes = func(u string) (agent.Volume, bool) { return v, u == uid }
		srv.OnRelease = pool.Release
		go (&agent.UploadSweeper{Ops: pool, TTL: uploadTTL, Volumes: func() []agent.Volume { return []agent.Volume{v} }}).Run(ctx)
	case "node":
		node, ip := os.Getenv("NODE_NAME"), os.Getenv("POD_IP")
		if node == "" || ip == "" {
			return errors.New("NODE_NAME and POD_IP are required")
		}
		_, port, _ := splitPort(listen)
		sync := &agent.NodeSync{Node: node, Addr: ip + ":" + port, GatewayURL: os.Getenv("PVCGW_GATEWAY_URL"), PodsDir: env("PVCGW_KUBELET_PODS_DIR", "/host/kubelet/pods"),
			Signer: auth.Signer{Secret: secret}}
		if sync.GatewayURL == "" {
			return errors.New("PVCGW_GATEWAY_URL is required")
		}
		srv.Volumes = sync.Volume
		srv.OnRelease = func(uid string) { pool.Release(uid); sync.Drop(uid) }
		go sync.Run(ctx, envDur("PVCGW_FULL_SYNC_INTERVAL", 30*time.Second), log.Printf)
		go (&agent.UploadSweeper{Ops: pool, TTL: uploadTTL, Volumes: sync.Volumes}).Run(ctx)
	default:
		return fmt.Errorf("--mode must be local, node or volume (got %q)", mode)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }) // touches no PVC
	mux.Handle("/", srv.Handler())
	hs := &http.Server{Addr: listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	}()
	log.Printf("agent %s listening on %s", mode, listen)
	if err := hs.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
