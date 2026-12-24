package snapshot

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/torresmo-dev/torresmo/api/v1"
	"github.com/torresmo-dev/torresmo/internal/addon"
	"github.com/torresmo-dev/torresmo/internal/addon/builtin"
	"github.com/torresmo-dev/torresmo/internal/cluster"
	"github.com/torresmo-dev/torresmo/internal/orchestrator"
	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/storage"
	"github.com/torresmo-dev/torresmo/internal/storage/sqlite"
)

type env struct {
	ctx      context.Context
	store    storage.Store
	orch     *orchestrator.Orchestrator
	addons   *addon.Registry
	clusters *cluster.Manager
	snaps    *Manager
}

func newEnv(t *testing.T) *env {
	t.Helper()
	store, err := sqlite.New(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	rt := runtime.NewMockRuntime()
	orch := orchestrator.New(rt, store)
	reg := addon.NewRegistry(orch, store)
	builtin.RegisterAll(reg, orch, store)
	snaps := &Manager{store: store, dir: t.TempDir()}
	return &env{context.Background(), store, orch, reg, cluster.NewManager(rt, store), snaps}
}

func (e *env) restorer() *Restorer {
	return &Restorer{Store: e.store, Orch: e.orch, Addons: e.addons, Clusters: e.clusters}
}

// populate builds a cluster with an addon, a deployment, a service and a standalone pod.
func (e *env) populate(t *testing.T, name string) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(e.clusters.CreateCluster(e.ctx, name, "standard", ""))
	must(e.addons.Install(e.ctx, "redis", addon.InstallOptions{ClusterName: name, Namespace: "cache", Config: map[string]string{"maxmemory": "64mb"}}))
	must(e.orch.ApplyDeployment(e.ctx, name, &v1.Deployment{
		TypeMeta:   v1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: v1.ObjectMeta{Name: "api", Namespace: "default"},
		Spec: v1.DeploymentSpec{Replicas: 2, Template: v1.PodTemplate{
			ObjectMeta: v1.ObjectMeta{Labels: map[string]string{"app": "api"}},
			Spec:       v1.PodSpec{Containers: []v1.ContainerSpec{{Name: "api", Image: "nginx:alpine"}}},
		}},
	}))
	must(e.orch.ApplyService(e.ctx, name, &v1.Service{
		TypeMeta:   v1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: v1.ObjectMeta{Name: "api", Namespace: "default"},
		Spec:       v1.ServiceSpec{Ports: []v1.ServicePort{{Port: 80, TargetPort: 80}}, Selector: map[string]string{"app": "api"}},
	}))
	must(e.orch.CreatePod(e.ctx, name, &v1.Pod{
		TypeMeta:   v1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: v1.ObjectMeta{Name: "worker", Namespace: "jobs", Labels: map[string]string{"role": "worker"}},
		Spec:       v1.PodSpec{Containers: []v1.ContainerSpec{{Name: "w", Image: "alpine:3.19", Command: []string{"sleep", "3600"}, Env: []v1.EnvVar{{Name: "MODE", Value: "batch"}}}}},
	}))
}

func countPods(t *testing.T, e *env, cluster, ns string) int {
	t.Helper()
	pods, err := e.store.ListPods(e.ctx, cluster, ns)
	if err != nil {
		t.Fatal(err)
	}
	return len(pods)
}

func TestRestoreRecreatesWhatWasRemoved(t *testing.T) {
	e := newEnv(t)
	e.populate(t, "dev")
	if err := e.snaps.Create(e.ctx, "good", "dev"); err != nil {
		t.Fatal(err)
	}

	// Things go wrong after the snapshot.
	_ = e.addons.Uninstall(e.ctx, "redis", addon.UninstallOptions{ClusterName: "dev", Namespace: "cache"})
	_ = e.orch.DeleteDeployment(e.ctx, "dev", "default", "api")
	_ = e.orch.DeletePod(e.ctx, "dev", "jobs", "worker")

	snap, _ := e.snaps.Get("good")
	rep, err := e.restorer().Restore(e.ctx, snap, "")
	if err != nil || len(rep.Failed) > 0 {
		t.Fatalf("restore: %v %v", err, rep.Failed)
	}

	rec, err := e.store.GetAddon(e.ctx, "dev", "cache", "redis")
	if err != nil || rec.Config != `{"maxmemory":"64mb"}` {
		t.Errorf("addon = %+v %v, want redis back in cache with its config", rec, err)
	}
	if n := countPods(t, e, "dev", "default"); n != 2 {
		t.Errorf("deployment pods = %d, want 2", n)
	}
	worker, err := e.store.GetPod(e.ctx, "dev", "jobs", "worker")
	if err != nil || worker.Env != `[{"name":"MODE","value":"batch"}]` {
		t.Errorf("standalone pod = %+v %v, want it recreated with its env", worker, err)
	}
	if _, err := e.store.GetService(e.ctx, "dev", "default", "api"); err != nil {
		t.Error("the service must still be there")
	}
}

func TestRestoreBringsADeploymentBackToItsReplicaCount(t *testing.T) {
	e := newEnv(t)
	e.populate(t, "dev")
	_ = e.snaps.Create(e.ctx, "good", "dev")

	pods, _ := e.store.ListPods(e.ctx, "dev", "default")
	for _, p := range pods {
		if strings.HasPrefix(p.Name, "api-") {
			_ = e.orch.DeletePod(e.ctx, "dev", "default", p.Name) // lose one replica
			break
		}
	}
	if n := countPods(t, e, "dev", "default"); n != 1 {
		t.Fatalf("setup: %d api pods, want 1", n)
	}

	snap, _ := e.snaps.Get("good")
	if rep, err := e.restorer().Restore(e.ctx, snap, ""); err != nil || len(rep.Failed) > 0 {
		t.Fatalf("restore: %v %+v", err, rep)
	}
	if n := countPods(t, e, "dev", "default"); n != 2 {
		t.Errorf("api pods = %d, want 2 (the stored ready count still said 2)", n)
	}
}

func TestRestoreIsAdditiveAndIdempotent(t *testing.T) {
	e := newEnv(t)
	e.populate(t, "dev")
	_ = e.snaps.Create(e.ctx, "good", "dev")
	_ = e.addons.Install(e.ctx, "nats", addon.InstallOptions{ClusterName: "dev", Namespace: "default"}) // added later

	snap, _ := e.snaps.Get("good")
	rep, err := e.restorer().Restore(e.ctx, snap, "")
	if err != nil || len(rep.Failed) > 0 {
		t.Fatalf("restore: %v %v", err, rep.Failed)
	}
	if len(rep.Restored) != 0 {
		t.Errorf("restored %v, want nothing: every resource already exists", rep.Restored)
	}
	if rep.Untouched != 1 {
		t.Errorf("untouched = %d, want 1 (nats was added after the snapshot)", rep.Untouched)
	}
	if _, err := e.store.GetAddon(e.ctx, "dev", "default", "nats"); err != nil {
		t.Error("resources created after the snapshot must be kept")
	}
	if n := countPods(t, e, "dev", "default"); n != 3 {
		t.Errorf("default pods = %d, want 3 (2 api + nats), no duplicates", n)
	}
}

func TestRestoreIntoANewCluster(t *testing.T) {
	e := newEnv(t)
	e.populate(t, "dev")
	_ = e.snaps.Create(e.ctx, "good", "dev")

	snap, _ := e.snaps.Get("good")
	rep, err := e.restorer().Restore(e.ctx, snap, "copy")
	if err != nil || len(rep.Failed) > 0 {
		t.Fatalf("restore: %v %v", err, rep.Failed)
	}
	if !rep.CreatedCluster {
		t.Error("the missing cluster should have been created")
	}
	c, err := e.clusters.GetCluster(e.ctx, "copy")
	if err != nil || c.Profile != "standard" {
		t.Fatalf("cluster = %+v %v, want the original's profile", c, err)
	}
	if n := countPods(t, e, "copy", ""); n != 4 {
		t.Errorf("pods in copy = %d, want 4 (redis, 2 api, worker)", n)
	}
	if n := countPods(t, e, "dev", ""); n != 4 {
		t.Errorf("pods in dev = %d, the original must be untouched", n)
	}
}
