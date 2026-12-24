package network

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/storage"
)

func TestPodEndpoint_UsesPodIP(t *testing.T) {
	pod := &storage.PodRecord{Name: "web", PodIP: "10.244.0.9", Labels: `{"app":"web"}`}
	ep, err := PodEndpoint(pod, 80)
	if err != nil {
		t.Fatal(err)
	}
	if ep.String() != "10.244.0.9:80" {
		t.Errorf("endpoint = %s, want 10.244.0.9:80", ep)
	}
}

func TestPodEndpoint_PodWithoutIPFails(t *testing.T) {
	pod := &storage.PodRecord{Name: "web", Phase: "Pending", Labels: `{}`}
	if _, err := PodEndpoint(pod, 80); err == nil {
		t.Fatal("expected error for pod without IP")
	}
}

func TestPodEndpoint_RejectsOutOfRangePort(t *testing.T) {
	for _, p := range []int{0, -1, 65536} {
		if _, err := PodEndpoint(&storage.PodRecord{Name: "web", PodIP: "10.244.0.9"}, p); err == nil {
			t.Errorf("port %d: expected error", p)
		}
	}
}

func TestSelectServicePod(t *testing.T) {
	svc := &storage.ServiceRecord{Name: "redis", Namespace: "default", Selector: `{"app":"redis"}`}
	pods := []storage.PodRecord{
		{Name: "other-ns", Namespace: "cache", Phase: "Running", Labels: `{"app":"redis"}`},
		{Name: "failed", Namespace: "default", Phase: "Failed", Labels: `{"app":"redis"}`},
		{Name: "running", Namespace: "default", Phase: "Running", Labels: `{"app":"redis","x":"y"}`},
		{Name: "unrelated", Namespace: "default", Phase: "Running", Labels: `{"app":"web"}`},
	}

	if got := SelectServicePod(svc, pods); got == nil || got.Name != "running" {
		t.Errorf("selected %v, want running pod in the service namespace", got)
	}
	if got := SelectServicePod(svc, pods[:2]); got == nil || got.Name != "failed" {
		t.Errorf("selected %v, want non-running fallback when nothing is running", got)
	}
	if got := SelectServicePod(svc, pods[3:]); got != nil {
		t.Errorf("selected %v, want nil when no pod matches", got.Name)
	}
	empty := &storage.ServiceRecord{Name: "x", Namespace: "default", Selector: `{}`}
	if got := SelectServicePod(empty, pods); got != nil {
		t.Errorf("selected %v, want nil for empty selector (must not match everything)", got.Name)
	}
}

func newTestForwarder(rt runtime.ContainerRuntime) *Forwarder {
	f := NewForwarder(rt)
	f.dial = func(string, time.Duration) error { return nil }
	f.freePort = func() (int, error) { return 40123, nil }
	f.readyWait = 0
	return f
}

var target = Endpoint{Host: "10.244.0.3", Port: 6379}

func TestForwarderStart_PublishesOnLoopbackOnlyInClusterNetwork(t *testing.T) {
	rt := runtime.NewMockRuntime()
	fw, err := newTestForwarder(rt).Start(context.Background(), "dev", 16379, target)
	if err != nil {
		t.Fatal(err)
	}
	cfg := rt.ContainerConfigOf(fw.ContainerID)
	if cfg == nil {
		t.Fatal("forwarder container not created")
	}

	if cfg.Image != ForwarderImage {
		t.Errorf("image = %q, want %q", cfg.Image, ForwarderImage)
	}
	if len(cfg.Ports) != 1 || cfg.Ports[0].HostIP != "127.0.0.1" || cfg.Ports[0].HostPort != 16379 {
		t.Fatalf("ports = %+v, want a single binding on 127.0.0.1:16379", cfg.Ports)
	}
	if got := strings.Join(cfg.Command, " "); !strings.Contains(got, "TCP:10.244.0.3:6379") {
		t.Errorf("command = %q, want it to relay to the target", got)
	}
	if len(cfg.Networks) != 1 || cfg.Networks[0] != "torresmo-dev" {
		t.Errorf("networks = %v, want [torresmo-dev]", cfg.Networks)
	}
	// Cluster deletion removes containers by these labels.
	if cfg.Labels["torresmo.dev/managed"] != "true" || cfg.Labels["torresmo.dev/cluster"] != "dev" {
		t.Errorf("labels = %v, want managed+cluster labels for cleanup on cluster delete", cfg.Labels)
	}
	if ok, _ := rt.ImageExists(context.Background(), ForwarderImage); !ok {
		t.Error("forwarder image should have been pulled when missing")
	}
}

func TestForwarderStart_ZeroLocalPortPicksFreePort(t *testing.T) {
	rt := runtime.NewMockRuntime()
	fw, err := newTestForwarder(rt).Start(context.Background(), "dev", 0, target)
	if err != nil {
		t.Fatal(err)
	}
	if fw.LocalPort != 40123 || rt.ContainerConfigOf(fw.ContainerID).Ports[0].HostPort != 40123 {
		t.Errorf("local port = %d, want the free port 40123", fw.LocalPort)
	}
}

func TestForwarderStart_RejectsInvalidLocalPortWithoutSideEffects(t *testing.T) {
	rt := runtime.NewMockRuntime()
	if _, err := newTestForwarder(rt).Start(context.Background(), "dev", -1, target); err == nil {
		t.Fatal("expected error")
	}
	if rt.ContainerCount() != 0 {
		t.Errorf("containers = %d, want 0", rt.ContainerCount())
	}
}

func TestForwarderStart_ReclaimsStaleForwarderForSamePort(t *testing.T) {
	rt := runtime.NewMockRuntime()
	f := newTestForwarder(rt)
	old, err := f.Start(context.Background(), "dev", 16379, target)
	if err != nil {
		t.Fatal(err)
	}
	_ = rt.StopContainer(context.Background(), old.ContainerID, 0) // previous session crashed

	if _, err := f.Start(context.Background(), "dev", 16379, target); err != nil {
		t.Fatalf("restart after stale forwarder: %v", err)
	}
	if rt.ContainerConfigOf(old.ContainerID) != nil {
		t.Error("stale forwarder should have been removed")
	}
	if rt.ContainerCount() != 1 {
		t.Errorf("containers = %d, want 1", rt.ContainerCount())
	}
}

func TestForwarderStart_RefusesToEvictLiveForwarder(t *testing.T) {
	rt := runtime.NewMockRuntime()
	f := newTestForwarder(rt)
	live, err := f.Start(context.Background(), "dev", 16379, target)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Start(context.Background(), "dev", 16379, target)
	if err == nil || !strings.Contains(err.Error(), "already forwarded by another torresmo session") {
		t.Fatalf("err = %v, want already-forwarded error", err)
	}
	if rt.ContainerConfigOf(live.ContainerID) == nil {
		t.Error("live forwarder must not be removed")
	}
}

func TestReclaimStale_IgnoresForwardersOfOtherClusters(t *testing.T) {
	rt := runtime.NewMockRuntime()
	f := newTestForwarder(rt)
	if _, err := f.Start(context.Background(), "dev", 16379, target); err != nil {
		t.Fatal(err)
	}
	// A real host-port clash is reported by the runtime; this check is per cluster.
	if err := f.reclaimStale(context.Background(), "other", 16379); err != nil {
		t.Errorf("reclaimStale for another cluster = %v, want nil", err)
	}
}

func TestForwarderStart_NotReadyCleansUp(t *testing.T) {
	rt := runtime.NewMockRuntime()
	f := newTestForwarder(rt)
	f.dial = func(string, time.Duration) error { return errors.New("connection refused") }

	_, err := f.Start(context.Background(), "dev", 16379, target)
	if err == nil || !strings.Contains(err.Error(), "did not become ready") {
		t.Fatalf("err = %v, want not-ready error", err)
	}
	if rt.ContainerCount() != 0 {
		t.Errorf("containers = %d, want 0 (no leaked forwarder)", rt.ContainerCount())
	}
}

func TestForwarderStop_RemovesContainer(t *testing.T) {
	rt := runtime.NewMockRuntime()
	f := newTestForwarder(rt)
	fw, err := f.Start(context.Background(), "dev", 16379, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Stop(context.Background(), fw); err != nil {
		t.Fatal(err)
	}
	if rt.ContainerCount() != 0 {
		t.Errorf("containers = %d, want 0", rt.ContainerCount())
	}
	if err := f.Stop(context.Background(), nil); err != nil {
		t.Errorf("Stop(nil) = %v, want nil", err)
	}
}

func TestIsPortInUse(t *testing.T) {
	cases := map[string]bool{
		"Bind for 127.0.0.1:6379 failed: port is already allocated": true,
		"listen tcp 127.0.0.1:6379: bind: address already in use":   true,
		"no such image": false,
	}
	for msg, want := range cases {
		if got := isPortInUse(errors.New(msg)); got != want {
			t.Errorf("isPortInUse(%q) = %v, want %v", msg, got, want)
		}
	}
}
