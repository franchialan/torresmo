package cluster

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/storage"
	"github.com/torresmo-dev/torresmo/internal/storage/sqlite"
)

func newManager(t *testing.T) (*Manager, *runtime.MockRuntime) {
	t.Helper()
	store, err := sqlite.New(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	rt := runtime.NewMockRuntime()
	return NewManager(rt, store), rt
}

func TestClustersGetDistinctPodCIDRs(t *testing.T) {
	m, rt := newManager(t)
	ctx := context.Background()
	for _, name := range []string{"one", "two"} {
		if err := m.CreateCluster(ctx, name, "", ""); err != nil {
			t.Fatalf("creating %s: %v", name, err)
		}
	}
	// The environment network takes the lower half; namespaces get the rest.
	a, b := rt.NetworkSubnet("torresmo-one"), rt.NetworkSubnet("torresmo-two")
	if a != "10.244.0.0/17" || b != "10.245.0.0/17" {
		t.Errorf("subnets = %s, %s; want 10.244.0.0/17 and 10.245.0.0/17", a, b)
	}
	if info, _ := m.GetCluster(ctx, "two"); info.PodCIDR != "10.245.0.0/16" {
		t.Errorf("recorded pod CIDR = %s, want 10.245.0.0/16", info.PodCIDR)
	}
}

func TestAutoCIDRSkipsRangesUsedOutsideTorresmo(t *testing.T) {
	m, rt := newManager(t)
	ctx := context.Background()
	_, _ = rt.CreateNetwork(ctx, "someone-else", runtime.NetworkOptions{Subnet: "10.244.0.0/16"})

	if err := m.CreateCluster(ctx, "dev", "", ""); err != nil {
		t.Fatal(err)
	}
	if got := rt.NetworkSubnet("torresmo-dev"); got != "10.245.0.0/17" {
		t.Errorf("subnet = %s, want the next free range", got)
	}
}

func TestExplicitOverlappingCIDRFailsClearlyAndLeavesNothing(t *testing.T) {
	m, rt := newManager(t)
	ctx := context.Background()
	if err := m.CreateCluster(ctx, "one", "", "10.244.0.0/16"); err != nil {
		t.Fatal(err)
	}
	err := m.CreateCluster(ctx, "two", "", "10.244.0.0/16")
	if err == nil || !strings.Contains(err.Error(), "overlaps an existing network") {
		t.Fatalf("err = %v, want an overlap explanation", err)
	}
	if _, err := m.GetCluster(ctx, "two"); err == nil {
		t.Error("a failed cluster must not be recorded")
	}
	if rt.NetworkExists("torresmo-two") {
		t.Error("a failed cluster must not leave a network")
	}
}

func TestFailedCreationLeavesNoNetwork(t *testing.T) {
	m, rt := newManager(t)
	ctx := context.Background()
	_ = m.store.Close() // recording the cluster, after its network is created, fails

	if err := m.CreateCluster(ctx, "dev", "", ""); err == nil {
		t.Fatal("expected the creation to fail")
	}
	if rt.NetworkExists("torresmo-dev") {
		t.Error("the network of a failed creation must be removed")
	}
}

func TestClustersHaveNoNodeContainers(t *testing.T) {
	m, rt := newManager(t)
	ctx := context.Background()
	if err := m.CreateCluster(ctx, "dev", "light", ""); err != nil {
		t.Fatal(err)
	}
	if n := rt.ContainerCount(); n != 0 {
		t.Errorf("containers = %d, want none: pods are created on demand, nodes no longer exist", n)
	}
	nodes, err := m.GetNodes(ctx, "dev")
	if err != nil || len(nodes) != 1 || nodes[0].Name != LocalNode || nodes[0].Phase != "Running" {
		t.Errorf("nodes = %+v, %v; want the single virtual node %q", nodes, err, LocalNode)
	}
	if info, _ := m.GetCluster(ctx, "dev"); info.Nodes != 1 || info.ReadyNodes != 1 || info.Profile != "light" {
		t.Errorf("cluster = %+v", info)
	}
	if legacy, _ := m.IsLegacy(ctx, "dev"); legacy {
		t.Error("a new cluster is reported as created before v0.9")
	}
}

func TestClustersWithNodeRecordsAreLegacy(t *testing.T) {
	m, _ := newManager(t)
	ctx := context.Background()
	if err := m.CreateCluster(ctx, "old", "", ""); err != nil {
		t.Fatal(err)
	}
	// What Torresmo before v0.9 recorded for its Docker-in-Docker nodes.
	if err := m.store.SaveNode(ctx, &storage.NodeRecord{Name: "old-control-plane", ClusterName: "old", Role: "control-plane", Phase: "Running"}); err != nil {
		t.Fatal(err)
	}
	if legacy, err := m.IsLegacy(ctx, "old"); err != nil || !legacy {
		t.Errorf("IsLegacy = %v, %v; want true", legacy, err)
	}
	if err := m.DeleteCluster(ctx, "old"); err != nil {
		t.Errorf("a legacy cluster must still be deletable: %v", err)
	}
}

func TestDeletedClusterFreesItsRange(t *testing.T) {
	m, rt := newManager(t)
	ctx := context.Background()
	_ = m.CreateCluster(ctx, "one", "", "")
	if err := m.DeleteCluster(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	_ = m.CreateCluster(ctx, "two", "", "")
	if got := rt.NetworkSubnet("torresmo-two"); got != "10.244.0.0/17" {
		t.Errorf("subnet = %s, want the range freed by the deleted cluster", got)
	}
}

func TestDeleteClusterRemovesItsNetworksAndVolumes(t *testing.T) {
	m, rt := newManager(t)
	ctx := context.Background()
	if err := m.CreateCluster(ctx, "dev", "", ""); err != nil {
		t.Fatal(err)
	}
	owned := map[string]string{"torresmo.dev/managed": "true", "torresmo.dev/cluster": "dev"}
	_, _ = rt.CreateNetwork(ctx, "torresmo-dev--cache", runtime.NetworkOptions{Subnet: "10.244.128.0/24", Labels: owned})
	_, _ = rt.CreateVolume(ctx, "torresmo-dev_cache_redis-0_data", owned)
	_, _ = rt.CreateNetwork(ctx, "unrelated", runtime.NetworkOptions{})

	if err := m.DeleteCluster(ctx, "dev"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"torresmo-dev", "torresmo-dev--cache"} {
		if rt.NetworkExists(n) {
			t.Errorf("network %s left behind", n)
		}
	}
	if rt.VolumeExists("torresmo-dev_cache_redis-0_data") {
		t.Error("volume left behind")
	}
	if !rt.NetworkExists("unrelated") {
		t.Error("a network of another owner was removed")
	}
}
