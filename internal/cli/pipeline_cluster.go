package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/torresmo-dev/torresmo/internal/addon"
	"github.com/torresmo-dev/torresmo/internal/network"
	"github.com/torresmo-dev/torresmo/internal/pipeline"
	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/storage"
)

// addonReadyTimeout bounds how long a target waits for its addons to accept connections.
const addonReadyTimeout = 90 * time.Second

// pipelineCluster provides a cluster to pipeline targets that declare
// needs_cluster or addons. It uses the requested cluster, or the active one;
// when there is none it creates an ephemeral cluster, removed by Cleanup
// unless keep is set.
type pipelineCluster struct {
	requested string
	keep      bool

	mu        sync.Mutex
	name      string
	ephemeral bool
}

var _ pipeline.ClusterProvider = (*pipelineCluster)(nil)

func (p *pipelineCluster) Prepare(ctx context.Context, addons []string) (*pipeline.ClusterEnv, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.name == "" {
		if err := p.resolve(ctx); err != nil {
			return nil, err
		}
	}
	if err := ensureAddons(ctx, p.name, addons); err != nil {
		return nil, err
	}

	_, store, err := initDeps()
	if err != nil {
		return nil, err
	}
	services, err := store.ListServices(ctx, p.name, "")
	if err != nil {
		return nil, err
	}
	return &pipeline.ClusterEnv{Network: "torresmo-" + p.name, Hosts: serviceHosts(services)}, nil
}

func (p *pipelineCluster) resolve(ctx context.Context) error {
	mgr, _, err := initDeps()
	if err != nil {
		return err
	}
	if p.requested != "" {
		if _, err := mgr.GetCluster(ctx, p.requested); err != nil {
			return fmt.Errorf("cluster %q not found", p.requested)
		}
		p.name = p.requested
		return nil
	}
	if name, err := resolveCluster(""); err == nil {
		if _, err := mgr.GetCluster(ctx, name); err == nil {
			p.name = name
			fmt.Printf("Using cluster %q\n", name)
			return nil
		}
	}

	name := fmt.Sprintf("pipeline-%d", time.Now().UnixNano()%1_000_000)
	fmt.Printf("No cluster available, creating ephemeral cluster %q...\n", name)
	if err := mgr.CreateCluster(ctx, name, 1, "", ""); err != nil {
		return fmt.Errorf("creating ephemeral cluster: %w", err)
	}
	p.name, p.ephemeral = name, true
	return nil
}

// Cleanup removes the ephemeral cluster, if one was created and not kept.
func (p *pipelineCluster) Cleanup() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.ephemeral {
		return
	}
	if p.keep {
		fmt.Printf("Kept ephemeral cluster %q (remove it with: torresmo delete cluster %s)\n", p.name, p.name)
		return
	}
	mgr, _, err := initDeps()
	if err != nil {
		return
	}
	if err := mgr.DeleteCluster(context.Background(), p.name); err != nil {
		fmt.Printf("⚠ Could not delete ephemeral cluster %q: %v\n", p.name, err)
		return
	}
	fmt.Printf("Deleted ephemeral cluster %q\n", p.name)
}

// ensureAddons installs the addons that are not running yet in the default
// namespace, then waits until every one of them accepts connections.
func ensureAddons(ctx context.Context, clusterName string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	registry, err := getAddonRegistry()
	if err != nil {
		return err
	}
	_, store, err := initDeps()
	if err != nil {
		return err
	}
	for _, name := range names {
		if rec, err := store.GetAddon(ctx, clusterName, "default", name); err == nil && rec.Phase == "Running" {
			continue
		}
		fmt.Printf("Installing addon %q in cluster %q...\n", name, clusterName)
		if err := registry.Install(ctx, name, addon.InstallOptions{ClusterName: clusterName, Namespace: "default"}); err != nil {
			return err
		}
	}
	for _, name := range names {
		if err := waitAddonReady(ctx, store, clusterName, name); err != nil {
			return err
		}
	}
	return nil
}

// waitAddonReady waits until every port of the addon's service accepts TCP
// connections on the node serving it.
func waitAddonReady(ctx context.Context, store storage.Store, clusterName, name string) error {
	svc, err := store.GetService(ctx, clusterName, "default", name)
	if err != nil {
		return nil // addons without a service have nothing to wait for
	}
	o, err := getOrchestrator()
	if err != nil {
		return err
	}
	rt, err := getRuntime()
	if err != nil {
		return err
	}
	pods, err := o.ListPods(ctx, clusterName, "default")
	if err != nil {
		return err
	}
	pod := network.SelectServicePod(svc, pods)
	if pod == nil {
		return fmt.Errorf("addon %q has no running pod", name)
	}
	isDinD, nodeID := o.IsDinDPod(pod)
	if !isDinD || nodeID == "" {
		return nil // pods on the cluster network have no node-local check
	}

	var ports []struct {
		TargetPort int `json:"targetPort"`
	}
	_ = json.Unmarshal([]byte(svc.Ports), &ports)

	// Probe the container itself: the node's published port is served by a
	// proxy that accepts connections before the process inside listens.
	target := pod.PodIP
	if target == "" {
		target = "127.0.0.1"
	}

	deadline := time.Now().Add(addonReadyTimeout)
	for _, p := range ports {
		for {
			res, err := rt.ExecInContainer(ctx, nodeID,
				[]string{"nc", "-z", "-w", "1", target, strconv.Itoa(p.TargetPort)}, runtime.ExecOptions{})
			if err == nil && res != nil && res.ExitCode == 0 {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("addon %q did not accept connections on port %d within %s", name, p.TargetPort, addonReadyTimeout)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
	}
	return nil
}

// serviceHosts renders "name:ip" entries for every resolvable service, using
// the same names pods get: <svc>.<ns>, <svc>.<ns>.svc, <svc>.<ns>.svc.torresmo.local,
// and the short <svc> for the default namespace, where pipeline targets live.
func serviceHosts(services []storage.ServiceRecord) []string {
	var hosts []string
	for _, s := range services {
		if s.ClusterIP == "" {
			continue
		}
		names := []string{
			s.Name + "." + s.Namespace,
			s.Name + "." + s.Namespace + ".svc",
			s.Name + "." + s.Namespace + ".svc.torresmo.local",
		}
		if s.Namespace == "default" {
			names = append(names, s.Name)
		}
		for _, n := range names {
			hosts = append(hosts, n+":"+s.ClusterIP)
		}
	}
	sort.Strings(hosts)
	return hosts
}
