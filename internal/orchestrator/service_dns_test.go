package orchestrator

import (
	"context"
	"strings"
	"testing"

	v1 "github.com/torresmo-dev/torresmo/api/v1"
	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/storage"
)

// labeledPod builds a pod labelled app=<app>. Only redis pods publish a port,
// as clients do in real clusters; two pods cannot publish the same port on one node.
func labeledPod(name, namespace, app string) *v1.Pod {
	var ports []v1.PortSpec
	if app == "redis" {
		ports = []v1.PortSpec{{ContainerPort: 6379, Protocol: "tcp"}}
	}
	return &v1.Pod{
		TypeMeta:   v1.TypeMeta{APIVersion: "torresmo.io/v1", Kind: "Pod"},
		ObjectMeta: v1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{"app": app}},
		Spec: v1.PodSpec{Containers: []v1.ContainerSpec{{Name: name, Image: "alpine:3.19", Ports: ports}}},
	}
}

func appService(name, namespace, app string, port, target int) *v1.Service {
	return &v1.Service{
		TypeMeta:   v1.TypeMeta{APIVersion: "torresmo.io/v1", Kind: "Service"},
		ObjectMeta: v1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: v1.ServiceSpec{
			Ports:    []v1.ServicePort{{Port: port, TargetPort: target}},
			Selector: map[string]string{"app": app},
		},
	}
}

func mustPod(t *testing.T, store storage.Store, namespace, name string) *storage.PodRecord {
	t.Helper()
	p, err := store.GetPod(context.Background(), "test", namespace, name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func mustService(t *testing.T, store storage.Store, namespace, name string) *storage.ServiceRecord {
	t.Helper()
	s, err := store.GetService(context.Background(), "test", namespace, name)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// lastHostsBlock returns the managed /etc/hosts block most recently written into a pod.
func lastHostsBlock(t *testing.T, rt *runtime.MockRuntime, pod *storage.PodRecord) string {
	t.Helper()
	calls := rt.ExecCalls(pod.ContainerID)
	for i := len(calls) - 1; i >= 0; i-- {
		c := calls[i]
		if len(c) == 6 && c[0] == "sh" && c[1] == "-c" && strings.Contains(c[2], "torresmo services") {
			return c[4]
		}
	}
	t.Fatalf("no hosts update was written to pod %q", pod.Name)
	return ""
}

func TestServiceResolvesToBackingPod(t *testing.T) {
	orch, rt, store := setupTest(t)
	ctx := context.Background()

	if err := orch.CreatePod(ctx, "test", labeledPod("redis-0", "default", "redis")); err != nil {
		t.Fatal(err)
	}
	if err := orch.CreatePod(ctx, "test", labeledPod("app-0", "default", "app")); err != nil {
		t.Fatal(err)
	}
	if err := orch.ApplyService(ctx, "test", appService("redis", "default", "redis", 6379, 6379)); err != nil {
		t.Fatal(err)
	}

	redis := mustPod(t, store, "default", "redis-0")
	if got := mustService(t, store, "default", "redis").ClusterIP; got != redis.PodIP {
		t.Fatalf("service endpoint = %q, want backing pod IP %q", got, redis.PodIP)
	}

	want := redis.PodIP + "\tredis.default.svc.torresmo.local redis.default.svc redis.default redis\n"
	if block := lastHostsBlock(t, rt, mustPod(t, store, "default", "app-0")); !strings.Contains(block, want) {
		t.Errorf("app-0 hosts block = %q, want line %q", block, want)
	}
}

func TestServiceWithoutBackingPodHasNoEndpoint(t *testing.T) {
	orch, rt, store := setupTest(t)
	ctx := context.Background()

	if err := orch.CreatePod(ctx, "test", labeledPod("app-0", "default", "app")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if err := orch.ApplyService(ctx, "test", appService(name, "default", "nothing-"+name, 80, 80)); err != nil {
			t.Fatal(err)
		}
	}

	// Regression: services used to get sequential placeholder IPs inside the pod CIDR.
	for _, name := range []string{"a", "b"} {
		if got := mustService(t, store, "default", name).ClusterIP; got != "" {
			t.Errorf("service %q endpoint = %q, want empty", name, got)
		}
	}
	if block := lastHostsBlock(t, rt, mustPod(t, store, "default", "app-0")); block != "" {
		t.Errorf("hosts block = %q, want empty (no resolvable services)", block)
	}
}

func TestPodCreatedAfterServiceGetsEntry(t *testing.T) {
	orch, rt, store := setupTest(t)
	ctx := context.Background()

	if err := orch.ApplyService(ctx, "test", appService("redis", "default", "redis", 6379, 6379)); err != nil {
		t.Fatal(err)
	}
	if err := orch.CreatePod(ctx, "test", labeledPod("redis-0", "default", "redis")); err != nil {
		t.Fatal(err)
	}
	if err := orch.CreatePod(ctx, "test", labeledPod("app-0", "default", "app")); err != nil {
		t.Fatal(err)
	}

	redis := mustPod(t, store, "default", "redis-0")
	if got := mustService(t, store, "default", "redis").ClusterIP; got != redis.PodIP {
		t.Errorf("endpoint after pod creation = %q, want %q", got, redis.PodIP)
	}
	if block := lastHostsBlock(t, rt, mustPod(t, store, "default", "app-0")); !strings.Contains(block, " redis.default ") {
		t.Errorf("pod created after the service did not get its entry: %q", block)
	}
}

func TestShortServiceNameOnlyInSameNamespace(t *testing.T) {
	orch, rt, store := setupTest(t)
	ctx := context.Background()

	if err := orch.CreatePod(ctx, "test", labeledPod("redis-0", "default", "redis")); err != nil {
		t.Fatal(err)
	}
	if err := orch.CreatePod(ctx, "test", labeledPod("worker-0", "jobs", "worker")); err != nil {
		t.Fatal(err)
	}
	if err := orch.ApplyService(ctx, "test", appService("redis", "default", "redis", 6379, 6379)); err != nil {
		t.Fatal(err)
	}

	block := lastHostsBlock(t, rt, mustPod(t, store, "jobs", "worker-0"))
	if !strings.Contains(block, " redis.default") {
		t.Errorf("other-namespace pod should resolve redis.default: %q", block)
	}
	if strings.Contains(block, " redis\n") {
		t.Errorf("other-namespace pod must not resolve the short name: %q", block)
	}
}

func TestServiceSelectsOnlyPodsInItsNamespace(t *testing.T) {
	orch, _, store := setupTest(t)
	ctx := context.Background()

	if err := orch.CreatePod(ctx, "test", labeledPod("redis-0", "other", "redis")); err != nil {
		t.Fatal(err)
	}
	if err := orch.ApplyService(ctx, "test", appService("redis", "default", "redis", 6379, 6379)); err != nil {
		t.Fatal(err)
	}
	if got := mustService(t, store, "default", "redis").ClusterIP; got != "" {
		t.Errorf("endpoint = %q, want empty: the only matching pod is in another namespace", got)
	}
}

func TestDeletingBackingPodClearsEndpoint(t *testing.T) {
	orch, rt, store := setupTest(t)
	ctx := context.Background()

	_ = orch.CreatePod(ctx, "test", labeledPod("redis-0", "default", "redis"))
	_ = orch.CreatePod(ctx, "test", labeledPod("app-0", "default", "app"))
	if err := orch.ApplyService(ctx, "test", appService("redis", "default", "redis", 6379, 6379)); err != nil {
		t.Fatal(err)
	}

	if err := orch.DeletePod(ctx, "test", "default", "redis-0"); err != nil {
		t.Fatal(err)
	}

	if got := mustService(t, store, "default", "redis").ClusterIP; got != "" {
		t.Errorf("endpoint after deleting backing pod = %q, want empty", got)
	}
	if block := lastHostsBlock(t, rt, mustPod(t, store, "default", "app-0")); block != "" {
		t.Errorf("hosts block after deleting backing pod = %q, want empty", block)
	}
}

func TestDeleteServiceRemovesEntry(t *testing.T) {
	orch, rt, store := setupTest(t)
	ctx := context.Background()

	_ = orch.CreatePod(ctx, "test", labeledPod("redis-0", "default", "redis"))
	_ = orch.CreatePod(ctx, "test", labeledPod("app-0", "default", "app"))
	_ = orch.ApplyService(ctx, "test", appService("redis", "default", "redis", 6379, 6379))

	if err := orch.DeleteService(ctx, "test", "default", "redis"); err != nil {
		t.Fatal(err)
	}
	if block := lastHostsBlock(t, rt, mustPod(t, store, "default", "app-0")); block != "" {
		t.Errorf("hosts block after deleting service = %q, want empty", block)
	}
}

func TestServicePortRemapEmitsWarning(t *testing.T) {
	orch, _, store := setupTest(t)
	ctx := context.Background()

	if err := orch.ApplyService(ctx, "test", appService("web", "default", "web", 80, 8080)); err != nil {
		t.Fatal(err)
	}
	if err := orch.ApplyService(ctx, "test", appService("same", "default", "same", 6379, 6379)); err != nil {
		t.Fatal(err)
	}

	events, err := store.ListEvents(ctx, "test", "default", 50)
	if err != nil {
		t.Fatal(err)
	}
	warned := map[string]bool{}
	for _, e := range events {
		if e.Reason == "PortRemapUnsupported" {
			warned[e.Name] = true
			if e.Type != "Warning" || !strings.Contains(e.Message, "web:8080") {
				t.Errorf("warning event = %+v, want a Warning pointing clients to web:8080", e)
			}
		}
	}
	if !warned["web"] {
		t.Error("expected a PortRemapUnsupported warning for service web (80 -> 8080)")
	}
	if warned["same"] {
		t.Error("no warning expected when port == targetPort")
	}
}
