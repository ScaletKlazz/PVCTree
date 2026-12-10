package main

import (
	"context"
	"slices"
	"testing"

	"pvc-gateway/internal/coordinator"
	"pvc-gateway/internal/indexer"
)

func TestListEnv(t *testing.T) {
	for in, want := range map[string][]string{
		"":                     nil,
		"example-research":              {"example-research"},
		" a , b,,a ,":          {"a", "b"}, // trimmed, empties dropped, duplicates removed, order kept
		"pvcgw-registry,other": {"pvcgw-registry", "other"},
		",,":                   nil,
	} {
		t.Setenv("X_LIST", in)
		if got := listEnv("X_LIST"); !slices.Equal(got, want) {
			t.Errorf("listEnv(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCoordinatorConfigFromEnv(t *testing.T) { // PVCGW_WATCH_NAMESPACES, PVCGW_NAMESPACE, PVCGW_AGENT_IMAGE_PULL_SECRETS
	t.Setenv("PVCGW_WATCH_NAMESPACES", "example-research, team-a")
	t.Setenv("PVCGW_NAMESPACE", "example-research")
	t.Setenv("PVCGW_AGENT_IMAGE_PULL_SECRETS", "pvcgw-registry")
	t.Setenv("PVCGW_AGENT_IMAGE", "registry.example/pvc-gateway:agent-1")
	c := coordinatorConfig("c1", []byte("0123456789abcdef"))
	if !slices.Equal(c.WatchNamespaces, []string{"example-research", "team-a"}) || c.Namespace != "example-research" ||
		!slices.Equal(c.ImagePullSecrets, []string{"pvcgw-registry"}) || c.AgentImage != "registry.example/pvc-gateway:agent-1" || c.ClusterID != "c1" {
		t.Fatalf("%+v", c)
	}
	t.Setenv("PVCGW_WATCH_NAMESPACES", "")
	t.Setenv("PVCGW_NAMESPACE", "")
	t.Setenv("PVCGW_AGENT_IMAGE_PULL_SECRETS", "")
	if c := coordinatorConfig("c1", []byte("0123456789abcdef")); len(c.WatchNamespaces) != 0 || c.Namespace != "" || len(c.ImagePullSecrets) != 0 {
		t.Fatalf("defaults must mean no restriction: %+v", c)
	}
}

func TestPolicyRevokedHookEvictsButDoesNotTombstone(t *testing.T) {
	ix := indexer.New(indexer.Config{Epoch: "e", CursorSecret: []byte("0123456789abcdef"), MaxBytes: 1 << 20, MaxBytesPerPVC: 1 << 20, MaxEntriesPerPVC: 100}, nopScanner{})
	k := indexer.Key{ClusterID: "c", PVCUID: "u", PVUID: "p"}
	if err := ix.Register(k); err != nil {
		t.Fatal(err)
	}
	if _, err := ix.Query(context.Background(), indexer.QueryRequest{Key: k, Path: "/"}); err != nil {
		t.Fatal(err)
	}
	if st, _ := ix.Status(k); st.State != indexer.StateReady {
		t.Fatalf("setup: %s", st.State)
	}
	hook := policyRevokedHook(ix, "c", func(string, ...any) {})
	hook(coordinator.PVCInfo{UID: "u", PVUID: "p"})
	st, err := ix.Status(k)
	if err != nil || st.State == indexer.StateReady || st.State == indexer.StateTombstoned {
		t.Fatalf("the index is evicted, not deleted: %+v %v", st, err)
	}
	if err := ix.Register(k); err != nil {
		t.Fatalf("the UID can still be registered: %v", err)
	}
	if _, err := ix.Query(context.Background(), indexer.QueryRequest{Key: k, Path: "/"}); err != nil {
		t.Fatalf("and queried again: %v", err)
	}
	hook(coordinator.PVCInfo{UID: "never-registered", PVUID: "x"}) // an unknown PVC is not an error worth a panic
}

type nopScanner struct{}

func (nopScanner) Scan(context.Context, indexer.Key, string, func([]indexer.Entry) error) error {
	return nil
}

func TestAgentQuotaDefaults(t *testing.T) {
	t.Setenv("PVCGW_AGENT_MAX_ACTIVE", "")
	t.Setenv("PVCGW_AGENT_MAX_PER_NAMESPACE", "")
	if a, n := agentQuota(); a != 500 || n != 50 {
		t.Fatalf("defaults: global %d per-namespace %d, want 500 / 50", a, n)
	}
	t.Setenv("PVCGW_AGENT_MAX_ACTIVE", "7")
	t.Setenv("PVCGW_AGENT_MAX_PER_NAMESPACE", "3")
	if a, n := agentQuota(); a != 7 || n != 3 {
		t.Fatalf("env override: %d %d", a, n)
	}
}
