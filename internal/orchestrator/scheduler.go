package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/torresmo-dev/torresmo/internal/storage"
)

// Scheduler assigns pods to nodes.
type Scheduler struct {
	store storage.Store
}

func NewScheduler(store storage.Store) *Scheduler {
	return &Scheduler{store: store}
}

// PickNode selects a running node for a pod that publishes the given ports.
//
// A pod publishes its ports on its node, so nodes where an active pod already
// uses one of them are skipped. Worker nodes are preferred; other running
// nodes (the control plane) are used only when no worker fits. Within a tier,
// the node running the fewest active pods wins, ties broken by node name.
// Placement is derived from stored pods, so it is consistent across separate
// CLI invocations.
func (s *Scheduler) PickNode(ctx context.Context, clusterName string, ports []int) (*storage.NodeRecord, error) {
	nodes, err := s.store.ListNodes(ctx, clusterName)
	if err != nil {
		return nil, err
	}

	var workers, others []storage.NodeRecord
	for _, n := range nodes {
		switch {
		case n.Phase != "Running":
		case n.Role == "worker":
			workers = append(workers, n)
		default:
			others = append(others, n)
		}
	}
	if len(workers)+len(others) == 0 {
		return nil, fmt.Errorf("no running nodes available in cluster %q", clusterName)
	}

	pods, err := s.store.ListPods(ctx, clusterName, "")
	if err != nil {
		return nil, err
	}
	load := map[string]int{}
	used := map[string]map[int]bool{}
	for _, p := range pods {
		if p.Phase == "Succeeded" || p.Phase == "Failed" {
			continue // exited containers hold no ports
		}
		load[p.Node]++
		for _, port := range declaredPorts(p.Ports) {
			if used[p.Node] == nil {
				used[p.Node] = map[int]bool{}
			}
			used[p.Node][port] = true
		}
	}

	fitting := func(tier []storage.NodeRecord) []storage.NodeRecord {
		var fit []storage.NodeRecord
		for _, n := range tier {
			if !conflicts(used[n.Name], ports) {
				fit = append(fit, n)
			}
		}
		return fit
	}
	fit := fitting(workers)
	if len(fit) == 0 {
		fit = fitting(others)
	}
	if len(fit) == 0 {
		return nil, fmt.Errorf("no node can run the pod: port(s) %s already in use on every node; "+
			"remove the pod using them or add nodes", joinPorts(ports))
	}

	sort.SliceStable(fit, func(i, j int) bool {
		if load[fit[i].Name] != load[fit[j].Name] {
			return load[fit[i].Name] < load[fit[j].Name]
		}
		return fit[i].Name < fit[j].Name
	})
	return &fit[0], nil
}

func declaredPorts(portsJSON string) []int {
	var specs []struct {
		ContainerPort int `json:"containerPort"`
	}
	_ = json.Unmarshal([]byte(portsJSON), &specs)
	out := make([]int, 0, len(specs))
	for _, s := range specs {
		if s.ContainerPort > 0 {
			out = append(out, s.ContainerPort)
		}
	}
	return out
}

func conflicts(used map[int]bool, ports []int) bool {
	for _, p := range ports {
		if used[p] {
			return true
		}
	}
	return false
}

func joinPorts(ports []int) string {
	s := make([]string, len(ports))
	for i, p := range ports {
		s[i] = strconv.Itoa(p)
	}
	return strings.Join(s, ", ")
}
