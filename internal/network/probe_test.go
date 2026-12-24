package network

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/torresmo-dev/torresmo/internal/runtime"
)

// exitProbe makes the next probe container exit with code once it has started.
func exitProbe(t *testing.T, rt *runtime.MockRuntime, code int) <-chan *runtime.ContainerConfig {
	t.Helper()
	seen := make(chan *runtime.ContainerConfig, 1)
	go func() {
		for i := 0; i < 200; i++ {
			probes, _ := rt.ListContainers(context.Background(), map[string]string{"torresmo.dev/probe": "true"})
			for _, p := range probes {
				if p.State == "running" {
					seen <- rt.ContainerConfigOf(p.ID)
					rt.SetExited(p.ID, code)
					return
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	return seen
}

func TestWaitTCPSucceedsWhenTheProbeConnects(t *testing.T) {
	rt := runtime.NewMockRuntime()
	p := &Prober{rt: rt, poll: 5 * time.Millisecond}
	seen := exitProbe(t, rt, 0)

	targets := []Endpoint{{Host: "redis.default", Port: 6379}, {Host: "pg.default", Port: 5432}}
	if err := p.WaitTCP(context.Background(), "dev", targets, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	cfg := <-seen
	if !slices.Equal(cfg.Networks, []string{"torresmo-dev"}) {
		t.Errorf("probe networks = %v, want the environment network", cfg.Networks)
	}
	// Targets and timeout are arguments, never part of the script.
	if got := strings.Join(cfg.Command[3:], " "); got != "sh 30 redis.default 6379 pg.default 5432" {
		t.Errorf("probe args = %q", got)
	}
	if rt.ContainerCount() != 0 {
		t.Error("the probe container was not removed")
	}
}

func TestWaitTCPNamesTheTargetThatNeverConnected(t *testing.T) {
	rt := runtime.NewMockRuntime()
	p := &Prober{rt: rt, poll: 5 * time.Millisecond}
	exitProbe(t, rt, 11) // second target

	targets := []Endpoint{{Host: "redis.default", Port: 6379}, {Host: "pg.default", Port: 5432}}
	err := p.WaitTCP(context.Background(), "dev", targets, time.Second)
	if err == nil || !strings.Contains(err.Error(), "pg.default:5432 did not accept connections") {
		t.Fatalf("err = %v, want it to name pg.default:5432", err)
	}
	if rt.ContainerCount() != 0 {
		t.Error("the probe container was not removed")
	}
}

func TestWaitTCPWithoutTargetsDoesNothing(t *testing.T) {
	rt := runtime.NewMockRuntime()
	if err := NewProber(rt).WaitTCP(context.Background(), "dev", nil, time.Second); err != nil || rt.ContainerCount() != 0 {
		t.Errorf("err=%v containers=%d", err, rt.ContainerCount())
	}
}
