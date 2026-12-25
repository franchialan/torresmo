package workflow

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHasActConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	project := t.TempDir()

	if hasActConfig(project) {
		t.Fatal("no config anywhere: want false, so default platforms are passed")
	}
	for _, p := range []string{
		filepath.Join(project, ".actrc"),
		filepath.Join(home, ".actrc"),
		filepath.Join(home, "xdg", "act", "actrc"),
	} {
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte("-P ubuntu-latest=custom\n"), 0o644)
		if !hasActConfig(project) {
			t.Errorf("config at %s not detected", p)
		}
		_ = os.Remove(p)
	}
}

func TestActFlags(t *testing.T) {
	got := strings.Join(actFlags(RunOptions{
		WorkflowFile: "ci.yml",
		Job:          "integration",
		Secrets:      map[string]string{"B": "2", "A": "1"},
		Env:          map[string]string{"Z": "z", "Y": "y"},
		Network:      "torresmo-dev",
	}), " ")
	want := "--rm -W .github/workflows/ci.yml -j integration -s A=1 -s B=2 --env Y=y --env Z=z --network torresmo-dev"
	if got != want {
		t.Errorf("actFlags =\n  %s\nwant\n  %s", got, want)
	}
	if got := strings.Join(actFlags(RunOptions{}), " "); got != "--rm" {
		t.Errorf("no options gave %q, want only --rm (act's default network is kept)", got)
	}
}
