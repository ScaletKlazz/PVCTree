package gateway

import (
	"encoding/json"
	"testing"
	"time"

	"pvc-gateway/internal/agent"
	"pvc-gateway/internal/coordinator"
)

var exampleTasks = []coordinator.Task{{
	Kind: "Job", APIVersion: "batch.volcano.sh/v1alpha1", Name: "train-llama",
	Pods: []coordinator.TaskPod{{
		Name: "train-llama-worker-0", Node: "node18", Phase: "Running", Ready: true, Terminating: false,
		StartedAt: time.Date(2026, 12, 3, 5, 44, 52, 0, time.UTC),
		Mounts:    []coordinator.PodMount{{Container: "worker", MountPath: "/data", SubPath: "", ReadOnly: false}},
		Mounted:   true,
	}},
}}

func TestConsumersEndpointJSON(t *testing.T) { // docs/api.md "使用中的任务"
	g := newGW(t)
	g.r.consumers = func(uid string) ([]coordinator.Task, error) {
		if uid != "uid-1" {
			t.Errorf("uid %s", uid)
		}
		return exampleTasks, nil
	}
	c, b := g.get("tok-alice", "/uid-1/consumers")
	const want = `{"tasks":[{"kind":"Job","apiVersion":"batch.volcano.sh/v1alpha1","name":"train-llama","pods":[{"name":"train-llama-worker-0","node":"node18","phase":"Running","ready":true,"terminating":false,"startedAt":"2026-12-03T05:44:52Z","mounts":[{"container":"worker","mountPath":"/data","subPath":"","readOnly":false}],"mounted":true}]}]}` + "\n"
	if c != 200 || string(b) != want {
		t.Fatalf("%d\n got %s\nwant %s", c, b, want)
	}
}

func TestConsumersEndpointNeverReturnsNull(t *testing.T) {
	g := newGW(t)
	c, b := g.get("tok-alice", "/uid-1/consumers") // the router has nothing
	if c != 200 || string(b) != "{\"tasks\":[]}\n" {
		t.Fatalf("%d %s", c, b)
	}
	g.r.consumers = func(string) ([]coordinator.Task, error) {
		return []coordinator.Task{{Kind: "Pod", APIVersion: "v1", Name: "p", Pods: []coordinator.TaskPod{{Name: "p"}}}}, nil
	}
	_, b = g.get("tok-alice", "/uid-1/consumers")
	var raw map[string][]map[string]any
	must(t, json.Unmarshal(b, &raw))
	pod := raw["tasks"][0]["pods"].([]any)[0].(map[string]any)
	if mounts, ok := pod["mounts"].([]any); !ok || len(mounts) != 0 {
		t.Fatalf("mounts must be an empty array, got %#v", pod["mounts"])
	}
	if _, ok := pod["startedAt"]; ok {
		t.Fatalf("a pod that has not started has no startedAt: %v", pod)
	}
	g.r.consumers = func(string) ([]coordinator.Task, error) {
		return []coordinator.Task{{Kind: "Pod", Name: "p"}}, nil // pods nil
	}
	_, b = g.get("tok-alice", "/uid-1/consumers")
	must(t, json.Unmarshal(b, &raw))
	if pods, ok := raw["tasks"][0]["pods"].([]any); !ok || len(pods) != 0 {
		t.Fatalf("pods must be an empty array, got %#v", raw["tasks"][0]["pods"])
	}
}

func TestConsumersEndpointPermissions(t *testing.T) { // same read permission as files
	g := newGW(t)
	g.r.consumers = func(string) ([]coordinator.Task, error) { return exampleTasks, nil }
	for name, tc := range map[string]struct {
		tok, uid string
		want     int
	}{
		"no token":                 {"", "uid-1", 401},
		"bad token":                {"forged", "uid-1", 401},
		"read grant":               {"tok-bob", "uid-1", 200},
		"write grant":              {"tok-alice", "uid-1", 200},
		"grant for another ns":     {"tok-carol", "uid-1", 403},
		"pvc in another namespace": {"tok-alice", "uid-x", 403},
		"unknown pvc":              {"tok-alice", "nope", 404},
	} {
		if c, b := g.get(tc.tok, "/"+tc.uid+"/consumers"); c != tc.want {
			t.Errorf("%s: %d %s", name, c, b)
		}
	}
	// a denied request never reached the router
	g.r.consumers = func(string) ([]coordinator.Task, error) {
		t.Error("router called for a denied request")
		return nil, nil
	}
	g.get("tok-carol", "/uid-1/consumers")
	g.get("", "/uid-1/consumers")
}

func TestConsumersEndpointErrors(t *testing.T) {
	g := newGW(t)
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"deleting": {coordinator.ErrDeleting, 410, "pvc_deleted"},
		"notfound": {coordinator.ErrNotFound, 404, "pvc_not_found"},
	} {
		g.r.consumers = func(string) ([]coordinator.Task, error) { return nil, tc.err }
		c, b := g.get("tok-alice", "/uid-1/consumers")
		t.Run(name, func(t *testing.T) { g.wantErr(tc.status, tc.code, c, b) })
	}
	g.r.consumers = nil
}

func TestConsumersDoNotOpenDemand(t *testing.T) { // listing consumers is metadata: it must not start a temp agent or keep one alive
	g := newGW(t)
	g.get("tok-alice", "/uid-1/consumers")
	if g.r.count(coordinator.DemandLive)+g.r.count(coordinator.DemandScan) != 0 || g.r.openDemand() != 0 {
		t.Fatal("consumers touched the live path")
	}
}

func TestStaticRouterConsumers(t *testing.T) {
	cfg := agent.LocalConfig{Agent: "http://127.0.0.1:8090", PVCs: []agent.LocalPVC{
		{UID: "a", PVUID: "pa", Namespace: "ns", Name: "a", Path: "x", Consumers: json.RawMessage(`[{"kind":"Job","apiVersion":"batch/v1","name":"j","pods":[{"name":"j-0","node":"local","phase":"Running","ready":true,"terminating":false,"startedAt":"2026-12-03T05:44:52Z","mounts":[{"container":"c","mountPath":"/data","subPath":"","readOnly":true}],"mounted":true}]}]`)},
		{UID: "b", PVUID: "pb", Namespace: "ns", Name: "b", Path: "y"},
	}}
	r, err := NewStaticRouter(cfg, secret)
	must(t, err)
	ts, err := r.Consumers(t.Context(), "a")
	must(t, err)
	if len(ts) != 1 || ts[0].Name != "j" || !ts[0].Pods[0].Mounts[0].ReadOnly || !ts[0].Pods[0].StartedAt.Equal(time.Date(2026, 12, 3, 5, 44, 52, 0, time.UTC)) {
		t.Fatalf("%+v", ts)
	}
	ts[0].Name = "mutated" // callers cannot corrupt the router's copy
	if again, _ := r.Consumers(t.Context(), "a"); again[0].Name != "j" {
		t.Fatal("the router must return a copy")
	}
	if ts, err := r.Consumers(t.Context(), "b"); err != nil || len(ts) != 0 {
		t.Fatalf("a PVC without consumers: %v %v", ts, err)
	}
	if _, err := r.Consumers(t.Context(), "zzz"); err == nil {
		t.Fatal("unknown uid")
	}
	cfg.PVCs[1].Consumers = json.RawMessage(`{"not":"an array"}`)
	if _, err := NewStaticRouter(cfg, secret); err == nil {
		t.Fatal("a malformed consumers entry must fail at startup, not at the first request")
	}
}

func TestLocalConfigExampleHasConsumersForVolA(t *testing.T) {
	cfg, err := agent.LoadLocalConfig("../../deploy/local/local.json")
	must(t, err)
	r, err := NewStaticRouter(cfg, secret)
	must(t, err)
	ts, err := r.Consumers(t.Context(), "local-vol-a")
	must(t, err)
	if len(ts) == 0 || len(ts[0].Pods) == 0 {
		t.Fatalf("deploy/local/local.json must show one example task for vol-a: %+v", ts)
	}
	if ts, _ := r.Consumers(t.Context(), "local-vol-b"); len(ts) != 0 {
		t.Fatalf("vol-b has none: %+v", ts)
	}
}
