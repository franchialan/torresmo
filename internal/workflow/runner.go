package workflow

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/storage"

	"gopkg.in/yaml.v3"
)

// WorkflowFile represents a parsed GitHub Actions workflow.
type WorkflowFile struct {
	Name     string
	Path     string // absolute path
	FileName string // e.g. "ci.yml"
	Jobs     []string
}

// RunOptions configures a workflow run.
type RunOptions struct {
	WorkflowFile string // specific workflow file, or empty for all
	Job          string // specific job, or empty for all
	Event        string // trigger event (default: "push")
	Verbose      bool
	DryRun       bool
	Secrets      map[string]string
	Env          map[string]string
	// Network is the container network job containers join, e.g. a cluster's
	// environment network so jobs reach its services by name. Empty keeps
	// act's default.
	Network string
}

// RunResult contains the outcome of a workflow execution.
type RunResult struct {
	Workflow string
	Job      string
	Status   string // "success", "failed"
	Duration time.Duration
	Error    error
	Output   string
}

// Runner executes GitHub Actions workflows locally.
type Runner struct {
	runtime runtime.ContainerRuntime
	store   storage.Store // may be nil
	workdir string
	verbose bool
}

// NewRunner creates a workflow runner.
func NewRunner(rt runtime.ContainerRuntime, store storage.Store, workdir string) *Runner {
	return &Runner{
		runtime: rt,
		store:   store,
		workdir: workdir,
	}
}

// DiscoverWorkflows finds all .github/workflows/*.yml files.
func DiscoverWorkflows(workdir string) ([]WorkflowFile, error) {
	workflowDir := filepath.Join(workdir, ".github", "workflows")
	entries, err := os.ReadDir(workflowDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("no .github/workflows directory found in %s", workdir)
		}
		return nil, err
	}

	var workflows []WorkflowFile
	for _, entry := range entries {
		ext := filepath.Ext(entry.Name())
		if ext != ".yml" && ext != ".yaml" {
			continue
		}

		path := filepath.Join(workflowDir, entry.Name())
		wf, err := parseWorkflowFile(path, entry.Name())
		if err != nil {
			continue // skip unparseable files
		}
		workflows = append(workflows, *wf)
	}

	return workflows, nil
}

// parseWorkflowFile reads basic info from a workflow YAML.
func parseWorkflowFile(path, fileName string) (*WorkflowFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	wf := &WorkflowFile{
		Path:     path,
		FileName: fileName,
	}

	var raw map[string]interface{}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	if name, ok := raw["name"].(string); ok {
		wf.Name = name
	} else {
		wf.Name = strings.TrimSuffix(fileName, filepath.Ext(fileName))
	}

	if jobs, ok := raw["jobs"].(map[string]interface{}); ok {
		for jobName := range jobs {
			wf.Jobs = append(wf.Jobs, jobName)
		}
		sort.Strings(wf.Jobs)
	}

	return wf, nil
}

// Run executes a GitHub Actions workflow locally using act.
func (r *Runner) Run(ctx context.Context, opts RunOptions) ([]RunResult, error) {
	r.verbose = opts.Verbose

	event := opts.Event
	if event == "" {
		event = "push"
	}

	runID := fmt.Sprintf("wf-%d", time.Now().UnixNano())
	startUnix := time.Now().Unix()
	if r.store != nil {
		_ = r.store.SaveWorkflowRun(ctx, &storage.WorkflowRunRecord{
			ID: runID, WorkflowFile: opts.WorkflowFile, Job: opts.Job,
			Event: event, Status: "running", StartedAt: startUnix,
		})
	}

	// Strategy: prefer locally installed act (faster), fallback to container
	if _, err := exec.LookPath("act"); err == nil {
		results, runErr := r.runLocalAct(ctx, opts, time.Now())
		r.saveWorkflowResult(ctx, runID, opts, event, startUnix, results, runErr)
		return results, runErr
	}

	// Fallback: run act inside a Docker container
	actImage := "ghcr.io/catthehacker/ubuntu:act-latest"

	actCmd := append([]string{"act", event}, actFlags(opts)...)

	start := time.Now()

	containerName := fmt.Sprintf("torresmo-workflow-%d", time.Now().UnixNano())

	if exists, _ := r.runtime.ImageExists(ctx, actImage); !exists {
		fmt.Println("  Pulling act runner image (first time only)...")
		if err := r.runtime.PullImage(ctx, actImage); err != nil {
			return nil, fmt.Errorf("failed to pull act image: %w\n\nInstall act locally for faster execution: brew install act", err)
		}
	}

	containerID, err := r.runtime.CreateContainer(ctx, &runtime.ContainerConfig{
		Name:       containerName,
		Image:      actImage,
		Command:    actCmd,
		WorkingDir: "/workspace",
		Volumes: []runtime.VolumeMount{
			{Source: r.workdir, Target: "/workspace", ReadOnly: true},
			{Source: "/var/run/docker.sock", Target: "/var/run/docker.sock"},
		},
		Labels: map[string]string{
			"torresmo.dev/workflow": "true",
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create workflow runner container: %w", err)
	}

	defer func() {
		_ = r.runtime.StopContainer(context.Background(), containerID, 5)
		_ = r.runtime.RemoveContainer(context.Background(), containerID, true)
	}()

	if err := r.runtime.StartContainer(ctx, containerID); err != nil {
		return nil, fmt.Errorf("failed to start workflow runner: %w", err)
	}

	reader, err := r.runtime.ContainerLogs(ctx, containerID, runtime.LogOptions{
		Follow: true,
	})
	if err == nil {
		_, _ = io.Copy(os.Stdout, reader)
		_ = reader.Close()
	}

	duration := time.Since(start)

	detail, err := r.runtime.InspectContainer(ctx, containerID)
	status := "unknown"
	if err == nil && detail != nil && detail.State == "exited" {
		status = "success"
		if detail.ExitCode != 0 {
			status = "failed"
		}
	}

	result := RunResult{
		Workflow: opts.WorkflowFile,
		Job:      opts.Job,
		Status:   status,
		Duration: duration,
	}

	r.saveWorkflowResult(ctx, runID, opts, event, startUnix, []RunResult{result}, nil)
	return []RunResult{result}, nil
}

// actFlags returns the act flags for the run options. Secrets and variables
// are sorted so the command line is stable.
func actFlags(opts RunOptions) []string {
	// act keeps the containers and volumes of a failed job for debugging;
	// they would pile up on every failed run.
	args := []string{"--rm"}
	if opts.WorkflowFile != "" {
		args = append(args, "-W", ".github/workflows/"+opts.WorkflowFile)
	}
	if opts.Job != "" {
		args = append(args, "-j", opts.Job)
	}
	if opts.Verbose {
		args = append(args, "-v")
	}
	if opts.DryRun {
		args = append(args, "-n")
	}
	for _, k := range sortedKeys(opts.Secrets) {
		args = append(args, "-s", k+"="+opts.Secrets[k])
	}
	for _, k := range sortedKeys(opts.Env) {
		args = append(args, "--env", k+"="+opts.Env[k])
	}
	if opts.Network != "" {
		args = append(args, "--network", opts.Network)
	}
	return args
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// defaultActPlatforms are the images act's first-run prompt calls "Medium".
var defaultActPlatforms = []string{
	"-P", "ubuntu-latest=catthehacker/ubuntu:act-latest",
	"-P", "ubuntu-24.04=catthehacker/ubuntu:act-24.04",
	"-P", "ubuntu-22.04=catthehacker/ubuntu:act-22.04",
}

// hasActConfig reports whether act has a config file it would read, in which
// case its image choices are left alone.
func hasActConfig(workdir string) bool {
	candidates := []string{filepath.Join(workdir, ".actrc")}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".actrc"))
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		candidates = append(candidates, filepath.Join(xdg, "act", "actrc"))
	}
	if dir, err := os.UserConfigDir(); err == nil {
		candidates = append(candidates, filepath.Join(dir, "act", "actrc"))
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return true
		}
	}
	return false
}

// runLocalAct tries to run act if it's installed locally.
func (r *Runner) runLocalAct(ctx context.Context, opts RunOptions, start time.Time) ([]RunResult, error) {
	actPath, err := exec.LookPath("act")
	if err != nil {
		return nil, fmt.Errorf("act is not installed. Install it from https://github.com/nektos/act\n  brew install act")
	}

	event := opts.Event
	if event == "" {
		event = "push"
	}

	args := append([]string{event}, actFlags(opts)...)
	if !hasActConfig(r.workdir) {
		// Without a config file, act asks interactively which images to use and
		// fails when there is no terminal (CI, scripts). Use act's "Medium" images.
		args = append(args, defaultActPlatforms...)
	}

	cmd := exec.CommandContext(ctx, actPath, args...)
	cmd.Dir = r.workdir

	// Capture output while still streaming to stdout/stderr
	var outputBuf bytes.Buffer
	cmd.Stdout = io.MultiWriter(os.Stdout, &outputBuf)
	cmd.Stderr = io.MultiWriter(os.Stderr, &outputBuf)

	err = cmd.Run()
	duration := time.Since(start)

	status := "success"
	var runErr error
	if err != nil {
		status = "failed"
		runErr = err
	}

	// Truncate output to last 10KB
	output := outputBuf.String()
	if len(output) > 10240 {
		output = "...(truncated)\n" + output[len(output)-10240:]
	}

	return []RunResult{{
		Workflow: opts.WorkflowFile,
		Job:      opts.Job,
		Status:   status,
		Duration: duration,
		Error:    runErr,
		Output:   output,
	}}, nil
}

func (r *Runner) saveWorkflowResult(ctx context.Context, runID string, opts RunOptions, event string, startUnix int64, results []RunResult, runErr error) {
	if r.store == nil {
		return
	}
	status := "success"
	var errMsg string
	var duration time.Duration
	var output string
	if runErr != nil {
		status = "failed"
		errMsg = runErr.Error()
	}
	if len(results) > 0 {
		res := results[0]
		status = res.Status
		duration = res.Duration
		if res.Error != nil {
			errMsg = res.Error.Error()
		}
		output = res.Output
	}
	_ = r.store.SaveWorkflowRun(ctx, &storage.WorkflowRunRecord{
		ID: runID, WorkflowFile: opts.WorkflowFile, Job: opts.Job,
		Event: event, Status: status, StartedAt: startUnix,
		FinishedAt: time.Now().Unix(), DurationMs: duration.Milliseconds(),
		Error: errMsg, Output: output,
	})
}
