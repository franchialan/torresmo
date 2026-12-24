package network

import (
	"errors"
	"testing"
)

func TestSplitPodCIDR(t *testing.T) {
	env, ns, err := SplitPodCIDR("10.244.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	if env != "10.244.0.0/17" {
		t.Errorf("env = %s, want the lower half 10.244.0.0/17", env)
	}
	if len(ns) != 128 || ns[0] != "10.244.128.0/24" || ns[127] != "10.244.255.0/24" {
		t.Errorf("namespace subnets = %d [%s .. %s], want 128 /24s from 10.244.128.0", len(ns), ns[0], ns[len(ns)-1])
	}

	// A host address inside the block is normalized.
	if env, ns, _ := SplitPodCIDR("10.50.7.9/20"); env != "10.50.0.0/21" || len(ns) != 8 || ns[0] != "10.50.8.0/24" {
		t.Errorf("/20 = %s %v", env, ns)
	}
	if env, ns, _ := SplitPodCIDR("10.60.4.0/23"); env != "10.60.4.0/24" || len(ns) != 1 || ns[0] != "10.60.5.0/24" {
		t.Errorf("/23 = %s %v", env, ns)
	}
	// Too small to split: the environment network uses it whole.
	if env, ns, _ := SplitPodCIDR("192.168.9.0/24"); env != "192.168.9.0/24" || ns != nil {
		t.Errorf("/24 = %s %v", env, ns)
	}

	for _, bad := range []string{"", "10.0.0.0", "fd00::/64", "nonsense/8"} {
		if _, _, err := SplitPodCIDR(bad); err == nil {
			t.Errorf("SplitPodCIDR(%q): want an error", bad)
		}
	}
}

func TestNames(t *testing.T) {
	cases := map[string]string{
		NetworkName("dev"):                          "torresmo-dev",
		NamespaceNetworkName("dev", "cache"):        "torresmo-dev--cache",
		PodContainerName("dev", "cache", "redis-0"): "torresmo-dev_cache_redis-0",
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	got := ServiceNames("redis", "cache")
	want := []string{"redis.cache", "redis.cache.svc", "redis.cache.svc.torresmo.local"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("ServiceNames = %v, want %v", got, want)
			break
		}
	}
}

func TestNetworkErrors(t *testing.T) {
	if !IsSubnetOverlap(errors.New("invalid pool request: Pool overlaps with other one on this address space")) {
		t.Error("Docker overlap error not recognized")
	}
	if !IsAlreadyExists(errors.New("Error response from daemon: network with name torresmo-dev--cache already exists")) {
		t.Error("Docker duplicate-name error not recognized")
	}
}
