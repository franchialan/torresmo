package devsession

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torresmo-dev/torresmo/internal/runtime"
)

// fakePod records commands and emulates a long-running dev command: a launch
// blocks until a stop is issued, like a server that never exits on its own.
type fakePod struct {
	mu       sync.Mutex
	files    map[string]string
	launches int
	stops    int
	running  chan struct{}
	failCat  bool
}

func newFakePod() *fakePod { return &fakePod{files: map[string]string{}} }

func (f *fakePod) exec(ctx context.Context, cmd []string, opts runtime.ExecOptions) (*runtime.ExecResult, error) {
	switch {
	case cmd[0] == "mkdir":
		return &runtime.ExecResult{}, nil
	case len(cmd) == 5 && cmd[2] == `cat > "$1"`:
		data, _ := io.ReadAll(opts.Stdin)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failCat {
			return &runtime.ExecResult{ExitCode: 1, Output: "read-only file system"}, nil
		}
		f.files[cmd[4]] = string(data)
		return &runtime.ExecResult{}, nil
	case cmd[2] == launchScript:
		f.mu.Lock()
		f.launches++
		ch := make(chan struct{})
		f.running = ch
		f.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
		}
		return &runtime.ExecResult{ExitCode: 143}, nil
	case cmd[2] == stopScript:
		f.mu.Lock()
		f.stops++
		if f.running != nil {
			close(f.running)
			f.running = nil
		}
		f.mu.Unlock()
		return &runtime.ExecResult{}, nil
	}
	return &runtime.ExecResult{}, nil
}

// pollWindow is the session poll interval used by newTestSessionOut.
func (f *fakePod) pollWindow() time.Duration { return 20 * time.Millisecond }

func (f *fakePod) counts() (launches, stops int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.launches, f.stops
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func newTestSession(f *fakePod, dir, command string) *Session {
	return newTestSessionOut(f, dir, command, io.Discard)
}

func newTestSessionOut(f *fakePod, dir, command string, out io.Writer) *Session {
	s := NewSession(f.exec, SessionConfig{PodName: "web", Syncs: []SyncRule{{Local: dir, Remote: "/srv/app"}}, Command: command})
	s.out = out
	s.poll = 20 * time.Millisecond
	return s
}

func TestSnapshotDetectsEditsAdditionsAndDeletions(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.txt")
	_ = os.WriteFile(file, []byte("1"), 0o644)
	s := newTestSession(newFakePod(), dir, "")

	base := s.snapshot()
	if !s.snapshot().equal(base) {
		t.Fatal("an unchanged tree must compare equal")
	}
	_ = os.WriteFile(file, []byte("22"), 0o644)
	edited := s.snapshot()
	if edited.equal(base) {
		t.Error("an edit was not detected")
	}
	_ = os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b"), 0o644)
	added := s.snapshot()
	if added.equal(edited) {
		t.Error("a new file was not detected")
	}
	_ = os.Remove(file)
	if s.snapshot().equal(added) {
		t.Error("a deletion was not detected")
	}
}

func TestSyncCopiesFilesWithSafePaths(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "sub dir"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "sub dir", `it's "quoted".txt`), []byte("hello"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("x"), 0o644)

	f := newFakePod()
	if err := newTestSession(f, dir, "").syncAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.files[`/srv/app/sub dir/it's "quoted".txt`]; got != "hello" {
		t.Errorf("files = %v, want the quoted path copied verbatim", f.files)
	}
	for p := range f.files {
		if strings.Contains(p, ".git") {
			t.Errorf("hidden directory synced: %s", p)
		}
	}
}

func TestSyncFailsWhenTheWriteFails(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o644)
	f := newFakePod()
	f.failCat = true
	err := newTestSession(f, dir, "").syncAll(context.Background())
	if err == nil || !strings.Contains(err.Error(), "read-only file system") {
		t.Fatalf("err = %v, want the failed write reported", err)
	}
}

func TestSyncOfMissingLocalDirFails(t *testing.T) {
	err := newTestSession(newFakePod(), filepath.Join(t.TempDir(), "nope"), "").syncAll(context.Background())
	if err == nil {
		t.Fatal("expected an error for a missing local directory")
	}
}

func TestLongRunningCommandIsRestartedOnChange(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "main.go")
	_ = os.WriteFile(file, []byte("v1"), 0o644)

	f := newFakePod()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	var out syncBuffer
	go func() { done <- newTestSessionOut(f, dir, "go run .", &out).Start(ctx) }()

	// The command never exits on its own; the session must keep watching anyway.
	waitFor(t, "first launch", func() bool { l, _ := f.counts(); return l == 1 })

	// A timestamp in the future must trigger exactly one restart, not one per poll.
	future := time.Now().Add(time.Hour)
	_ = os.WriteFile(file, []byte("v2"), 0o644)
	_ = os.Chtimes(file, future, future)

	waitFor(t, "restart after change", func() bool { l, _ := f.counts(); return l >= 2 })
	time.Sleep(10 * f.pollWindow())
	if l, _ := f.counts(); l != 2 {
		t.Fatalf("launches = %d, want 2: an unchanged file must not trigger more restarts", l)
	}
	if got := f.files["/srv/app/main.go"]; got != "v2" {
		t.Errorf("synced content = %q, want v2", got)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session did not stop after cancel")
	}
	// One stop before the first launch (leftover from an interrupted session),
	// one per restart, one on exit.
	if _, stops := f.counts(); stops != 3 {
		t.Errorf("stops = %d, want 3", stops)
	}
	if strings.Contains(out.String(), "exited with code") {
		t.Errorf("an intentional restart was reported as a failure:\n%s", out.String())
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (w *syncBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *syncBuffer) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}
