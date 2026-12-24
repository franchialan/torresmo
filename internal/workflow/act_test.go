package workflow

import (
	"os"
	"path/filepath"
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
