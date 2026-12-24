package orchestrator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/torresmo-dev/torresmo/api/v1"
	"github.com/torresmo-dev/torresmo/internal/runtime"
)

func failingImage(rt *runtime.MockRuntime, image string) {
	rt.OnCreateContainer(func(c *runtime.ContainerConfig) error {
		if c.Image == image {
			return errors.New(`failed to pull image "` + image + `"`)
		}
		return nil
	})
}

func TestDeploymentWithFailingReplicasReturnsAnError(t *testing.T) {
	orch, rt, store := setupTest(t)
	failingImage(rt, "missing:latest")

	err := orch.ApplyDeployment(context.Background(), "test", &v1.Deployment{
		TypeMeta:   v1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: v1.ObjectMeta{Name: "api", Namespace: "default"},
		Spec: v1.DeploymentSpec{Replicas: 2, Template: v1.PodTemplate{
			ObjectMeta: v1.ObjectMeta{Labels: map[string]string{"app": "api"}},
			Spec:       v1.PodSpec{Containers: []v1.ContainerSpec{{Name: "api", Image: "missing:latest"}}},
		}},
	})
	if err == nil || !strings.Contains(err.Error(), "0/2 replicas created") || !strings.Contains(err.Error(), "failed to pull image") {
		t.Fatalf("err = %v, want the replica count and the cause (it used to succeed silently)", err)
	}
	dep, gerr := store.GetDeployment(context.Background(), "test", "default", "api")
	if gerr != nil || dep.Phase != "Progressing" {
		t.Errorf("deployment = %+v %v, want it recorded as Progressing so it can be fixed and re-applied", dep, gerr)
	}
}

func TestApplyDirectoryKeepsGoingAndReportsEveryFailure(t *testing.T) {
	orch, rt, store := setupTest(t)
	failingImage(rt, "missing:latest")

	dir := t.TempDir()
	write := func(name, body string) { _ = os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644) }
	write("1-deployment.yaml", `apiVersion: apps/v1
kind: Deployment
metadata: {name: api, namespace: default}
spec:
  replicas: 1
  template:
    metadata: {labels: {app: api}}
    spec: {containers: [{name: api, image: "missing:latest"}]}
`)
	write("2-service.yaml", `apiVersion: v1
kind: Service
metadata: {name: api, namespace: default}
spec:
  ports: [{port: 8080, targetPort: 8080}]
  selector: {app: api}
`)
	write("3-job.yaml", `apiVersion: batch/v1
kind: Job
metadata: {name: migrate}
`)

	err := orch.ApplyManifestFile(context.Background(), "test", dir)
	if err == nil {
		t.Fatal("expected the failures to be reported")
	}
	for _, want := range []string{"0/1 replicas created", `unsupported kind "Job"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	if _, err := store.GetService(context.Background(), "test", "default", "api"); err != nil {
		t.Error("the service after the failing deployment must still be applied")
	}
}

func TestDeletePodKeepsTheRecordWhenTheContainerCannotBeRemoved(t *testing.T) {
	orch, rt, store := setupTest(t)
	if err := orch.CreatePod(context.Background(), "test", testPod("web", "alpine:3.19")); err != nil {
		t.Fatal(err)
	}
	rt.OnRemoveContainer(func(string) error {
		return errors.New("Error response from daemon: device or resource busy")
	})

	err := orch.DeletePod(context.Background(), "test", "default", "web")
	if err == nil || !strings.Contains(err.Error(), "device or resource busy") {
		t.Fatalf("err = %v, want the removal failure", err)
	}
	if _, err := store.GetPod(context.Background(), "test", "default", "web"); err != nil {
		t.Error("the pod record must be kept while its container still exists")
	}
}

func TestDeletePodTreatsAnAlreadyRemovedContainerAsRemoved(t *testing.T) {
	orch, rt, store := setupTest(t)
	if err := orch.CreatePod(context.Background(), "test", testPod("web", "alpine:3.19")); err != nil {
		t.Fatal(err)
	}
	rt.OnRemoveContainer(func(id string) error {
		return errors.New("Error response from daemon: No such container: " + id)
	})

	if err := orch.DeletePod(context.Background(), "test", "default", "web"); err != nil {
		t.Fatalf("err = %v, want nil for a container that is already gone", err)
	}
	if _, err := store.GetPod(context.Background(), "test", "default", "web"); err == nil {
		t.Error("the pod record must be deleted")
	}
}

func TestDeleteMissingPodIsErrNotFound(t *testing.T) {
	orch, _, _ := setupTest(t)
	err := orch.DeletePod(context.Background(), "test", "default", "nope")
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}
