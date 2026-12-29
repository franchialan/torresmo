package pipeline

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/torresmo-dev/torresmo/internal/runtime"
	"golang.org/x/sync/errgroup"
)

// RunResult contains the outcome of a target execution.
type RunResult struct {
	Target   string
	Status   string // "success", "failed", "skipped"
	Duration time.Duration
	Error    error
}

// Runner executes pipeline targets.
type Runner struct {
	runtime   runtime.ContainerRuntime
	tf        *Torresmofile
	workdir   string
	artifacts map[string]string // target name -> host artifact directory
	verbose   bool
	cluster   ClusterProvider
	tracker   *Tracker // may be nil
	mu        sync.Mutex
}

// RunOptions configures a pipeline run.
type RunOptions struct {
	Target   string // specific target, or empty for all
	Verbose  bool
	Parallel bool // run independent targets in parallel
	// Cluster provides a cluster to targets with needs_cluster or addons.
	// Without it, such targets fail.
	Cluster ClusterProvider
}

// ClusterEnv is how a target container joins a cluster.
type ClusterEnv struct {
	Network string   // runtime network to attach the container to
	Hosts   []string // "name:ip" entries so service names resolve
}

// ClusterProvider makes a cluster, with the given addons installed, available
// to pipeline targets. It may be called concurrently and more than once.
type ClusterProvider interface {
	Prepare(ctx context.Context, addons []string) (*ClusterEnv, error)
}

// NewRunner creates a pipeline runner.
func NewRunner(rt runtime.ContainerRuntime, tf *Torresmofile, workdir string) *Runner {
	return &Runner{
		runtime:   rt,
		tf:        tf,
		workdir:   workdir,
		artifacts: make(map[string]string),
	}
}

// SetTracker attaches a tracker for persisting run state.
func (r *Runner) SetTracker(t *Tracker) {
	r.tracker = t
}

// Run executes the pipeline targets according to the given options.
func (r *Runner) Run(ctx context.Context, opts RunOptions) ([]RunResult, error) {
	r.verbose = opts.Verbose
	r.cluster = opts.Cluster

	// Clean up all artifact directories when the run completes.
	defer func() {
		r.mu.Lock()
		for _, dir := range r.artifacts {
			_ = os.RemoveAll(dir)
		}
		r.mu.Unlock()
	}()

	dag, err := BuildDAG(r.tf, opts.Target)
	if err != nil {
		return nil, fmt.Errorf("building dependency graph: %w", err)
	}

	levels := dag.Levels()
	if len(levels) == 0 {
		return nil, nil
	}

	var allResults []RunResult

	for _, level := range levels {
		if opts.Parallel && len(level) > 1 {
			results, err := r.runLevel(ctx, level)
			if err != nil {
				allResults = append(allResults, results...)
				if r.tracker != nil {
					r.tracker.FinishRun(ctx, allResults)
				}
				return allResults, err
			}
			allResults = append(allResults, results...)
		} else {
			for _, targetName := range level {
				result := r.runTarget(ctx, targetName)
				allResults = append(allResults, *result)
				if result.Status == "failed" {
					if r.tracker != nil {
						r.tracker.FinishRun(ctx, allResults)
					}
					return allResults, fmt.Errorf("target %q failed: %w", targetName, result.Error)
				}
			}
		}
	}

	if r.tracker != nil {
		r.tracker.FinishRun(ctx, allResults)
	}

	return allResults, nil
}

// runLevel runs all targets in a level concurrently.
func (r *Runner) runLevel(ctx context.Context, targets []string) ([]RunResult, error) {
	results := make([]RunResult, len(targets))
	g, gctx := errgroup.WithContext(ctx)

	for i, name := range targets {
		i, name := i, name
		g.Go(func() error {
			result := r.runTarget(gctx, name)
			results[i] = *result
			if result.Status == "failed" {
				return fmt.Errorf("target %q failed: %w", name, result.Error)
			}
			return nil
		})
	}

	err := g.Wait()
	return results, err
}

// runTarget executes a single target inside a container.
func (r *Runner) runTarget(ctx context.Context, targetName string) *RunResult {
	start := time.Now()
	result := &RunResult{Target: targetName}

	if r.tracker != nil {
		r.tracker.UpdateTarget(ctx, targetName, "running", 0, "", "")
	}

	target, err := r.tf.GetTarget(targetName)
	if err != nil {
		result.Status = "failed"
		result.Error = err
		result.Duration = time.Since(start)
		r.trackFailure(ctx, targetName, result)
		return result
	}

	image, err := r.tf.ResolveImage(target)
	if err != nil {
		result.Status = "failed"
		result.Error = err
		result.Duration = time.Since(start)
		r.trackFailure(ctx, targetName, result)
		return result
	}

	workdir := r.tf.ResolveWorkdir(target)
	if workdir == "" {
		workdir = "/work"
	}

	r.printStep(targetName, fmt.Sprintf("using image %s", image))

	// Ensure image is available.
	if exists, _ := r.runtime.ImageExists(ctx, image); !exists {
		r.printStep(targetName, fmt.Sprintf("pulling image %s", image))
		if err := r.runtime.PullImage(ctx, image); err != nil {
			result.Status = "failed"
			result.Error = fmt.Errorf("pulling image %q: %w", image, err)
			result.Duration = time.Since(start)
			r.trackFailure(ctx, targetName, result)
			return result
		}
	}

	// Create artifact directory for this target.
	artifactDir, err := os.MkdirTemp("", fmt.Sprintf("torresmo-artifacts-%s-", targetName))
	if err != nil {
		result.Status = "failed"
		result.Error = fmt.Errorf("creating artifact dir: %w", err)
		result.Duration = time.Since(start)
		r.trackFailure(ctx, targetName, result)
		return result
	}
	// Note: artifact dirs are cleaned up by Runner.Run after all targets complete.

	r.mu.Lock()
	r.artifacts[targetName] = artifactDir
	r.mu.Unlock()

	// Prepare environment variables.
	envVars := target.GetEnvVars()
	var envList []string
	for k, v := range envVars {
		envList = append(envList, k+"="+v)
	}

	// Set up volume mounts.
	volumes := []runtime.VolumeMount{
		{
			Source:   r.workdir,
			Target:   workdir,
			ReadOnly: false,
		},
		{
			Source:   artifactDir,
			Target:   "/artifacts",
			ReadOnly: false,
		},
	}

	var networks, extraHosts []string
	if target.NeedsCluster || len(target.Addons) > 0 {
		if r.cluster == nil {
			result.Status = "failed"
			result.Error = fmt.Errorf("target %q needs a cluster, but none is available", targetName)
			result.Duration = time.Since(start)
			r.trackFailure(ctx, targetName, result)
			return result
		}
		if len(target.Addons) > 0 {
			r.printStep(targetName, fmt.Sprintf("preparing cluster with addons: %s", strings.Join(target.Addons, ", ")))
		} else {
			r.printStep(targetName, "preparing cluster")
		}
		env, err := r.cluster.Prepare(ctx, target.Addons)
		if err != nil {
			result.Status = "failed"
			result.Error = fmt.Errorf("preparing cluster: %w", err)
			result.Duration = time.Since(start)
			r.trackFailure(ctx, targetName, result)
			return result
		}
		networks = []string{env.Network}
		extraHosts = env.Hosts
	}

	containerName := fmt.Sprintf("torresmo-pipeline-%s-%d", targetName, time.Now().UnixNano())

	containerID, err := r.runtime.CreateContainer(ctx, &runtime.ContainerConfig{
		Name:       containerName,
		Image:      image,
		Command:    []string{"sleep", "3600"},
		WorkingDir: workdir, // run blocks and relative artifact paths resolve here
		Env:        envList,
		Networks:   networks,
		ExtraHosts: extraHosts,
		Labels: map[string]string{
			"torresmo.dev/pipeline": "true",
			"torresmo.dev/target":   targetName,
		},
		Volumes: volumes,
	})
	if err != nil {
		result.Status = "failed"
		result.Error = fmt.Errorf("creating container: %w", err)
		result.Duration = time.Since(start)
		r.trackFailure(ctx, targetName, result)
		return result
	}
	defer func() {
		_ = r.runtime.StopContainer(context.Background(), containerID, 5)
		_ = r.runtime.RemoveContainer(context.Background(), containerID, true)
	}()

	if err := r.runtime.StartContainer(ctx, containerID); err != nil {
		result.Status = "failed"
		result.Error = fmt.Errorf("starting container: %w", err)
		result.Duration = time.Since(start)
		r.trackFailure(ctx, targetName, result)
		return result
	}

	fail := func(err error) *RunResult {
		result.Status = "failed"
		result.Error = err
		result.Duration = time.Since(start)
		r.trackFailure(ctx, targetName, result)
		return result
	}

	// Handle copy_artifact blocks: copy files from previous target's artifact dir.
	for _, ca := range target.CopyArtifacts {
		r.printStep(targetName, fmt.Sprintf("copying artifact from %s: %s -> %s", ca.From, ca.Src, ca.Dest))

		r.mu.Lock()
		srcArtifactDir, ok := r.artifacts[ca.From]
		r.mu.Unlock()
		if !ok {
			return fail(fmt.Errorf("artifact directory for target %q not found", ca.From))
		}

		// Look up the artifact using just the filename, since artifacts are saved by basename.
		data, err := os.ReadFile(filepath.Join(srcArtifactDir, filepath.Base(ca.Src)))
		if err != nil {
			return fail(fmt.Errorf("reading artifact %q from target %q: %w", ca.Src, ca.From, err))
		}
		if err := r.writeFile(ctx, containerID, ca.Dest, data); err != nil {
			return fail(fmt.Errorf("writing artifact to %q in container: %w", ca.Dest, err))
		}
	}

	// Handle copy blocks (files from host that are not in the bind mount).
	for _, cp := range target.Copies {
		r.printStep(targetName, fmt.Sprintf("copy %s -> %s", cp.Src, cp.Dest))

		srcPath := cp.Src
		if !filepath.IsAbs(srcPath) {
			srcPath = filepath.Join(r.workdir, srcPath)
		}
		info, err := os.Stat(srcPath)
		if err != nil {
			return fail(fmt.Errorf("stat %q for copy: %w", cp.Src, err))
		}

		if !info.IsDir() {
			data, err := os.ReadFile(srcPath)
			if err != nil {
				return fail(fmt.Errorf("reading file %q for copy: %w", cp.Src, err))
			}
			if err := r.writeFile(ctx, containerID, cp.Dest, data); err != nil {
				return fail(fmt.Errorf("copying %q to %q in container: %w", cp.Src, cp.Dest, err))
			}
			continue
		}

		// The workdir is already bind-mounted at its destination.
		absSrc, _ := filepath.Abs(srcPath)
		absWorkdir, _ := filepath.Abs(r.workdir)
		if absSrc == absWorkdir && cp.Dest == workdir {
			continue
		}
		if err := r.copyDir(ctx, containerID, srcPath, cp.Dest); err != nil {
			return fail(fmt.Errorf("copying directory %q to %q in container: %w", cp.Src, cp.Dest, err))
		}
	}

	// Execute run blocks. The combined output of each run is tee'd into a
	// ring buffer so an error can carry the last few lines, not just the
	// exit code. In verbose mode the user already sees everything live.
	for i, run := range target.Runs {
		r.printStep(targetName, fmt.Sprintf("run [%d/%d]: %s", i+1, len(target.Runs), run.Command))

		cmd := []string{"sh", "-c", run.Command}

		tail := newTailBuffer(errorTailLines)
		var stdout io.Writer = tail
		if r.verbose {
			stdout = io.MultiWriter(tail, &prefixWriter{
				prefix: fmt.Sprintf("  [%s] │ ", targetName),
				w:      os.Stdout,
			})
		}

		execResult, err := r.runtime.ExecInContainer(ctx, containerID, cmd, runtime.ExecOptions{
			Stdout: stdout,
			Stderr: stdout,
		})
		if err != nil {
			result.Status = "failed"
			result.Error = fmt.Errorf("executing %q: %w\n%s", run.Command, err, indentOutputIfAny(tail))
			result.Duration = time.Since(start)
			r.trackFailure(ctx, targetName, result)
			return result
		}
		if execResult != nil && execResult.ExitCode != 0 {
			result.Status = "failed"
			result.Error = fmt.Errorf("command %q exited with code %d%s", run.Command, execResult.ExitCode, withOutputSuffix(tail))
			result.Duration = time.Since(start)
			r.trackFailure(ctx, targetName, result)
			return result
		}
	}

	// Extract artifacts from the container.
	for _, artifact := range target.Artifacts {
		r.printStep(targetName, fmt.Sprintf("saving artifact %s", artifact.Path))

		catCmd := []string{"cat", artifact.Path} // relative paths resolve in the workdir
		var buf bytes.Buffer
		execResult, err := r.runtime.ExecInContainer(ctx, containerID, catCmd, runtime.ExecOptions{
			Stdout: &buf,
			Stderr: io.Discard, // keep error messages out of the artifact
		})
		if err != nil {
			result.Status = "failed"
			result.Error = fmt.Errorf("reading artifact %q from container: %w", artifact.Path, err)
			result.Duration = time.Since(start)
			r.trackFailure(ctx, targetName, result)
			return result
		}
		if execResult != nil && execResult.ExitCode != 0 {
			result.Status = "failed"
			result.Error = fmt.Errorf("artifact %q not found in container (exit code %d)", artifact.Path, execResult.ExitCode)
			result.Duration = time.Since(start)
			r.trackFailure(ctx, targetName, result)
			return result
		}

		// Use the artifact filename as the destination name.
		destName := filepath.Base(artifact.Path)
		destPath := filepath.Join(artifactDir, destName)
		if err := os.WriteFile(destPath, buf.Bytes(), 0o644); err != nil {
			result.Status = "failed"
			result.Error = fmt.Errorf("writing artifact %q to disk: %w", artifact.Path, err)
			result.Duration = time.Since(start)
			r.trackFailure(ctx, targetName, result)
			return result
		}
	}

	result.Status = "success"
	result.Duration = time.Since(start)
	if r.tracker != nil {
		r.tracker.UpdateTarget(ctx, targetName, "success", result.Duration, "", "")
	}
	r.printStep(targetName, fmt.Sprintf("done (%s)", result.Duration.Round(time.Millisecond)))
	return result
}

// trackFailure notifies the tracker of a failed target, if present.
func (r *Runner) trackFailure(ctx context.Context, targetName string, result *RunResult) {
	if r.tracker != nil {
		errMsg := ""
		if result.Error != nil {
			errMsg = result.Error.Error()
		}
		r.tracker.UpdateTarget(ctx, targetName, "failed", result.Duration, errMsg, "")
	}
}

// printStep prints a step header.
func (r *Runner) printStep(target, step string) {
	fmt.Printf("  [%s] %s\n", target, step)
}

// prefixWriter wraps a writer and prepends a prefix to each line.
type prefixWriter struct {
	prefix string
	w      io.Writer
	buf    []byte
}

func (pw *prefixWriter) Write(p []byte) (int, error) {
	pw.buf = append(pw.buf, p...)
	total := len(p)

	var remaining []byte
	lastNewline := bytes.LastIndexByte(pw.buf, '\n')

	if lastNewline == -1 {
		return total, nil
	}

	scanner := bufio.NewScanner(bytes.NewReader(pw.buf[:lastNewline+1]))
	for scanner.Scan() {
		line := scanner.Text()
		_, _ = fmt.Fprintf(pw.w, "%s%s\n", pw.prefix, line)
	}

	if lastNewline < len(pw.buf)-1 {
		remaining = make([]byte, len(pw.buf)-lastNewline-1)
		copy(remaining, pw.buf[lastNewline+1:])
	}
	pw.buf = remaining

	return total, nil
}

// execOK runs a command in the container and turns a non-zero exit code into an error.
func (r *Runner) execOK(ctx context.Context, containerID string, cmd []string, opts runtime.ExecOptions) error {
	var out bytes.Buffer
	if opts.Stdout == nil {
		opts.Stdout = &out
	}
	res, err := r.runtime.ExecInContainer(ctx, containerID, cmd, opts)
	if err != nil {
		return err
	}
	if res != nil && res.ExitCode != 0 {
		return fmt.Errorf("exit code %d: %s", res.ExitCode, strings.TrimSpace(out.String()+res.Output))
	}
	return nil
}

// writeFile writes data to path inside the container, creating parent directories.
func (r *Runner) writeFile(ctx context.Context, containerID, path string, data []byte) error {
	return r.execOK(ctx, containerID,
		[]string{"sh", "-c", `mkdir -p "$(dirname "$1")" && cat > "$1"`, "sh", path},
		runtime.ExecOptions{Stdin: bytes.NewReader(data)})
}

// copyDir copies a host directory into the container. The archive is built on
// the host and streamed to tar inside the container; the image needs tar.
func (r *Runner) copyDir(ctx context.Context, containerID, src, dest string) error {
	var archive bytes.Buffer
	if err := tarDir(src, &archive); err != nil {
		return err
	}
	return r.execOK(ctx, containerID,
		[]string{"sh", "-c", `mkdir -p "$1" && tar -xf - -C "$1"`, "sh", dest},
		runtime.ExecOptions{Stdin: &archive})
}

// tarDir writes the contents of dir (not dir itself) as a tar archive.
func tarDir(dir string, w io.Writer) error {
	tw := tar.NewWriter(w)
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil || rel == "." {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		link := ""
		if info.Mode()&os.ModeSymlink != 0 {
			if link, err = os.Readlink(path); err != nil {
				return err
			}
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

// errorTailLines is how many trailing output lines a failed run adds to its
// error. Enough to show a shell's error context without flooding the terminal.
const errorTailLines = 20

// tailBuffer keeps the last N lines written to it, like `tail -n N`. Safe for
// concurrent writers.
type tailBuffer struct {
	mu    sync.Mutex
	lines []string
	n     int
	pend  string // bytes received after the last newline, not yet a full line
}

func newTailBuffer(n int) *tailBuffer { return &tailBuffer{n: n} }

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pend += string(p)
	for {
		i := strings.IndexByte(b.pend, '\n')
		if i < 0 {
			break
		}
		b.add(b.pend[:i])
		b.pend = b.pend[i+1:]
	}
	return len(p), nil
}

func (b *tailBuffer) add(line string) {
	b.lines = append(b.lines, line)
	if len(b.lines) > b.n {
		b.lines = b.lines[len(b.lines)-b.n:]
	}
}

// String returns the buffered lines (with the trailing partial line, if any).
// Blank-only lines are dropped so the tail is tighter.
func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, 0, len(b.lines)+1)
	for _, l := range b.lines {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	if strings.TrimSpace(b.pend) != "" {
		out = append(out, b.pend)
	}
	return strings.Join(out, "\n")
}

// withOutputSuffix is withOutput as a dot-prefixed suffix for Errorf.
func withOutputSuffix(tail *tailBuffer) string {
	if s := tail.String(); s != "" {
		return "\n  output (last " + strconv.Itoa(errorTailLines) + " lines):\n" + indentOutput(s)
	}
	return " (no output captured; re-run with --verbose to see the command's output)"
}

// indentOutputIfAny returns the tail already indented, or an empty line if
// nothing was captured.
func indentOutputIfAny(tail *tailBuffer) string {
	if out := tail.String(); out != "" {
		return "  output (last " + strconv.Itoa(errorTailLines) + " lines):\n" + indentOutput(out)
	}
	return ""
}

// indentOutput indents every line so the tail stands apart from the error line.
func indentOutput(s string) string {
	parts := strings.Split(s, "\n")
	for i := range parts {
		parts[i] = "    " + parts[i]
	}
	return strings.Join(parts, "\n")
}
