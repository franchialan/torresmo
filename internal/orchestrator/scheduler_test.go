package orchestrator

import (
	"context"
	"strings"
	"testing"
	"time"

	v1 "github.com/torresmo-dev/torresmo/api/v1"
	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/storage"
	"github.com/torresmo-dev/torresmo/internal/storage/sqlite"
)

func schedulerStore(t *testing.T, nodes ...storage.NodeRecord) storage.Store {
	t.Helper()
	store, err := sqlite.New(t.TempDir() + "/s.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Now().Unix()
	if err := store.SaveCluster(context.Background(), &storage.ClusterRecord{
		Name: "c", Runtime: "mock", Profile: "standard", Phase: "Running",
		NodeCount: len(nodes), PodCIDR: "10.244.0.0/16", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		n.ClusterName, n.CreatedAt, n.UpdatedAt = "c", now, now
		if err := store.SaveNode(context.Background(), &n); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

func addPod(t *testing.T, store storage.Store, name, node, phase, ports string) {
	t.Helper()
	now := time.Now().Unix()
	if err := store.SavePod(context.Background(), &storage.PodRecord{
		Name: name, ClusterName: "c", Namespace: "default", Node: node, Phase: phase,
		Ports: ports, Labels: "{}", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
}

var (
	cp = storage.NodeRecord{Name: "c-control-plane", Role: "control-plane", Phase: "Running"}
	w1 = storage.NodeRecord{Name: "c-worker-1", Role: "worker", Phase: "Running"}
	w2 = storage.NodeRecord{Name: "c-worker-2", Role: "worker", Phase: "Running"}
)

func pick(t *testing.T, store storage.Store, ports ...int) (string, error) {
	t.Helper()
	// A fresh scheduler per call, like separate CLI invocations.
	n, err := NewScheduler(store).PickNode(context.Background(), "c", ports)
	if err != nil {
		return "", err
	}
	return n.Name, nil
}

func TestSchedulerSpreadsAcrossCLIInvocations(t *testing.T) {
	store := schedulerStore(t, cp, w1, w2)
	first, _ := pick(t, store)
	addPod(t, store, "a", first, "Running", "")
	second, _ := pick(t, store)
	if first == second {
		t.Errorf("both pods went to %s; placement must not reset between invocations", first)
	}
	if first == cp.Name || second == cp.Name {
		t.Error("workers must be preferred over the control plane")
	}
}

func TestSchedulerAvoidsNodesWithThePortInUse(t *testing.T) {
	store := schedulerStore(t, w1, w2)
	addPod(t, store, "redis-a", w1.Name, "Running", `[{"containerPort":6379}]`)
	addPod(t, store, "x", w2.Name, "Running", "")
	addPod(t, store, "y", w2.Name, "Running", "")

	got, err := pick(t, store, 6379)
	if err != nil {
		t.Fatal(err)
	}
	if got != w2.Name {
		t.Errorf("picked %s, want %s: the less loaded node already publishes 6379", got, w2.Name)
	}
}

func TestSchedulerExplainsWhenEveryNodeHasThePort(t *testing.T) {
	store := schedulerStore(t, w1)
	addPod(t, store, "redis-a", w1.Name, "Running", `[{"containerPort":6379}]`)

	_, err := pick(t, store, 6379)
	if err == nil || !strings.Contains(err.Error(), "6379 already in use on every node") {
		t.Fatalf("err = %v, want a port-conflict explanation", err)
	}
}

func TestSchedulerIgnoresPortsOfExitedPods(t *testing.T) {
	store := schedulerStore(t, w1)
	addPod(t, store, "old", w1.Name, "Failed", `[{"containerPort":6379}]`)
	if _, err := pick(t, store, 6379); err != nil {
		t.Errorf("exited pods hold no ports, got %v", err)
	}
}

func TestSchedulerUsesControlPlaneOnlyWhenNoWorkerFits(t *testing.T) {
	store := schedulerStore(t, cp, w1)
	if got, _ := pick(t, store, 6379); got != w1.Name {
		t.Errorf("picked %s, want the worker while it fits", got)
	}
	addPod(t, store, "redis-a", w1.Name, "Running", `[{"containerPort":6379}]`)
	if got, err := pick(t, store, 6379); err != nil || got != cp.Name {
		t.Errorf("got %q %v, want the control plane once the worker's port is taken", got, err)
	}
}

func TestSchedulerFallsBackToControlPlane(t *testing.T) {
	store := schedulerStore(t, cp)
	if got, err := pick(t, store); err != nil || got != cp.Name {
		t.Errorf("got %q %v, want the control plane in a single-node cluster", got, err)
	}
}

func TestSameAddonInTwoNamespacesOnOneNode(t *testing.T) {
	orch, rt, store := setupTest(t)
	ctx := context.Background()
	nodeID, _ := rt.CreateContainer(ctx, &runtime.ContainerConfig{Name: "test-worker-1"})
	node, _ := store.GetNode(ctx, "test", "test-worker-1")
	node.ContainerID = nodeID
	_ = store.SaveNode(ctx, node)

	for _, ns := range []string{"cache", "default"} {
		pod := &v1.Pod{
			TypeMeta:   v1.TypeMeta{APIVersion: "torresmo.io/v1", Kind: "Pod"},
			ObjectMeta: v1.ObjectMeta{Name: "worker-0", Namespace: ns},
			Spec:       v1.PodSpec{Containers: []v1.ContainerSpec{{Name: "c", Image: "alpine:3.19"}}},
		}
		if err := orch.CreatePod(ctx, "test", pod); err != nil {
			t.Fatalf("namespace %s: %v", ns, err)
		}
	}

	var names []string
	for _, c := range rt.ExecCalls(nodeID) {
		if len(c) > 4 && c[1] == "run" {
			names = append(names, c[4]) // docker run -d --name <name>
		}
	}
	if strings.Join(names, ",") != "cache_worker-0,default_worker-0" {
		t.Errorf("inner container names = %v, want namespaced, distinct names", names)
	}

	pod, _ := store.GetPod(ctx, "test", "cache", "worker-0")
	if _, err := orch.ExecInPod(ctx, pod, []string{"true"}, runtime.ExecOptions{}); err != nil {
		t.Fatal(err)
	}
	last := rt.ExecCalls(nodeID)[len(rt.ExecCalls(nodeID))-1]
	if last[len(last)-2] != "cache_worker-0" {
		t.Errorf("exec targeted %v, want the namespaced container", last)
	}
}

func TestLegacyPodsKeepTheirInnerName(t *testing.T) {
	legacy := &storage.PodRecord{Name: "redis-0", Labels: `{"torresmo.dev/dind":"true"}`}
	if got := nodeContainerName(legacy); got != "redis-0" {
		t.Errorf("legacy pod inner name = %q, want its pod name", got)
	}
	current := &storage.PodRecord{Name: "redis-0", Labels: `{"torresmo.dev/inner-name":"cache_redis-0"}`}
	if got := nodeContainerName(current); got != "cache_redis-0" {
		t.Errorf("inner name = %q, want the recorded one", got)
	}
}
