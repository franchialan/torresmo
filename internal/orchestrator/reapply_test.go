package orchestrator

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	v1 "github.com/torresmo-dev/torresmo/api/v1"
)

func webDeployment(replicas int, image string, env ...v1.EnvVar) *v1.Deployment {
	return &v1.Deployment{
		TypeMeta:   v1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: v1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: v1.DeploymentSpec{
			Replicas: replicas,
			Template: v1.PodTemplate{
				ObjectMeta: v1.ObjectMeta{Labels: map[string]string{"app": "web"}},
				Spec:       v1.PodSpec{Containers: []v1.ContainerSpec{{Name: "web", Image: image, Env: env}}},
			},
		},
	}
}

func depPods(t *testing.T, orch *Orchestrator) map[string]string {
	t.Helper()
	pods, err := orch.ListPods(context.Background(), "test", "default")
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{} // name -> container ID
	for _, p := range pods {
		m[p.Name] = p.ContainerID
	}
	return m
}

func TestReapplyingADeploymentWithAChangedTemplateReplacesItsPods(t *testing.T) {
	orch, rt, store := setupTest(t)
	ctx := context.Background()
	if err := orch.ApplyDeployment(ctx, "test", webDeployment(2, "alpine:3.19")); err != nil {
		t.Fatal(err)
	}
	first := depPods(t, orch)

	// Unchanged: same pods.
	if err := orch.ApplyDeployment(ctx, "test", webDeployment(2, "alpine:3.19")); err != nil {
		t.Fatal(err)
	}
	if got := depPods(t, orch); len(got) != 2 || !samePods(got, first) {
		t.Errorf("re-applying an unchanged deployment replaced its pods: %v -> %v", first, got)
	}

	// New env: every pod is replaced and runs the new spec.
	if err := orch.ApplyDeployment(ctx, "test", webDeployment(2, "alpine:3.19", v1.EnvVar{Name: "MODE", Value: "new"})); err != nil {
		t.Fatal(err)
	}
	second := depPods(t, orch)
	if len(second) != 2 {
		t.Fatalf("pods after the change = %v, want 2", second)
	}
	for name, id := range second {
		if _, old := first[name]; old {
			t.Errorf("pod %s survived a template change", name)
		}
		if env := rt.ContainerConfigOf(id).Env; !slices.Contains(env, "MODE=new") {
			t.Errorf("pod %s env = %v, want MODE=new", name, env)
		}
	}
	for _, id := range first {
		if rt.ContainerConfigOf(id) != nil {
			t.Errorf("old container %s was not removed", id)
		}
	}
	if countEvents(t, store, "Updated") < 2 {
		t.Error("no Updated events")
	}
}

func TestScalingADeploymentKeepsItsPods(t *testing.T) {
	orch, _, _ := setupTest(t)
	ctx := context.Background()
	_ = orch.ApplyDeployment(ctx, "test", webDeployment(1, "alpine:3.19"))
	first := depPods(t, orch)
	if err := orch.ApplyDeployment(ctx, "test", webDeployment(3, "alpine:3.19")); err != nil {
		t.Fatal(err)
	}
	got := depPods(t, orch)
	for name, id := range first {
		if got[name] != id {
			t.Errorf("scaling up replaced pod %s", name)
		}
	}
	if len(got) != 3 {
		t.Errorf("pods = %d, want 3", len(got))
	}
}

const podManifest = `apiVersion: v1
kind: Pod
metadata: {name: tool, namespace: default, labels: {app: tool}}
spec: {containers: [{name: c, image: IMAGE, command: [sleep, "3600"]}]}`

func applyPodManifest(t *testing.T, orch *Orchestrator, image string) {
	t.Helper()
	data := []byte(strings.ReplaceAll(podManifest, "IMAGE", image))
	if err := orch.ApplyManifest(context.Background(), "test", data); err != nil {
		t.Fatalf("apply: %v", err)
	}
}

func TestReapplyingAPodIsIdempotentAndAChangeRecreatesIt(t *testing.T) {
	orch, rt, store := setupTest(t)
	ctx := context.Background()
	applyPodManifest(t, orch, "alpine:3.19")
	first := mustPod(t, store, "default", "tool").ContainerID

	applyPodManifest(t, orch, "alpine:3.19") // used to fail: container name in use
	if got := mustPod(t, store, "default", "tool").ContainerID; got != first {
		t.Errorf("an unchanged pod was recreated (%s -> %s)", first, got)
	}

	applyPodManifest(t, orch, "redis:7.2-alpine")
	rec := mustPod(t, store, "default", "tool")
	if rec.ContainerID == first || rec.Image != "redis:7.2-alpine" {
		t.Errorf("changed pod: container %s image %s", rec.ContainerID, rec.Image)
	}
	if rt.ContainerConfigOf(first) != nil {
		t.Error("the old container was not removed")
	}
	if countEvents(t, store, "Replaced") != 1 {
		t.Error("the replacement was not recorded as an event")
	}

	// A pod whose container is gone is recreated.
	_ = rt.RemoveContainer(ctx, rec.ContainerID, true)
	applyPodManifest(t, orch, "redis:7.2-alpine")
	if got := mustPod(t, store, "default", "tool").ContainerID; rt.ContainerConfigOf(got) == nil {
		t.Error("re-applying did not recreate a pod whose container vanished")
	}
}

func TestDeletingMissingDeploymentsAndServicesIsErrNotFound(t *testing.T) {
	orch, _, _ := setupTest(t)
	ctx := context.Background()
	if err := orch.DeleteDeployment(ctx, "test", "default", "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("DeleteDeployment = %v, want ErrNotFound", err)
	}
	if err := orch.DeleteService(ctx, "test", "default", "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("DeleteService = %v, want ErrNotFound", err)
	}
}

func TestDeleteDeploymentKeepsTheRecordWhenAPodCannotBeRemoved(t *testing.T) {
	orch, rt, store := setupTest(t)
	ctx := context.Background()
	_ = orch.ApplyDeployment(ctx, "test", webDeployment(2, "alpine:3.19"))
	rt.OnRemoveContainer(func(string) error { return errors.New("device or resource busy") })

	if err := orch.DeleteDeployment(ctx, "test", "default", "web"); err == nil {
		t.Fatal("want the pod removal failure")
	}
	if _, err := store.GetDeployment(ctx, "test", "default", "web"); err != nil {
		t.Error("the deployment record must be kept so the deletion can be retried")
	}

	rt.OnRemoveContainer(nil)
	if err := orch.DeleteDeployment(ctx, "test", "default", "web"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if pods := depPods(t, orch); len(pods) != 0 {
		t.Errorf("pods left: %v", pods)
	}
}

func samePods(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
