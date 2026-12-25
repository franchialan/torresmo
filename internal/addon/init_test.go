package addon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/torresmo-dev/torresmo/api/v1"
	"github.com/torresmo-dev/torresmo/internal/orchestrator"
	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/storage"
	"github.com/torresmo-dev/torresmo/internal/storage/sqlite"
)

// initEnv installs a fake addon "cache" (pod cache-0 behind service cache).
func initEnv(t *testing.T) (*orchestrator.Orchestrator, *runtime.MockRuntime, string) {
	t.Helper()
	rt := runtime.NewMockRuntime()
	store, err := sqlite.New(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Now().Unix()
	_ = store.SaveCluster(context.Background(), &storage.ClusterRecord{Name: "test", Runtime: "mock", Profile: "standard", Phase: "Running", PodCIDR: "10.244.0.0/16", CreatedAt: now, UpdatedAt: now})
	orch := orchestrator.New(rt, store)
	reg := NewRegistry(orch, store)
	reg.Register(newFakeAddon("cache", orch, store))
	if err := reg.Install(context.Background(), "cache", InstallOptions{ClusterName: "test", Namespace: "default"}); err != nil {
		t.Fatal(err)
	}
	pod, err := orch.GetPod(context.Background(), "test", "default", "cache-0")
	if err != nil {
		t.Fatal(err)
	}
	return orch, rt, pod.ContainerID
}

func TestRunInitRunsTheStepsInThePodInOrder(t *testing.T) {
	orch, rt, id := initEnv(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "init.sql"), []byte("CREATE ROLE app;"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	steps := []v1.InitStep{{Run: "echo one"}, {Run: "psql -U app", Stdin: "init.sql"}}
	if err := RunInit(context.Background(), orch, "test", "default", "cache", steps, dir, &out); err != nil {
		t.Fatal(err)
	}

	calls := rt.ExecCalls(id)
	if len(calls) != 2 || !slices.Equal(calls[0], []string{"sh", "-c", "echo one"}) || !slices.Equal(calls[1], []string{"sh", "-c", "psql -U app"}) {
		t.Errorf("exec calls = %q", calls)
	}
	if stdins := rt.ExecStdins(id); len(stdins) != 2 || stdins[0] != "" || stdins[1] != "CREATE ROLE app;" {
		t.Errorf("stdins = %q, want the file content for the second step only", stdins)
	}
	if !strings.Contains(out.String(), "init 2/2: psql -U app < init.sql") {
		t.Errorf("progress = %q", out.String())
	}
}

func TestRunInitStopsAtTheFirstFailureWithItsOutput(t *testing.T) {
	orch, rt, id := initEnv(t)
	rt.OnExec(func(_ string, cmd []string) *runtime.ExecResult {
		if cmd[2] == "bad" {
			return &runtime.ExecResult{ExitCode: 3, Output: "ERROR: role \"app\" already exists"}
		}
		return nil
	})
	steps := []v1.InitStep{{Run: "ok"}, {Run: "bad"}, {Run: "never"}}
	err := RunInit(context.Background(), orch, "test", "default", "cache", steps, t.TempDir(), &strings.Builder{})
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{"init step 2", `"cache"`, "exited with code 3", `role "app" already exists`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	if n := len(rt.ExecCalls(id)); n != 2 {
		t.Errorf("%d steps ran, want 2 (the run stops at the failure)", n)
	}
}

func TestRunInitErrors(t *testing.T) {
	orch, rt, id := initEnv(t)
	ctx := context.Background()
	if err := RunInit(ctx, orch, "test", "default", "cache", []v1.InitStep{{Run: "psql", Stdin: "missing.sql"}}, t.TempDir(), &strings.Builder{}); err == nil || !strings.Contains(err.Error(), "reading stdin") {
		t.Errorf("missing stdin file: %v", err)
	}
	if err := RunInit(ctx, orch, "test", "default", "cache", []v1.InitStep{{Run: "  "}}, t.TempDir(), &strings.Builder{}); err == nil {
		t.Error("an empty run command must be rejected")
	}
	if len(rt.ExecCalls(id)) != 0 {
		t.Error("nothing should run when a step is invalid")
	}
	if err := RunInit(ctx, orch, "test", "default", "nope", []v1.InitStep{{Run: "true"}}, "", &strings.Builder{}); err == nil {
		t.Error("an addon without a service must be reported")
	}
	if err := RunInit(ctx, orch, "test", "default", "nope", nil, "", &strings.Builder{}); err != nil {
		t.Errorf("no steps: %v", err)
	}
}
