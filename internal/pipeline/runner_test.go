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
