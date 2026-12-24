package orchestrator

import (
	"context"
	"slices"
	"strings"
	"testing"

	v1 "github.com/torresmo-dev/torresmo/api/v1"
	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/storage"
)

// labeledPod builds a pod labelled app=<app>.
func labeledPod(name, namespace, app string) *v1.Pod {
	return &v1.Pod{
		TypeMeta:   v1.TypeMeta{APIVersion: "torresmo.io/v1", Kind: "Pod"},
		ObjectMeta: v1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{"app": app}},
		Spec: v1.PodSpec{Containers: []v1.ContainerSpec{{
			Name: name, Image: "alpine:3.19", Ports: []v1.PortSpec{{ContainerPort: 6379, Protocol: "tcp"}},
		}}},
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

// lookup resolves name from inside a pod, as the runtime's DNS would.
func lookup(t *testing.T, rt *runtime.MockRuntime, store storage.Store, namespace, pod, name string) []string {
	t.Helper()
	return rt.Resolve(mustPod(t, store, namespace, pod).ContainerID, name)
}

func mustCreate(t *testing.T, orch *Orchestrator, pods ...*v1.Pod) {
	t.Helper()
	for _, p := range pods {
		if err := orch.CreatePod(context.Background(), "test", p); err != nil {
			t.Fatal(err)
		}
	}
}

func mustApply(t *testing.T, orch *Orchestrator, svc *v1.Service) {
	t.Helper()
	if err := orch.ApplyService(context.Background(), "test", svc); err != nil {
		t.Fatal(err)
	}
}

var qualifiedRedis = []string{"redis.default", "redis.default.svc", "redis.default.svc.torresmo.local"}

// The service is applied after its pod, so the pod is re-attached with the
// new names; it must keep the IP the service and forwards point at.
func TestServiceAppliedAfterPodResolvesToIt(t *testing.T) {
	orch, rt, store := setupTest(t)
	mustCreate(t, orch, labeledPod("redis-0", "default", "redis"), labeledPod("app-0", "default", "app"))
	before := mustPod(t, store, "default", "redis-0").PodIP
	mustApply(t, orch, appService("redis", "default", "redis", 6379, 6379))

	redis := mustPod(t, store, "default", "redis-0")
	if redis.PodIP != before {
		t.Fatalf("pod IP changed from %s to %s when its names were updated", before, redis.PodIP)
	}
	info, _ := rt.InspectContainer(context.Background(), redis.ContainerID)
	if got := info.NetworkSettings.Networks["torresmo-test"].IPAddress; got != before {
		t.Errorf("container IP on the environment network = %s, want %s", got, before)
	}
	if got := mustService(t, store, "default", "redis").ClusterIP; got != redis.PodIP {
		t.Errorf("service endpoint = %q, want backing pod IP %q", got, redis.PodIP)
	}
	for _, name := range qualifiedRedis {
		if got := lookup(t, rt, store, "default", "app-0", name); !slices.Equal(got, []string{redis.PodIP}) {
			t.Errorf("%s from app-0 = %v, want [%s]", name, got, redis.PodIP)
		}
	}
	if got := lookup(t, rt, store, "default", "app-0", "redis"); len(got) != 1 {
		t.Errorf("short name redis from the same namespace = %v, want one address", got)
	}
}

func TestPodCreatedAfterServiceGetsItsNames(t *testing.T) {
	orch, rt, store := setupTest(t)
	mustApply(t, orch, appService("redis", "default", "redis", 6379, 6379))
	mustCreate(t, orch, labeledPod("redis-0", "default", "redis"), labeledPod("app-0", "default", "app"))

	redis := mustPod(t, store, "default", "redis-0")
	if got := mustService(t, store, "default", "redis").ClusterIP; got != redis.PodIP {
		t.Errorf("endpoint after pod creation = %q, want %q", got, redis.PodIP)
	}
	if got := lookup(t, rt, store, "default", "app-0", "redis.default"); !slices.Equal(got, []string{redis.PodIP}) {
		t.Errorf("redis.default = %v, want [%s]", got, redis.PodIP)
	}
}

func TestServiceWithoutBackingPodHasNoEndpoint(t *testing.T) {
	orch, rt, store := setupTest(t)
	mustCreate(t, orch, labeledPod("app-0", "default", "app"))
	for _, name := range []string{"a", "b"} {
		mustApply(t, orch, appService(name, "default", "nothing-"+name, 80, 80))
	}
	for _, name := range []string{"a", "b"} {
		if got := mustService(t, store, "default", name).ClusterIP; got != "" {
			t.Errorf("service %q endpoint = %q, want empty", name, got)
		}
		if got := lookup(t, rt, store, "default", "app-0", name+".default"); got != nil {
			t.Errorf("%s.default resolves to %v with no backing pod", name, got)
		}
	}
}

func TestShortServiceNameOnlyInSameNamespace(t *testing.T) {
	orch, rt, store := setupTest(t)
	mustCreate(t, orch, labeledPod("redis-0", "default", "redis"), labeledPod("worker-0", "jobs", "worker"))
	mustApply(t, orch, appService("redis", "default", "redis", 6379, 6379))

	redisIP := mustPod(t, store, "default", "redis-0").PodIP
	for _, name := range qualifiedRedis {
		if got := lookup(t, rt, store, "jobs", "worker-0", name); !slices.Equal(got, []string{redisIP}) {
			t.Errorf("%s from another namespace = %v, want [%s]", name, got, redisIP)
		}
	}
	if got := lookup(t, rt, store, "jobs", "worker-0", "redis"); got != nil {
		t.Errorf("short name resolved from another namespace: %v", got)
	}
}

func TestServiceSelectsOnlyPodsInItsNamespace(t *testing.T) {
	orch, rt, store := setupTest(t)
	mustCreate(t, orch, labeledPod("redis-0", "other", "redis"), labeledPod("app-0", "default", "app"))
	mustApply(t, orch, appService("redis", "default", "redis", 6379, 6379))

	if got := mustService(t, store, "default", "redis").ClusterIP; got != "" {
		t.Errorf("endpoint = %q, want empty: the only matching pod is in another namespace", got)
	}
	if got := lookup(t, rt, store, "default", "app-0", "redis.default"); got != nil {
		t.Errorf("redis.default resolves to a pod of another namespace: %v", got)
	}
}

func TestReplicasShareTheServiceName(t *testing.T) {
	orch, rt, store := setupTest(t)
	ctx := context.Background()
	mustApply(t, orch, appService("web", "default", "web", 80, 80))
	dep := &v1.Deployment{
		TypeMeta:   v1.TypeMeta{APIVersion: "torresmo.io/v1", Kind: "Deployment"},
		ObjectMeta: v1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: v1.DeploymentSpec{
			Replicas: 3,
			Template: v1.PodTemplate{
				ObjectMeta: v1.ObjectMeta{Labels: map[string]string{"app": "web"}},
				// Same port on every replica: each pod has its own IP.
				Spec: v1.PodSpec{Containers: []v1.ContainerSpec{{Name: "web", Image: "alpine:3.19", Ports: []v1.PortSpec{{ContainerPort: 80}}}}},
			},
		},
	}
	if err := orch.ApplyDeployment(ctx, "test", dep); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, orch, labeledPod("client", "default", "client"))
	if got := lookup(t, rt, store, "default", "client", "web.default"); len(got) != 3 {
		t.Errorf("web.default = %v, want the 3 replicas", got)
	}
}

func TestPodsResolveByName(t *testing.T) {
	orch, rt, store := setupTest(t)
	mustCreate(t, orch, labeledPod("db-0", "default", "db"), labeledPod("a", "default", "x"), labeledPod("b", "jobs", "x"))
	dbIP := mustPod(t, store, "default", "db-0").PodIP
	if got := lookup(t, rt, store, "jobs", "b", "db-0.default"); !slices.Equal(got, []string{dbIP}) {
		t.Errorf("db-0.default from another namespace = %v, want [%s]", got, dbIP)
	}
	if got := lookup(t, rt, store, "default", "a", "db-0"); len(got) != 1 {
		t.Errorf("db-0 from the same namespace = %v", got)
	}
	if got := lookup(t, rt, store, "jobs", "b", "db-0"); got != nil {
		t.Errorf("db-0 resolved from another namespace: %v", got)
	}
}

func TestDeletingBackingPodClearsEndpoint(t *testing.T) {
	orch, rt, store := setupTest(t)
	mustCreate(t, orch, labeledPod("redis-0", "default", "redis"), labeledPod("app-0", "default", "app"))
	mustApply(t, orch, appService("redis", "default", "redis", 6379, 6379))

	if err := orch.DeletePod(context.Background(), "test", "default", "redis-0"); err != nil {
		t.Fatal(err)
	}
	if got := mustService(t, store, "default", "redis").ClusterIP; got != "" {
		t.Errorf("endpoint after deleting backing pod = %q, want empty", got)
	}
	if got := lookup(t, rt, store, "default", "app-0", "redis.default"); got != nil {
		t.Errorf("redis.default after deleting its pod = %v", got)
	}
}

func TestDeleteServiceRemovesItsNames(t *testing.T) {
	orch, rt, store := setupTest(t)
	mustCreate(t, orch, labeledPod("redis-0", "default", "redis"), labeledPod("app-0", "default", "app"))
	mustApply(t, orch, appService("redis", "default", "redis", 6379, 6379))

	if err := orch.DeleteService(context.Background(), "test", "default", "redis"); err != nil {
		t.Fatal(err)
	}
	for _, name := range append([]string{"redis"}, qualifiedRedis...) {
		if got := lookup(t, rt, store, "default", "app-0", name); got != nil {
			t.Errorf("%s after deleting the service = %v", name, got)
		}
	}
	if got := lookup(t, rt, store, "default", "app-0", "redis-0.default"); len(got) != 1 {
		t.Errorf("the pod's own name must survive: %v", got)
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
