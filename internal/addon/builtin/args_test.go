package builtin

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/torresmo-dev/torresmo/internal/addon"
	"github.com/torresmo-dev/torresmo/internal/orchestrator"
	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/storage"
	"github.com/torresmo-dev/torresmo/internal/storage/sqlite"
)

func registry(t *testing.T) (*addon.Registry, *orchestrator.Orchestrator, *runtime.MockRuntime, storage.Store) {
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
	reg := addon.NewRegistry(orch, store)
	RegisterAll(reg, orch, store)
	return reg, orch, rt, store
}

func argv(t *testing.T, orch *orchestrator.Orchestrator, rt *runtime.MockRuntime, pod string) string {
	t.Helper()
	p, err := orch.GetPod(context.Background(), "test", "default", pod)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(rt.ContainerConfigOf(p.ContainerID).Command, " ")
}

func TestServerArgs(t *testing.T) {
	reg, orch, rt, store := registry(t)
	ctx := context.Background()
	opts := func(args ...string) addon.InstallOptions {
		return addon.InstallOptions{ClusterName: "test", Namespace: "default", Args: args}
	}

	if err := reg.Install(ctx, "postgres", opts("-c", "max_connections=300")); err != nil {
		t.Fatal(err)
	}
	if got := argv(t, orch, rt, "postgres-0"); got != "postgres -c max_connections=300" {
		t.Errorf("postgres argv = %q", got)
	}
	if rec, _ := store.GetAddon(ctx, "test", "default", "postgres"); rec == nil || rec.Args != `["-c","max_connections=300"]` {
		t.Errorf("recorded args = %+v (snapshots and share export need them)", rec)
	}

	if err := reg.Install(ctx, "redis", opts("--appendonly", "yes")); err != nil {
		t.Fatal(err)
	}
	if got := argv(t, orch, rt, "redis-0"); !strings.HasPrefix(got, "redis-server --maxmemory") || !strings.HasSuffix(got, "--appendonly yes") {
		t.Errorf("redis argv = %q", got)
	}

	err := reg.Install(ctx, "vault", opts("-log-level=debug"))
	if err == nil || !strings.Contains(err.Error(), `addon "vault" does not accept args`) {
		t.Errorf("vault with args: %v", err)
	}
	if _, err := store.GetAddon(ctx, "test", "default", "vault"); err == nil {
		t.Error("a refused install must not be recorded")
	}
}

func TestPostgresWithoutArgsKeepsTheImageCommand(t *testing.T) {
	reg, orch, rt, _ := registry(t)
	if err := reg.Install(context.Background(), "postgres", addon.InstallOptions{ClusterName: "test", Namespace: "default"}); err != nil {
		t.Fatal(err)
	}
	if got := argv(t, orch, rt, "postgres-0"); got != "postgres" {
		t.Errorf("argv = %q, want the image's default command", got)
	}
}
