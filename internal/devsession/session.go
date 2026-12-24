package devsession

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/torresmo-dev/torresmo/internal/runtime"
)

// SyncRule defines a local-to-remote file sync mapping.
type SyncRule struct {
	Local  string
	Remote string
}

// SessionConfig defines a dev session.
type SessionConfig struct {
	ClusterName string
	Namespace   string
	PodName     string
	Syncs       []SyncRule
	Command     string // command to run, restarted on every change
}

// Executor runs a command in the session's pod. It must route through the
// pod's node when needed (see orchestrator.ExecInPod).
type Executor func(ctx context.Context, cmd []string, opts runtime.ExecOptions) (*runtime.ExecResult, error)

// pidFile holds the PID of the dev command inside the container. Its name is
// fixed so a command left running by an interrupted session is stopped by
// the next one.
const pidFile = "/tmp/.torresmo-dev.pid"

// launchScript records its own PID, then becomes the user command (same PID).
const launchScript = `echo $$ > "$1"; exec sh -c "$2"`

// stopScript terminates the recorded process and all its descendants (e.g.
// the binary started by "go run"), found through /proc, which every Linux
// container has. Survivors are killed after a grace period.
const stopScript = `pf="$1"
[ -f "$pf" ] || exit 0
pid=$(cat "$pf"); rm -f "$pf"
[ -n "$pid" ] || exit 0
tree() {
  for c in $(grep -l "^PPid:[[:space:]]*$1\$" /proc/[0-9]*/status 2>/dev/null | cut -d/ -f3); do tree "$c"; done
  echo "$1"
}
pids=$(tree "$pid")
kill -TERM $pids 2>/dev/null
i=0
while [ $i -lt 20 ]; do
  alive=""
  for p in $pids; do [ -d "/proc/$p" ] && alive="$alive $p"; done
  [ -z "$alive" ] && exit 0
  sleep 0.1; i=$((i+1))
done
kill -KILL $alive 2>/dev/null
exit 0`

// Session manages a hot-reload development session.
type Session struct {
	config SessionConfig
	exec   Executor
	out    io.Writer
	poll   time.Duration

	mu  sync.Mutex
	cmd *commandRun // the running command; nil when none
}

type commandRun struct {
	done    chan struct{} // closed when the command exits
	stopped atomic.Bool   // set when the session stops it on purpose
}

func NewSession(exec Executor, cfg SessionConfig) *Session {
	return &Session{config: cfg, exec: exec, out: os.Stdout, poll: 2 * time.Second}
}

// Start syncs the files, starts the command and then, until ctx is cancelled,
// re-syncs and restarts the command whenever a watched file changes.
func (s *Session) Start(ctx context.Context) error {
	_, _ = fmt.Fprintf(s.out, "🔥 Dev session started for pod %q\n", s.config.PodName)
	_, _ = fmt.Fprintf(s.out, "  Watching for changes...\n")
	if s.config.Command != "" {
		_, _ = fmt.Fprintf(s.out, "  Command: %s\n", s.config.Command)
	}
	for _, rule := range s.config.Syncs {
		_, _ = fmt.Fprintf(s.out, "  Sync: %s → %s\n", rule.Local, rule.Remote)
	}
	_, _ = fmt.Fprintln(s.out)

	if err := s.syncAll(ctx); err != nil {
		return fmt.Errorf("initial sync failed: %w", err)
	}
	if s.config.Command != "" {
		s.stopCommand() // a previous, interrupted session may have left it running
		s.startCommand(ctx)
	}
	defer s.stopCommand()

	ticker := time.NewTicker(s.poll)
	defer ticker.Stop()
	last := s.snapshot()

	for {
		select {
		case <-ctx.Done():
			_, _ = fmt.Fprintln(s.out, "\n🛑 Dev session stopped")
			return nil
		case <-ticker.C:
			current := s.snapshot()
			if current.equal(last) {
				continue
			}
			last = current
			_, _ = fmt.Fprintf(s.out, "  📁 Changes detected, syncing...\n")
			if err := s.syncAll(ctx); err != nil {
				_, _ = fmt.Fprintf(s.out, "  ⚠ Sync failed: %v\n", err)
				continue
			}
			if s.config.Command != "" {
				_, _ = fmt.Fprintf(s.out, "  🔄 Restarting: %s\n", s.config.Command)
				s.stopCommand()
				s.startCommand(ctx)
			}
		}
	}
}

// startCommand runs the command in the background, streaming its output.
func (s *Session) startCommand(ctx context.Context) {
	run := &commandRun{done: make(chan struct{})}
	s.mu.Lock()
	s.cmd = run
	s.mu.Unlock()

	go func() {
		defer close(run.done)
		res, err := s.exec(ctx, []string{"sh", "-c", launchScript, "sh", pidFile, s.config.Command},
			runtime.ExecOptions{Stdout: s.out, Stderr: s.out})
		switch {
		case run.stopped.Load() || ctx.Err() != nil:
			// Stopped by the session for a restart or on exit: not a failure.
		case err != nil:
			_, _ = fmt.Fprintf(s.out, "  ⚠ Command failed: %v\n", err)
		case err == nil && res != nil && res.ExitCode != 0:
			_, _ = fmt.Fprintf(s.out, "  ⚠ Command exited with code %d\n", res.ExitCode)
		}
	}()
}

// stopCommand terminates the running command, if any, and waits for it to end.
func (s *Session) stopCommand() {
	s.mu.Lock()
	run := s.cmd
	s.cmd = nil
	s.mu.Unlock()
	if run != nil {
		run.stopped.Store(true)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = s.exec(ctx, []string{"sh", "-c", stopScript, "sh", pidFile}, runtime.ExecOptions{})

	if run != nil {
		select {
		case <-run.done:
		case <-ctx.Done():
		}
	}
}

// syncAll syncs all configured directories to the container.
func (s *Session) syncAll(ctx context.Context) error {
	for _, rule := range s.config.Syncs {
		if err := s.syncDir(ctx, rule.Local, rule.Remote); err != nil {
			return fmt.Errorf("syncing %s → %s: %w", rule.Local, rule.Remote, err)
		}
	}
	return nil
}

// run executes a command in the pod and fails on a non-zero exit code.
func (s *Session) run(ctx context.Context, cmd []string, opts runtime.ExecOptions) error {
	res, err := s.exec(ctx, cmd, opts)
	if err != nil {
		return err
	}
	if res != nil && res.ExitCode != 0 {
		return fmt.Errorf("%s exited with code %d: %s", cmd[len(cmd)-1], res.ExitCode, strings.TrimSpace(res.Output))
	}
	return nil
}

// syncDir copies a local directory into the container.
func (s *Session) syncDir(ctx context.Context, local, remote string) error {
	absLocal, err := filepath.Abs(local)
	if err != nil {
		return err
	}
	if _, err := os.Stat(absLocal); err != nil {
		return err
	}
	if err := s.run(ctx, []string{"mkdir", "-p", remote}, runtime.ExecOptions{}); err != nil {
		return err
	}

	return filepath.WalkDir(absLocal, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != absLocal && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}

		rel, _ := filepath.Rel(absLocal, path)
		remotePath := filepath.ToSlash(filepath.Join(remote, rel))

		data, err := os.ReadFile(path)
		if err != nil {
			return nil // skip unreadable files
		}
		if err := s.run(ctx, []string{"mkdir", "-p", filepath.ToSlash(filepath.Dir(remotePath))}, runtime.ExecOptions{}); err != nil {
			return err
		}
		// The path is passed as an argument, never interpolated into the script.
		return s.run(ctx, []string{"sh", "-c", `cat > "$1"`, "sh", remotePath},
			runtime.ExecOptions{Stdin: strings.NewReader(string(data))})
	})
}

type fileStamp struct {
	modTime time.Time
	size    int64
}

// tree is the state of the watched files, used to detect changes.
type tree map[string]fileStamp

func (t tree) equal(o tree) bool {
	if len(t) != len(o) {
		return false
	}
	for p, st := range t {
		if ost, ok := o[p]; !ok || !ost.modTime.Equal(st.modTime) || ost.size != st.size {
			return false
		}
	}
	return true
}

// snapshot records the modification time and size of every watched file.
// Comparing snapshots (rather than modification times with the clock) also
// catches deleted files and is not fooled by timestamps in the future.
func (s *Session) snapshot() tree {
	t := tree{}
	for _, rule := range s.config.Syncs {
		absLocal, _ := filepath.Abs(rule.Local)
		_ = filepath.WalkDir(absLocal, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if strings.HasPrefix(d.Name(), ".") && path != absLocal {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if info, err := d.Info(); err == nil {
				t[path] = fileStamp{modTime: info.ModTime(), size: info.Size()}
			}
			return nil
		})
	}
	return t
}
