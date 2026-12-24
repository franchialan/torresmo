package orchestrator

import (
	"context"
	"strings"
	"testing"

	"github.com/torresmo-dev/torresmo/internal/storage"
)

func TestPhaseFor(t *testing.T) {
	cases := []struct {
		obs   observedState
		phase string
		ok    bool
	}{
		{observedState{state: "running"}, "Running", true},
		{observedState{state: "restarting"}, "Running", true},
		{observedState{state: "created"}, "Pending", true},
		{observedState{state: "exited", exitCode: 0}, "Succeeded", true},
		{observedState{state: "exited", exitCode: 137}, "Failed", true},
		{observedState{state: "dead"}, "Failed", true},
		{observedState{missing: true}, "Failed", true},
		{observedState{state: "removing"}, "", false},
		{observedState{state: ""}, "", false},
	}
	for _, c := range cases {
		phase, ok := phaseFor(c.obs)
		if phase != c.phase || ok != c.ok {
			t.Errorf("phaseFor(%+v) = (%q, %v), want (%q, %v)", c.obs, phase, ok, c.phase, c.ok)
		}
	}
}

func phases(t *testing.T, orch *Orchestrator) map[string]string {
	t.Helper()
	pods, err := orch.ListPods(context.Background(), "test", "default")
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, p := range pods {
		m[p.Name] = p.Phase
	}
	return m
}

func countEvents(t *testing.T, store storage.Store, reason string) int {
	t.Helper()
	events, err := store.ListEvents(context.Background(), "test", "default", 100)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range events {
		if e.Reason == reason {
			n++
		}
	}
	return n
}

func TestExitCodeDrivesPhase(t *testing.T) {
	orch, rt, store := setupTest(t)
	ctx := context.Background()
	if err := orch.CreatePod(ctx, "test", testPod("task", "alpine:3.19")); err != nil {
		t.Fatal(err)
	}
	pod, _ := store.GetPod(ctx, "test", "default", "task")
	rt.SetExited(pod.ContainerID, 3)

	got, err := orch.GetPod(ctx, "test", "default", "task")
	if err != nil {
		t.Fatal(err)
	}
	if got.Phase != "Failed" {
		t.Errorf("phase = %q, want Failed for exit code 3", got.Phase)
	}
}

func TestPodArgsArePassedAfterCommand(t *testing.T) {
	orch, rt, store := setupTest(t)
	ctx := context.Background()

	pod := testPod("args", "alpine:3.19")
	pod.Spec.Containers[0].Command = []string{"sh", "-c"}
	pod.Spec.Containers[0].Args = []string{"echo hello; sleep 60"}
	if err := orch.CreatePod(ctx, "test", pod); err != nil {
		t.Fatal(err)
	}

	rec, _ := store.GetPod(ctx, "test", "default", "args")
	cfg := rt.ContainerConfigOf(rec.ContainerID)
	want := "sh -c echo hello; sleep 60"
	if got := strings.Join(cfg.Command, " "); got != want {
		t.Errorf("container argv = %q, want %q", got, want)
	}
	if len(pod.Spec.Containers[0].Command) != 2 {
		t.Error("building argv must not mutate the pod spec")
	}
}

func TestVanishedContainerIsFailed(t *testing.T) {
	orch, rt, store := setupTest(t)
	ctx := context.Background()
	if err := orch.CreatePod(ctx, "test", testPod("web", "alpine:3.19")); err != nil {
		t.Fatal(err)
	}
	pod, _ := store.GetPod(ctx, "test", "default", "web")
	_ = rt.RemoveContainer(ctx, pod.ContainerID, true) // e.g. removed with `docker rm`

	if got := phases(t, orch)["web"]; got != "Failed" {
		t.Errorf("phase = %q, want Failed once the container is gone", got)
	}
	if n := countEvents(t, store, "ContainerMissing"); n != 1 {
		t.Errorf("ContainerMissing events = %d, want 1", n)
	}
	_ = phases(t, orch)
	if n := countEvents(t, store, "ContainerMissing"); n != 1 {
		t.Errorf("a second refresh announced the transition again (%d events)", n)
	}
}

func TestRestartCountIsReported(t *testing.T) {
	orch, rt, store := setupTest(t)
	ctx := context.Background()
	if err := orch.CreatePod(ctx, "test", testPod("web", "alpine:3.19")); err != nil {
		t.Fatal(err)
	}
	pod, _ := store.GetPod(ctx, "test", "default", "web")
	rt.SetRestartCount(pod.ContainerID, 4)

	got, err := orch.GetPod(ctx, "test", "default", "web")
	if err != nil {
		t.Fatal(err)
	}
	if got.Restarts != 4 || got.Phase != "Running" {
		t.Errorf("restarts=%d phase=%q, want 4 and Running", got.Restarts, got.Phase)
	}
	if stored, _ := store.GetPod(ctx, "test", "default", "web"); stored.Restarts != 4 {
		t.Errorf("stored restarts = %d, want 4", stored.Restarts)
	}
}
