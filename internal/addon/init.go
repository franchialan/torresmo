package addon

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	v1 "github.com/torresmo-dev/torresmo/api/v1"
	"github.com/torresmo-dev/torresmo/internal/orchestrator"
	"github.com/torresmo-dev/torresmo/internal/runtime"
)

// RunInit runs an addon's init steps, in order, inside the pod backing its
// service (named after the addon), with `sh -c`. A step's Stdin is read
// relative to baseDir. The first failing step stops the run; its error
// carries the step's output. Progress is written to out.
func RunInit(ctx context.Context, orch *orchestrator.Orchestrator, clusterName, namespace, addonName string, steps []v1.InitStep, baseDir string, out io.Writer) error {
	if len(steps) == 0 {
		return nil
	}
	pod, err := orch.ServicePod(ctx, clusterName, namespace, addonName)
	if err != nil {
		return fmt.Errorf("finding the pod of addon %q: %w", addonName, err)
	}
	for i, step := range steps {
		if strings.TrimSpace(step.Run) == "" {
			return fmt.Errorf("init step %d of %q has no run command", i+1, addonName)
		}
		label := step.Run
		if step.Stdin != "" {
			label += " < " + step.Stdin
		}
		_, _ = fmt.Fprintf(out, "    init %d/%d: %s\n", i+1, len(steps), firstLine(label))

		opts := runtime.ExecOptions{}
		if step.Stdin != "" {
			path := step.Stdin
			if !filepath.IsAbs(path) {
				path = filepath.Join(baseDir, path)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("init step %d of %q: reading stdin: %w", i+1, addonName, err)
			}
			opts.Stdin = bytes.NewReader(data)
		}
		res, err := orch.ExecInPod(ctx, pod, []string{"sh", "-c", step.Run}, opts)
		if err != nil {
			return fmt.Errorf("init step %d of %q (%s): %w", i+1, addonName, firstLine(step.Run), err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("init step %d of %q (%s) exited with code %d:\n%s",
				i+1, addonName, firstLine(step.Run), res.ExitCode, indent(strings.TrimSpace(res.Output)))
		}
	}
	return nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i] + " …"
	}
	return s
}

func indent(s string) string {
	if s == "" {
		return "      (no output)"
	}
	return "      " + strings.ReplaceAll(s, "\n", "\n      ")
}
