package orchestrator

import (
	"context"
	"fmt"
	"time"

	"github.com/torresmo-dev/torresmo/internal/storage"
)

// observedState is what the container runtime reports for a pod's container.
type observedState struct {
	state    string // docker state: created, running, restarting, paused, exited, dead, removing
	exitCode int
	missing  bool // the runtime answered and the container does not exist
}

// phaseFor maps a runtime observation to a pod phase. ok is false when the
// observation is not conclusive and the stored phase should be kept.
func phaseFor(obs observedState) (phase string, ok bool) {
	if obs.missing {
		return "Failed", true
	}
	switch obs.state {
	case "running", "restarting", "paused":
		return "Running", true
	case "created":
		return "Pending", true
	case "exited":
		if obs.exitCode == 0 {
			return "Succeeded", true
		}
		return "Failed", true
	case "dead":
		return "Failed", true
	}
	return "", false
}

// refreshPodPhases reconciles the stored phase and restart count of each pod
// with what the container runtime reports, persisting and announcing
// transitions. Pods whose container cannot be inspected keep their stored state.
func (o *Orchestrator) refreshPodPhases(ctx context.Context, pods []storage.PodRecord) {
	for i := range pods {
		pod := &pods[i]
		if pod.ContainerID == "" {
			continue
		}

		var obs observedState
		restarts := pod.Restarts
		detail, err := o.runtime.InspectContainer(ctx, pod.ContainerID)
		switch {
		case err != nil && isNoSuchContainer(err.Error()):
			obs = observedState{missing: true}
		case err != nil:
			continue // runtime unreachable: inconclusive
		default:
			obs = observedState{state: detail.State, exitCode: detail.ExitCode}
			restarts = detail.RestartCount
		}

		phase, ok := phaseFor(obs)
		if !ok {
			phase = pod.Phase
		}
		if phase == pod.Phase && restarts == pod.Restarts {
			continue
		}
		changed := phase != pod.Phase
		pod.Phase, pod.Restarts = phase, restarts
		pod.UpdatedAt = time.Now().Unix()
		if err := o.store.SavePod(ctx, pod); err != nil {
			continue
		}
		if changed {
			o.announcePhase(ctx, pod, obs)
		}
	}
}

func (o *Orchestrator) announcePhase(ctx context.Context, pod *storage.PodRecord, obs observedState) {
	switch {
	case obs.missing:
		o.emitEvent(ctx, pod.ClusterName, pod.Namespace, "Pod", pod.Name, "Warning", "ContainerMissing",
			"container no longer exists")
	case pod.Phase == "Failed":
		o.emitEvent(ctx, pod.ClusterName, pod.Namespace, "Pod", pod.Name, "Warning", "ContainerExited",
			fmt.Sprintf("container exited with code %d", obs.exitCode))
	case pod.Phase == "Succeeded":
		o.emitEvent(ctx, pod.ClusterName, pod.Namespace, "Pod", pod.Name, "Normal", "Completed",
			"container exited with code 0")
	default:
		o.emitEvent(ctx, pod.ClusterName, pod.Namespace, "Pod", pod.Name, "Normal", pod.Phase,
			fmt.Sprintf("container is %s", obs.state))
	}
}
