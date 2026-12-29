package pipeline

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/torresmo-dev/torresmo/internal/runtime"
)

func TestTarDirArchivesContentsRelativeToDir(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "pkg", "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "pkg", "sub", "a.go"), []byte("package sub"), 0o644)
	_ = os.Symlink("go.mod", filepath.Join(dir, "link"))

	var buf bytes.Buffer
	if err := tarDir(dir, &buf); err != nil {
		t.Fatal(err)
	}

	got := map[string]string{}
	tr := tar.NewReader(&buf)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		got[hdr.Name] = string(body) + hdr.Linkname
	}
	var names []string
	for n := range got {
		names = append(names, n)
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "go.mod,link,pkg,pkg/sub,pkg/sub/a.go" {
		t.Errorf("entries = %v, want paths relative to the directory, without a leading host path", names)
	}
	if got["pkg/sub/a.go"] != "package sub" || got["link"] != "go.mod" {
		t.Errorf("contents = %v", got)
	}
}

func runOne(t *testing.T, src string, rt *runtime.MockRuntime, workdir string) []RunResult {
	t.Helper()
	tf, err := Parse("Torresmofile", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	r := NewRunner(rt, tf, workdir)
	results, _ := r.Run(context.Background(), RunOptions{})
	return results
}

func TestTargetContainerUsesTheDeclaredWorkdir(t *testing.T) {
	rt := runtime.NewMockRuntime()
	var workingDir string
	rt.OnCreateContainer(func(c *runtime.ContainerConfig) error {
		workingDir = c.WorkingDir
		return nil
	})
	runOne(t, `
version = "0.1"
base "go" {
  image   = "alpine:3.19"
  workdir = "/app"
}
target "test" {
  from = "go"
  run "true" {}
}`, rt, t.TempDir())
	if workingDir != "/app" {
		t.Errorf("container working dir = %q, want /app (commands used to run in the image default)", workingDir)
	}
}

func TestDirectoryCopyStreamsAHostArchive(t *testing.T) {
	project := t.TempDir()
	_ = os.MkdirAll(filepath.Join(project, "config"), 0o755)
	_ = os.WriteFile(filepath.Join(project, "config", "app.yaml"), []byte("x: 1"), 0o644)

	rt := runtime.NewMockRuntime()
	var stdinSeen int
	rt.OnExec(func(_ string, cmd []string) *runtime.ExecResult {
		if len(cmd) > 2 && strings.Contains(cmd[2], "tar -xf -") {
			stdinSeen++
			if cmd[len(cmd)-1] != "/etc/app" {
				t.Errorf("extract destination = %v", cmd)
			}
		}
		if len(cmd) > 2 && strings.Contains(cmd[2], "tar -cf") {
			t.Errorf("tar must not run inside the container on a host path: %v", cmd)
		}
		return nil
	})
	results := runOne(t, `
version = "0.1"
target "t" {
  from_image = "alpine:3.19"
  copy {
    src  = "config"
    dest = "/etc/app"
  }
  run "true" {}
}`, rt, project)
	if stdinSeen != 1 {
		t.Errorf("tar extractions = %d, want 1", stdinSeen)
	}
	if len(results) != 1 || results[0].Status != "success" {
		t.Errorf("results = %+v", results)
	}
}

func TestFailedCopyFailsTheTarget(t *testing.T) {
	project := t.TempDir()
	_ = os.WriteFile(filepath.Join(project, "file.txt"), []byte("x"), 0o644)

	rt := runtime.NewMockRuntime()
	rt.OnExec(func(_ string, cmd []string) *runtime.ExecResult {
		if len(cmd) > 2 && strings.Contains(cmd[2], "cat >") {
			return &runtime.ExecResult{ExitCode: 1, Output: "Read-only file system"}
		}
		return nil
	})
	results := runOne(t, `
version = "0.1"
target "t" {
  from_image = "alpine:3.19"
  copy {
    src  = "file.txt"
    dest = "/ro/file.txt"
  }
  run "true" {}
}`, rt, project)
	if len(results) != 1 || results[0].Status != "failed" || !strings.Contains(results[0].Error.Error(), "Read-only file system") {
		t.Fatalf("results = %+v, want the target to fail with the copy error (it used to succeed)", results)
	}
}

type fakeCluster struct {
	calls [][]string
	err   error
}

func (f *fakeCluster) Prepare(_ context.Context, addons []string) (*ClusterEnv, error) {
	f.calls = append(f.calls, addons)
	if f.err != nil {
		return nil, f.err
	}
	return &ClusterEnv{Network: "torresmo-dev", Hosts: []string{"redis.default:10.244.0.3", "redis:10.244.0.3"}}, nil
}

const clusterPipeline = `
version = "0.1"
target "unit" {
  from_image = "alpine:3.19"
  run "true" {}
}
target "integration" {
  from_image    = "alpine:3.19"
  needs_cluster = true
  addons        = ["redis"]
  run "true" {}
}`

func runWithCluster(t *testing.T, provider ClusterProvider, rt *runtime.MockRuntime) map[string]RunResult {
	t.Helper()
	tf, err := Parse("Torresmofile", []byte(clusterPipeline))
	if err != nil {
		t.Fatal(err)
	}
	opts := RunOptions{}
	if provider != nil {
		opts.Cluster = provider
	}
	results, _ := NewRunner(rt, tf, t.TempDir()).Run(context.Background(), opts)
	m := map[string]RunResult{}
	for _, r := range results {
		m[r.Target] = r
	}
	return m
}

func TestClusterTargetJoinsTheClusterNetwork(t *testing.T) {
	rt := runtime.NewMockRuntime()
	configs := map[string]*runtime.ContainerConfig{}
	rt.OnCreateContainer(func(c *runtime.ContainerConfig) error {
		configs[c.Labels["torresmo.dev/target"]] = c
		return nil
	})
	fc := &fakeCluster{}
	results := runWithCluster(t, fc, rt)

	if results["integration"].Status != "success" || results["unit"].Status != "success" {
		t.Fatalf("results = %+v", results)
	}
	if len(fc.calls) != 1 || strings.Join(fc.calls[0], ",") != "redis" {
		t.Errorf("Prepare calls = %v, want one call with the target's addons (and none for 'unit')", fc.calls)
	}
	in := configs["integration"]
	if strings.Join(in.Networks, ",") != "torresmo-dev" || len(in.ExtraHosts) != 2 {
		t.Errorf("integration container networks=%v hosts=%v, want the cluster network and service names", in.Networks, in.ExtraHosts)
	}
	if u := configs["unit"]; len(u.Networks) != 0 || len(u.ExtraHosts) != 0 {
		t.Errorf("unit container joined the cluster: networks=%v hosts=%v", u.Networks, u.ExtraHosts)
	}
}

func TestClusterTargetWithoutProviderFails(t *testing.T) {
	results := runWithCluster(t, nil, runtime.NewMockRuntime())
	r := results["integration"]
	if r.Status != "failed" || !strings.Contains(r.Error.Error(), "needs a cluster") {
		t.Errorf("integration = %+v, want a clear failure (needs_cluster used to be ignored)", r)
	}
}

func TestClusterPreparationErrorFailsTheTarget(t *testing.T) {
	results := runWithCluster(t, &fakeCluster{err: context.DeadlineExceeded}, runtime.NewMockRuntime())
	if r := results["integration"]; r.Status != "failed" || !strings.Contains(r.Error.Error(), "preparing cluster") {
		t.Errorf("integration = %+v, want the preparation error", r)
	}
}

func TestRunErrorIncludesTheOutputTail(t *testing.T) {
	rt := runtime.NewMockRuntime()
	// The mock never writes to the exec's stdout/stderr, so we simulate it
	// here: it writes a few lines (via Stdout) and reports a non-zero exit.
	rt.OnExec(func(_ string, cmd []string) *runtime.ExecResult {
		// Only the shell "run" commands get the special treatment.
		if len(cmd) < 3 || cmd[0] != "sh" || cmd[1] != "-c" || !strings.Contains(cmd[2], "echo FROM-TEST") {
			return nil
		}
		return &runtime.ExecResult{ExitCode: 1, Output: "line 1\nline 2 with details\n"}
	})

	results := runOne(t, `
version = "0.1"
target "t" {
  from_image = "alpine:3.19"
  run "echo FROM-TEST; exit 1" {}
}`, rt, t.TempDir())
	if len(results) != 1 {
		t.Fatalf("results = %+v", results)
	}
	r := results[0]
	if r.Status != "failed" || r.Error == nil {
		t.Fatalf("result = %+v", r)
	}
	msg := r.Error.Error()
	// The command and the exit code must be there, as before.
	for _, want := range []string{"echo FROM-TEST", "exited with code 1"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q is missing %q", msg, want)
		}
	}
	// The tail must mention lines from the Output.
	for _, want := range []string{"line 1", "line 2 with details"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q is missing the output tail line %q", msg, want)
		}
	}
	// When the mock returns no output, the suffix tells the user how to see it.
	rt.OnExec(func(_ string, cmd []string) *runtime.ExecResult {
		if len(cmd) >= 3 && cmd[0] == "sh" && strings.Contains(cmd[2], "exit 2") {
			return &runtime.ExecResult{ExitCode: 2}
		}
		return nil
	})
	results = runOne(t, `
version = "0.1"
target "t" {
  from_image = "alpine:3.19"
  run "exit 2" {}
}`, rt, t.TempDir())
	if !strings.Contains(results[0].Error.Error(), "no output captured") {
		t.Errorf("silent failure error = %q, want a 'no output captured' hint", results[0].Error)
	}
}
