package orchestrator

import (
	"context"
	"slices"
	"testing"

	"github.com/torresmo-dev/torresmo/internal/runtime"
)

func TestPodIsAContainerOnTheEnvironmentAndNamespaceNetworks(t *testing.T) {
	orch, rt, store := setupTest(t)
	pod := labeledPod("redis-0", "cache", "redis")
	pod.Labels["torresmo.dev/cluster"] = "spoofed" // user labels cannot override Torresmo's
	mustCreate(t, orch, pod)

	rec := mustPod(t, store, "cache", "redis-0")
	cfg := rt.ContainerConfigOf(rec.ContainerID)
	if cfg.Name != "torresmo-test_cache_redis-0" {
		t.Errorf("container name = %q", cfg.Name)
	}
	if !slices.Equal(cfg.Networks, []string{"torresmo-test", "torresmo-test--cache"}) {
		t.Errorf("networks = %v", cfg.Networks)
	}
	if len(cfg.Ports) != 0 {
		t.Errorf("pod published ports on the host: %+v (only `proxy` exposes pods)", cfg.Ports)
	}
	if cfg.Labels["torresmo.dev/cluster"] != "test" || cfg.Labels["torresmo.dev/namespace"] != "cache" {
		t.Errorf("labels = %v", cfg.Labels)
	}
	if rec.PodIP == "" || rec.PodIP[:7] != "10.244." {
		t.Errorf("pod IP = %q, want an address of the environment network", rec.PodIP)
	}
	if rt.Resolve(rec.ContainerID, "redis-0.cache") == nil {
		t.Error("the pod does not resolve its own qualified name")
	}
}

func TestNamespaceNetworksGetSubnetsFromTheUpperHalf(t *testing.T) {
	orch, rt, _ := setupTest(t)
	ctx := context.Background()
	// A network outside Torresmo already uses the first candidate.
	if _, err := rt.CreateNetwork(ctx, "someone-else", runtime.NetworkOptions{Subnet: "10.244.128.0/24"}); err != nil {
		t.Fatal(err)
	}

	mustCreate(t, orch, labeledPod("a", "default", "x"), labeledPod("b", "default", "x"), labeledPod("c", "jobs", "x"))
	if got := rt.NetworkSubnet("torresmo-test--default"); got != "10.244.129.0/24" {
		t.Errorf("default namespace subnet = %q, want 10.244.129.0/24 (10.244.128.0/24 is taken)", got)
	}
	if got := rt.NetworkSubnet("torresmo-test--jobs"); got != "10.244.130.0/24" {
		t.Errorf("jobs namespace subnet = %q, want 10.244.130.0/24", got)
	}
	nets, _ := rt.ListNetworks(ctx, map[string]string{"torresmo.dev/cluster": "test", "torresmo.dev/network": "namespace"})
	if len(nets) != 2 {
		t.Errorf("namespace networks = %d, want 2 (one per namespace, reused by its pods)", len(nets))
	}

	if err := orch.DeletePod(ctx, "test", "jobs", "c"); err != nil {
		t.Fatal(err)
	}
	if err := orch.DeleteNamespace(ctx, "test", "jobs"); err != nil {
		t.Fatal(err)
	}
	if rt.NetworkExists("torresmo-test--jobs") {
		t.Error("deleting the namespace left its network behind")
	}
}

func TestNamespaceNetworkFallsBackToARuntimeSubnet(t *testing.T) {
	orch, rt, store := setupTest(t)
	ctx := context.Background()
	cl, _ := store.GetCluster(ctx, "test")
	cl.PodCIDR = "10.244.0.0/24" // too small to split
	if err := store.SaveCluster(ctx, cl); err != nil {
		t.Fatal(err)
	}

	mustCreate(t, orch, labeledPod("a", "default", "x"))
	if !rt.NetworkExists("torresmo-test--default") || rt.NetworkSubnet("torresmo-test--default") != "" {
		t.Errorf("namespace network exists=%v subnet=%q, want one with a runtime-picked subnet",
			rt.NetworkExists("torresmo-test--default"), rt.NetworkSubnet("torresmo-test--default"))
	}
}

func TestSameAliasesIgnoresTheShortContainerID(t *testing.T) {
	id := "0123456789abcdef"
	if !sameAliases([]string{"redis", "0123456789ab"}, []string{"redis"}, id) {
		t.Error("older daemons list the short container ID as an alias; it must not count")
	}
	if sameAliases([]string{"redis"}, []string{"redis", "cache"}, id) {
		t.Error("a missing alias went unnoticed")
	}
}
