package orchestrator

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	v1 "github.com/torresmo-dev/torresmo/api/v1"
	"github.com/torresmo-dev/torresmo/internal/network"
	"github.com/torresmo-dev/torresmo/internal/runtime"
)

func relays(t *testing.T, rt *runtime.MockRuntime, namespace, service string) []runtime.Container {
	t.Helper()
	cs, err := rt.ListContainers(context.Background(), map[string]string{
		"torresmo.dev/cluster": "test", "torresmo.dev/namespace": namespace, network.LabelServiceRelay: service,
	})
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func envIP(t *testing.T, rt *runtime.MockRuntime, id string) string {
	t.Helper()
	d, err := rt.InspectContainer(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return d.NetworkSettings.Networks["torresmo-test"].IPAddress
}

func TestRemappedServiceIsServedByARelay(t *testing.T) {
	orch, rt, store := setupTest(t)
	mustCreate(t, orch, labeledPod("web-1", "default", "web"), labeledPod("web-2", "default", "web"),
		labeledPod("client", "default", "client"), labeledPod("other", "jobs", "other"))
	mustApply(t, orch, appService("web", "default", "web", 80, 8080))

	rs := relays(t, rt, "default", "web")
	if len(rs) != 1 {
		t.Fatalf("relays = %d, want 1", len(rs))
	}
	cfg := rt.ContainerConfigOf(rs[0].ID)
	if cfg.Name != "torresmo-test_default_web.svc" || cfg.Image != network.RelayImage {
		t.Errorf("relay = %s (%s)", cfg.Name, cfg.Image)
	}
	if !slices.Equal(cfg.Entrypoint, network.RelayEntrypoint()) || !slices.Equal(cfg.Command, []string{"80=web.default.endpoints:8080"}) {
		t.Errorf("relay entrypoint=%q command=%q", cfg.Entrypoint, cfg.Command)
	}

	relayIP := envIP(t, rt, rs[0].ID)
	for _, name := range []string{"web.default", "web.default.svc", "web.default.svc.torresmo.local"} {
		if got := lookup(t, rt, store, "jobs", "other", name); !slices.Equal(got, []string{relayIP}) {
			t.Errorf("%s = %v, want only the relay %s (pods listen on 8080, not 80)", name, got, relayIP)
		}
	}
	if got := lookup(t, rt, store, "default", "client", "web"); len(got) != 1 || got[0] == mustPod(t, store, "default", "web-1").PodIP {
		t.Errorf("short name web = %v, want the relay only", got)
	}
	if got := lookup(t, rt, store, "jobs", "other", "web"); got != nil {
		t.Errorf("short name resolved from another namespace: %v", got)
	}
	// The relay reaches every replica through the backend name.
	if got := rt.Resolve(rs[0].ID, "web.default.endpoints"); len(got) != 2 {
		t.Errorf("relay backend = %v, want both replicas", got)
	}
	if got := mustService(t, store, "default", "web").ClusterIP; got != relayIP {
		t.Errorf("ClusterIP = %q, want the relay %s", got, relayIP)
	}
}

func TestPodCreatedAfterARemappedServiceGetsOnlyTheBackendName(t *testing.T) {
	orch, rt, store := setupTest(t)
	mustApply(t, orch, appService("web", "default", "web", 80, 8080))
	mustCreate(t, orch, labeledPod("web-1", "default", "web"), labeledPod("client", "default", "client"))

	rs := relays(t, rt, "default", "web")
	if got := lookup(t, rt, store, "default", "client", "web.default"); len(rs) != 1 || !slices.Equal(got, []string{envIP(t, rt, rs[0].ID)}) {
		t.Errorf("web.default = %v, want the relay", got)
	}
	if got := rt.Resolve(rs[0].ID, "web.default.endpoints"); !slices.Equal(got, []string{mustPod(t, store, "default", "web-1").PodIP}) {
		t.Errorf("backend = %v, want the new pod", got)
	}
}

func TestRelayFollowsTheServicePorts(t *testing.T) {
	orch, rt, store := setupTest(t)
	mustCreate(t, orch, labeledPod("web-1", "default", "web"), labeledPod("client", "default", "client"))
	mustApply(t, orch, appService("web", "default", "web", 80, 8080))
	first := relays(t, rt, "default", "web")[0].ID

	// Re-applying the same service keeps the relay.
	mustApply(t, orch, appService("web", "default", "web", 80, 8080))
	if rs := relays(t, rt, "default", "web"); len(rs) != 1 || rs[0].ID != first {
		t.Errorf("an unchanged service replaced its relay: %v", rs)
	}

	// New ports replace it.
	svc := appService("web", "default", "web", 80, 9090)
	svc.Spec.Ports = append(svc.Spec.Ports, v1.ServicePort{Port: 443, TargetPort: 443})
	mustApply(t, orch, svc)
	rs := relays(t, rt, "default", "web")
	if len(rs) != 1 || rs[0].ID == first {
		t.Fatalf("relays after changing ports = %v", rs)
	}
	if got := rt.ContainerConfigOf(rs[0].ID).Command; !slices.Equal(got, []string{"80=web.default.endpoints:9090", "443=web.default.endpoints:443"}) {
		t.Errorf("relay specs = %q (ports that are not remapped are relayed too)", got)
	}

	// Without a remap, the pods get the names back and the relay goes away.
	mustApply(t, orch, appService("web", "default", "web", 8080, 8080))
	if rs := relays(t, rt, "default", "web"); len(rs) != 0 {
		t.Errorf("relay kept for a service that no longer remaps: %v", rs)
	}
	webIP := mustPod(t, store, "default", "web-1").PodIP
	if got := lookup(t, rt, store, "default", "client", "web.default"); !slices.Equal(got, []string{webIP}) {
		t.Errorf("web.default = %v, want the pod %s again", got, webIP)
	}
	if got := mustService(t, store, "default", "web").ClusterIP; got != webIP {
		t.Errorf("ClusterIP = %q, want %s", got, webIP)
	}
}

func TestDeletingTheServiceOrNamespaceRemovesTheRelay(t *testing.T) {
	orch, rt, _ := setupTest(t)
	ctx := context.Background()
	mustApply(t, orch, appService("web", "default", "web", 80, 8080))
	if err := orch.DeleteService(ctx, "test", "default", "web"); err != nil {
		t.Fatal(err)
	}
	if rs := relays(t, rt, "default", "web"); len(rs) != 0 {
		t.Errorf("relay left after deleting the service: %v", rs)
	}

	mustApply(t, orch, appService("api", "jobs", "api", 80, 8080))
	if err := orch.DeleteNamespace(ctx, "test", "jobs"); err != nil {
		t.Fatalf("deleting a namespace whose service has a relay: %v", err)
	}
	if rs := relays(t, rt, "jobs", "api"); len(rs) != 0 || rt.NetworkExists("torresmo-test--jobs") {
		t.Errorf("relays=%v network kept=%v after deleting the namespace", rs, rt.NetworkExists("torresmo-test--jobs"))
	}
}

func TestUDPPortsOfARelayedServiceAreReported(t *testing.T) {
	orch, rt, store := setupTest(t)
	svc := appService("dns", "default", "dns", 53, 5353)
	svc.Spec.Ports = append(svc.Spec.Ports, v1.ServicePort{Port: 53, TargetPort: 5353, Protocol: "UDP"})
	mustApply(t, orch, svc)

	if got := rt.ContainerConfigOf(relays(t, rt, "default", "dns")[0].ID).Command; !slices.Equal(got, []string{"53=dns.default.endpoints:5353"}) {
		t.Errorf("relay specs = %q, want only the TCP port", got)
	}
	if countEvents(t, store, "UDPPortNotServed") != 1 {
		t.Error("the unserved UDP port was not reported")
	}
}

func TestRelayFailureFailsTheApply(t *testing.T) {
	orch, rt, _ := setupTest(t)
	rt.OnCreateContainer(func(c *runtime.ContainerConfig) error {
		if c.Image == network.RelayImage {
			return errors.New("no space left on device")
		}
		return nil
	})
	err := orch.ApplyService(context.Background(), "test", appService("web", "default", "web", 80, 8080))
	if err == nil || !strings.Contains(err.Error(), "port relay") {
		t.Errorf("err = %v, want the relay failure", err)
	}
}
