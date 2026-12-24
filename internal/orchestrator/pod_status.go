package orchestrator

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/torresmo-dev/torresmo/internal/runtime"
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

var exitedStatusRe = regexp.MustCompile(`^Exited \((-?\d+)\)`)

// parseNodeContainers parses `docker ps -a --format '{{.Names}}\t{{.State}}\t{{.Status}}'`.
func parseNodeContainers(output string) map[string]observedState {
	states := make(map[string]observedState)
	for _, line := range strings.Split(output, "\n") {
		fields := strings.SplitN(strings.TrimSpace(line), "\t", 3)
		if len(fields) < 2 || fields[0] == "" {
			continue
		}
		obs := observedState{state: strings.ToLower(fields[1])}
		if len(fields) == 3 {
			if m := exitedStatusRe.FindStringSubmatch(fields[2]); m != nil {
				obs.exitCode, _ = strconv.Atoi(m[1])
			}
		}
		states[fields[0]] = obs
	}
	return states
}

// refreshPodPhases reconciles the stored phase of each pod with what the
// container runtime reports, persisting and announcing transitions. Pods
// whose state cannot be observed keep their stored phase.
func (o *Orchestrator) refreshPodPhases(ctx context.Context, pods []storage.PodRecord) {
	nodeStates := make(map[string]map[string]observedState) // node container ID -> pod name -> state
	for i := range pods {
		pod := &pods[i]
		if pod.ContainerID == "" {
			continue
		}

		var obs observedState
		if isDinD, nodeID := o.IsDinDPod(pod); isDinD {
			if nodeID == "" {
				continue
			}
			states, seen := nodeStates[nodeID]
			if !seen {
				states = o.listNodeContainers(ctx, nodeID)
				nodeStates[nodeID] = states
			}
			if states == nil {
				continue // node not reachable: inconclusive
			}
			s, found := states[nodeContainerName(pod)]
			if !found {
				s = observedState{missing: true}
			}
			obs = s
		} else {
			detail, err := o.runtime.InspectContainer(ctx, pod.ContainerID)
			if err != nil {
				continue
			}
			obs = observedState{state: detail.State, exitCode: detail.ExitCode}
		}

		phase, ok := phaseFor(obs)
		if !ok || phase == pod.Phase {
			continue
		}
		pod.Phase = phase
		pod.UpdatedAt = time.Now().Unix()
		if err := o.store.SavePod(ctx, pod); err != nil {
			continue
		}
		o.announcePhase(ctx, pod, obs)
	}
}

// listNodeContainers returns the state of every container in a DinD node,
// or nil when the node cannot be queried.
func (o *Orchestrator) listNodeContainers(ctx context.Context, nodeContainerID string) map[string]observedState {
	res, err := o.runtime.ExecInContainer(ctx, nodeContainerID,
		[]string{"docker", "ps", "-a", "--no-trunc", "--format", "{{.Names}}\t{{.State}}\t{{.Status}}"},
		runtime.ExecOptions{})
	if err != nil || res == nil || res.ExitCode != 0 {
		return nil
	}
	return parseNodeContainers(res.Output)
}

func (o *Orchestrator) announcePhase(ctx context.Context, pod *storage.PodRecord, obs observedState) {
	switch {
	case obs.missing:
		o.emitEvent(ctx, pod.ClusterName, pod.Namespace, "Pod", pod.Name, "Warning", "ContainerMissing",
			"container no longer exists on its node")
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
