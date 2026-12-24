package cluster

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/torresmo-dev/torresmo/internal/runtime"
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
		if err := m.CreateCluster(ctx, name, 2, "", ""); err != nil {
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

	if err := m.CreateCluster(ctx, "dev", 1, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := rt.NetworkSubnet("torresmo-dev"); got != "10.245.0.0/17" {
		t.Errorf("subnet = %s, want the next free range", got)
	}
}

func TestExplicitOverlappingCIDRFailsClearlyAndLeavesNothing(t *testing.T) {
	m, rt := newManager(t)
	ctx := context.Background()
	if err := m.CreateCluster(ctx, "one", 1, "", "10.244.0.0/16"); err != nil {
		t.Fatal(err)
	}
	err := m.CreateCluster(ctx, "two", 1, "", "10.244.0.0/16")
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

func TestFailedCreationRollsBackAndNameCanBeReused(t *testing.T) {
	m, rt := newManager(t)
	ctx := context.Background()
	rt.OnCreateContainer(func(c *runtime.ContainerConfig) error {
		if strings.HasSuffix(c.Name, "-worker-1") {
			return errors.New("no space left on device")
		}
		return nil
	})

	if err := m.CreateCluster(ctx, "dev", 2, "", ""); err == nil {
		t.Fatal("expected the creation to fail")
	}
	if _, err := m.GetCluster(ctx, "dev"); err == nil {
		t.Error(`a failed cluster must not stay recorded (it used to stay "Creating")`)
	}
	if rt.NetworkExists("torresmo-dev") {
		t.Error("the network must be removed")
	}
	if n := rt.ContainerCount(); n != 0 {
		t.Errorf("containers left = %d, want 0 (the control plane was created before the failure)", n)
	}

	rt.OnCreateContainer(nil)
	if err := m.CreateCluster(ctx, "dev", 2, "", ""); err != nil {
		t.Errorf("retrying with the same name: %v", err)
	}
}

func TestDeletedClusterFreesItsRange(t *testing.T) {
	m, rt := newManager(t)
	ctx := context.Background()
	_ = m.CreateCluster(ctx, "one", 1, "", "")
	if err := m.DeleteCluster(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	_ = m.CreateCluster(ctx, "two", 1, "", "")
	if got := rt.NetworkSubnet("torresmo-two"); got != "10.244.0.0/17" {
		t.Errorf("subnet = %s, want the range freed by the deleted cluster", got)
	}
}

func TestDeleteClusterRemovesItsNetworksAndVolumes(t *testing.T) {
	m, rt := newManager(t)
	ctx := context.Background()
	if err := m.CreateCluster(ctx, "dev", 1, "", ""); err != nil {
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
