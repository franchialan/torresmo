package orchestrator

import (
	"context"
	"strings"
	"testing"
	"time"

	v1 "github.com/torresmo-dev/torresmo/api/v1"
	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/storage"
)

func TestParseNodeContainers(t *testing.T) {
	out := "web\trunning\tUp 3 minutes\n" +
		"job-ok\texited\tExited (0) 5 seconds ago\n" +
		"job-bad\texited\tExited (2) 7 seconds ago\n" +
		"\n" +
		"new\tcreated\tCreated\n"
	got := parseNodeContainers(out)

	want := map[string]observedState{
		"web":     {state: "running"},
		"job-ok":  {state: "exited", exitCode: 0},
		"job-bad": {state: "exited", exitCode: 2},
		"new":     {state: "created"},
	}
	if len(got) != len(want) {
		t.Fatalf("parsed %d containers, want %d: %+v", len(got), len(want), got)
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%s = %+v, want %+v", name, got[name], w)
		}
	}
}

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

// dindFixture stores a DinD pod record backed by a mock node container.
func dindFixture(t *testing.T) (*Orchestrator, *runtime.MockRuntime, storage.Store, string) {
	t.Helper()
	orch, rt, store := setupTest(t)
	nodeID, err := rt.CreateContainer(context.Background(), &runtime.ContainerConfig{Name: "test-worker-2"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	for _, name := range []string{"web", "job"} {
		if err := store.SavePod(context.Background(), &storage.PodRecord{
			Name: name, ClusterName: "test", Namespace: "default", ContainerID: "inner-" + name,
			Phase: "Running", Node: "test-worker-2", Labels: `{"torresmo.dev/dind":"true","torresmo.dev/dind-node":"` + nodeID + `"}`,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return orch, rt, store, nodeID
}

func nodePS(nodeID, output string, exitCode int) func(string, []string) *runtime.ExecResult {
	return func(id string, cmd []string) *runtime.ExecResult {
		if id == nodeID && len(cmd) > 1 && cmd[0] == "docker" && cmd[1] == "ps" {
			return &runtime.ExecResult{ExitCode: exitCode, Output: output}
		}
		return nil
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

func TestDinDPodThatExitedWithErrorIsFailed(t *testing.T) {
	orch, rt, store, nodeID := dindFixture(t)
	rt.OnExec(nodePS(nodeID, "web\trunning\tUp 1 minute\njob\texited\tExited (2) 3 seconds ago\n", 0))

	got := phases(t, orch)
	if got["job"] != "Failed" || got["web"] != "Running" {
		t.Fatalf("phases = %v, want job=Failed web=Running", got)
	}
	if p, _ := store.GetPod(context.Background(), "test", "default", "job"); p.Phase != "Failed" {
		t.Errorf("stored phase = %q, want the observed phase to be persisted", p.Phase)
	}

	_ = phases(t, orch) // a second read must not announce the transition again
	if n := countEvents(t, store, "ContainerExited"); n != 1 {
		t.Errorf("ContainerExited events = %d, want exactly 1", n)
	}
}

func TestDinDPodThatExitedCleanlySucceeded(t *testing.T) {
	orch, rt, _, nodeID := dindFixture(t)
	rt.OnExec(nodePS(nodeID, "web\trunning\tUp\njob\texited\tExited (0) 1 second ago\n", 0))

	if got := phases(t, orch)["job"]; got != "Succeeded" {
		t.Errorf("job = %q, want Succeeded", got)
	}
}

func TestDinDPodWhoseContainerVanishedIsFailed(t *testing.T) {
	orch, rt, store, nodeID := dindFixture(t)
	rt.OnExec(nodePS(nodeID, "web\trunning\tUp\n", 0))

	if got := phases(t, orch)["job"]; got != "Failed" {
		t.Errorf("job = %q, want Failed when its container no longer exists", got)
	}
	if n := countEvents(t, store, "ContainerMissing"); n != 1 {
		t.Errorf("ContainerMissing events = %d, want 1", n)
	}
}

func TestUnreachableNodeKeepsStoredPhase(t *testing.T) {
	orch, rt, store, nodeID := dindFixture(t)
	rt.OnExec(nodePS(nodeID, "Cannot connect to the Docker daemon", 1))

	got := phases(t, orch)
	if got["web"] != "Running" || got["job"] != "Running" {
		t.Errorf("phases = %v, want stored phases kept when the node cannot be queried", got)
	}
	if n := countEvents(t, store, "ContainerMissing"); n != 0 {
		t.Errorf("must not report containers missing when the node is unreachable (got %d events)", n)
	}
}

func TestNodeIsQueriedOncePerRefresh(t *testing.T) {
	orch, rt, _, nodeID := dindFixture(t)
	rt.OnExec(nodePS(nodeID, "web\trunning\tUp\njob\trunning\tUp\n", 0))

	_ = phases(t, orch)
	n := 0
	for _, c := range rt.ExecCalls(nodeID) {
		if len(c) > 1 && c[1] == "ps" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("docker ps calls on the node = %d, want 1 for 2 pods", n)
	}
}

func TestDirectPodExitCodeDrivesPhase(t *testing.T) {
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

func TestPodArgsArePassedInDinDNode(t *testing.T) {
	orch, rt, store := setupTest(t)
	ctx := context.Background()

	nodeID, _ := rt.CreateContainer(ctx, &runtime.ContainerConfig{Name: "test-worker-1"})
	node, _ := store.GetNode(ctx, "test", "test-worker-1")
	node.ContainerID = nodeID
	if err := store.SaveNode(ctx, node); err != nil {
		t.Fatal(err)
	}

	pod := &v1.Pod{
		TypeMeta:   v1.TypeMeta{APIVersion: "torresmo.io/v1", Kind: "Pod"},
		ObjectMeta: v1.ObjectMeta{Name: "args", Namespace: "default"},
		Spec: v1.PodSpec{Containers: []v1.ContainerSpec{{
			Name: "c", Image: "alpine:3.19", Command: []string{"sh", "-c"}, Args: []string{"echo hi"},
		}}},
	}
	if err := orch.CreatePod(ctx, "test", pod); err != nil {
		t.Fatal(err)
	}

	for _, c := range rt.ExecCalls(nodeID) {
		if len(c) > 2 && c[0] == "docker" && c[1] == "run" {
			if got := strings.Join(c[len(c)-3:], " "); got != "sh -c echo hi" {
				t.Errorf("docker run tail = %q, want %q", got, "sh -c echo hi")
			}
			return
		}
	}
	t.Fatal("no docker run was issued inside the node")
}
