package network

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/torresmo-dev/torresmo/internal/runtime"
)

// ProbeImage runs connection probes inside a cluster network.
const ProbeImage = "alpine:3.19"

// probeScript waits for each host/port pair given as arguments, in order,
// until a deadline $1 seconds away. It exits 10+i when pair i never accepted
// a connection. Targets are arguments, never parsed by the shell.
const probeScript = `end=$(( $(date +%s) + $1 )); shift; i=0
while [ $# -ge 2 ]; do
  until nc -z -w 1 "$1" "$2" 2>/dev/null; do
    [ "$(date +%s)" -ge "$end" ] && exit $((10 + i))
    sleep 1
  done
  shift 2; i=$((i + 1))
done`

// Prober checks, from inside a cluster network, that endpoints accept TCP
// connections. The host cannot reach container IPs on every platform, so a
// short-lived container on the network does the dialing.
type Prober struct {
	rt   runtime.ContainerRuntime
	poll time.Duration
}

func NewProber(rt runtime.ContainerRuntime) *Prober {
	return &Prober{rt: rt, poll: 500 * time.Millisecond}
}

// WaitTCP waits until every target accepts connections, or timeout elapses.
// Targets may be service names: they are resolved by the network's DNS.
func (p *Prober) WaitTCP(ctx context.Context, clusterName string, targets []Endpoint, timeout time.Duration) error {
	if len(targets) == 0 {
		return nil
	}
	if ok, _ := p.rt.ImageExists(ctx, ProbeImage); !ok {
		if err := p.rt.PullImage(ctx, ProbeImage); err != nil {
			return fmt.Errorf("pulling %s (required to probe services): %w", ProbeImage, err)
		}
	}

	seconds := int(math.Ceil(timeout.Seconds()))
	cmd := []string{"sh", "-c", probeScript, "sh", strconv.Itoa(seconds)}
	for _, t := range targets {
		cmd = append(cmd, t.Host, strconv.Itoa(t.Port))
	}
	id, err := p.rt.CreateContainer(ctx, &runtime.ContainerConfig{
		Name:    fmt.Sprintf("torresmo-probe-%s-%d", clusterName, time.Now().UnixNano()),
		Image:   ProbeImage,
		Command: cmd,
		Labels: map[string]string{
			"torresmo.dev/managed": "true",
			"torresmo.dev/cluster": clusterName,
			"torresmo.dev/probe":   "true",
		},
		Networks: []string{NetworkName(clusterName)},
	})
	if err != nil {
		return fmt.Errorf("creating probe: %w", err)
	}
	defer func() { _ = p.rt.RemoveContainer(context.Background(), id, true) }()
	if err := p.rt.StartContainer(ctx, id); err != nil {
		return fmt.Errorf("starting probe: %w", err)
	}

	// The script enforces the timeout; the margin covers container start-up.
	deadline := time.Now().Add(timeout + 15*time.Second)
	for {
		detail, err := p.rt.InspectContainer(ctx, id)
		if err != nil {
			return fmt.Errorf("inspecting probe: %w", err)
		}
		if detail.State == "exited" || detail.State == "dead" {
			switch code := detail.ExitCode; {
			case code == 0:
				return nil
			case code >= 10 && code-10 < len(targets):
				return fmt.Errorf("%s did not accept connections within %s", targets[code-10], timeout)
			default:
				return fmt.Errorf("probe failed with exit code %d", code)
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("probe did not finish within %s", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(p.poll):
		}
	}
}
