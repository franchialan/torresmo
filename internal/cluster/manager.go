package cluster

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/torresmo-dev/torresmo/internal/network"
	"github.com/torresmo-dev/torresmo/internal/profile"
	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/storage"
)

var clusterNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ClusterInfo is a read-only view of a cluster.
type ClusterInfo struct {
	Name       string
	Runtime    string
	Profile    string
	Phase      string
	Nodes      int
	ReadyNodes int
	PodCIDR    string
	CreatedAt  time.Time
}

// NodeInfo is a read-only view of a node.
type NodeInfo struct {
	Name        string
	ClusterName string
	Role        string
	ContainerID string
	Address     string
	Phase       string
	CreatedAt   time.Time
}

// Manager orchestrates cluster lifecycle operations.
type Manager struct {
	runtime runtime.ContainerRuntime
	store   storage.Store
}

// NewManager creates a new cluster manager.
func NewManager(rt runtime.ContainerRuntime, store storage.Store) *Manager {
	return &Manager{
		runtime: rt,
		store:   store,
	}
}

func validateClusterName(name string) error {
	if !clusterNameRe.MatchString(name) {
		return fmt.Errorf("invalid cluster name %q: must match [a-z0-9][a-z0-9-]{0,61}[a-z0-9]", name)
	}
	return nil
}

// LocalNode is the single node every cluster reports: pods are containers on
// the host runtime, not inside cluster nodes.
const LocalNode = "local"

// CreateCluster creates a cluster: its environment network and its record.
// Pods are created later, as containers on the host runtime; the profile sets
// their CPU and memory limits.
func (m *Manager) CreateCluster(ctx context.Context, name, profileName, podCIDR string) error {
	if err := validateClusterName(name); err != nil {
		return err
	}

	if _, err := m.store.GetCluster(ctx, name); err == nil {
		return fmt.Errorf("cluster %q already exists", name)
	}

	if profileName == "" {
		profileName = profile.Default()
	}
	if _, err := profile.Get(profileName); err != nil {
		return err
	}

	rtInfo, err := m.runtime.Info(ctx)
	if err != nil {
		return fmt.Errorf("failed to query runtime: %w", err)
	}

	// The network decides the pod CIDR, so it is created before anything is recorded.
	networkName := network.NetworkName(name)
	podCIDR, err = m.createClusterNetwork(ctx, name, networkName, podCIDR)
	if err != nil {
		return err
	}

	now := time.Now().Unix()
	if err := m.store.SaveCluster(ctx, &storage.ClusterRecord{
		Name:       name,
		Runtime:    rtInfo.Name,
		Profile:    profileName,
		Phase:      "Running",
		NodeCount:  1,
		ReadyNodes: 1,
		PodCIDR:    podCIDR,
		CreatedAt:  now,
		UpdatedAt:  now,
	}); err != nil {
		m.rollbackCluster(name, networkName)
		return fmt.Errorf("failed to save cluster: %w", err)
	}
	return nil
}

// IsLegacy reports whether a cluster was created by Torresmo before v0.9,
// whose pods ran inside Docker-in-Docker nodes: only those have node records.
func (m *Manager) IsLegacy(ctx context.Context, name string) (bool, error) {
	nodes, err := m.store.ListNodes(ctx, name)
	if err != nil {
		return false, err
	}
	return len(nodes) > 0, nil
}

// createClusterNetwork creates the cluster's environment network and returns
// the cluster's pod CIDR. An explicit CIDR is used as is; otherwise the first
// free /16 from 10.244.0.0 to 10.254.0.0 is taken, skipping ranges used by
// other clusters or by other networks of the container runtime. The
// environment network gets the lower half of the block; namespace networks
// are carved from the upper half (see network.SplitPodCIDR).
func (m *Manager) createClusterNetwork(ctx context.Context, clusterName, networkName, requested string) (string, error) {
	create := func(cidr string) error {
		envSubnet, _, err := network.SplitPodCIDR(cidr)
		if err != nil {
			return err
		}
		_, err = m.runtime.CreateNetwork(ctx, networkName, runtime.NetworkOptions{
			Driver: "bridge",
			Subnet: envSubnet,
			Labels: map[string]string{
				"torresmo.dev/managed":   "true",
				"torresmo.dev/cluster":   clusterName,
				network.LabelNetworkRole: network.RoleEnvironment,
			},
		})
		return err
	}

	if requested != "" {
		if err := create(requested); err != nil {
			if network.IsSubnetOverlap(err) {
				return "", fmt.Errorf("pod CIDR %s overlaps an existing network (another cluster?); "+
					"choose a different --pod-cidr / networking.podCIDR, or omit it to pick a free range", requested)
			}
			return "", fmt.Errorf("failed to create network: %w", err)
		}
		return requested, nil
	}

	used := map[string]bool{}
	if clusters, err := m.store.ListClusters(ctx); err == nil {
		for _, c := range clusters {
			used[c.PodCIDR] = true
		}
	}
	for octet := 244; octet <= 254; octet++ {
		cidr := fmt.Sprintf("10.%d.0.0/16", octet)
		if used[cidr] {
			continue
		}
		err := create(cidr)
		if err == nil {
			return cidr, nil
		}
		if !network.IsSubnetOverlap(err) {
			return "", fmt.Errorf("failed to create network: %w", err)
		}
	}
	return "", fmt.Errorf("no free pod CIDR between 10.244.0.0/16 and 10.254.0.0/16; pass --pod-cidr")
}

// rollbackCluster removes the containers, network and record of a cluster
// whose creation failed. It uses a fresh context so it runs even if the
// creation was cancelled.
func (m *Manager) rollbackCluster(name, networkName string) {
	ctx := context.Background()
	if containers, err := m.runtime.ListContainers(ctx, map[string]string{
		"torresmo.dev/managed": "true",
		"torresmo.dev/cluster": name,
	}); err == nil {
		for _, c := range containers {
			_ = m.runtime.RemoveContainer(ctx, c.ID, true)
		}
	}
	m.removeClusterResources(ctx, name, networkName)
	_ = m.store.DeleteCluster(ctx, name)
}

// removeClusterResources removes a cluster's networks (environment and
// namespaces) and volumes, once its containers are gone. The environment
// network is also removed by name, for clusters whose networks predate labels.
func (m *Manager) removeClusterResources(ctx context.Context, name, networkName string) {
	owned := map[string]string{"torresmo.dev/managed": "true", "torresmo.dev/cluster": name}
	if nets, err := m.runtime.ListNetworks(ctx, owned); err == nil {
		for _, n := range nets {
			if n.Name != networkName {
				_ = m.runtime.RemoveNetwork(ctx, n.Name)
			}
		}
	}
	_ = m.runtime.RemoveNetwork(ctx, networkName)
	if vols, err := m.runtime.ListVolumes(ctx, owned); err == nil {
		for _, v := range vols {
			_ = m.runtime.RemoveVolume(ctx, v.Name)
		}
	}
}

// DeleteCluster tears down a cluster and removes it from storage.
func (m *Manager) DeleteCluster(ctx context.Context, name string) error {
	if _, err := m.store.GetCluster(ctx, name); err != nil {
		return fmt.Errorf("cluster %q not found: %w", name, err)
	}

	// Remove every container of the cluster: pods, relays and forwarders (and
	// the nodes of a cluster created before v0.9).
	containers, err := m.runtime.ListContainers(ctx, map[string]string{
		"torresmo.dev/managed": "true",
		"torresmo.dev/cluster": name,
	})
	if err == nil {
		// Removed without a graceful stop: the whole environment goes away,
		// volumes included, so there is nothing to shut down cleanly for.
		for _, c := range containers {
			_ = m.runtime.RemoveContainer(ctx, c.ID, true)
		}
	}

	m.removeClusterResources(ctx, name, network.NetworkName(name))

	if err := m.store.DeleteCluster(ctx, name); err != nil {
		return fmt.Errorf("failed to delete cluster from storage: %w", err)
	}

	return nil
}

// GetCluster returns information about a cluster.
func (m *Manager) GetCluster(ctx context.Context, name string) (*ClusterInfo, error) {
	rec, err := m.store.GetCluster(ctx, name)
	if err != nil {
		return nil, err
	}
	return clusterInfoFromRecord(rec), nil
}

// ListClusters returns all clusters.
func (m *Manager) ListClusters(ctx context.Context) ([]ClusterInfo, error) {
	records, err := m.store.ListClusters(ctx)
	if err != nil {
		return nil, err
	}
	infos := make([]ClusterInfo, len(records))
	for i, rec := range records {
		infos[i] = *clusterInfoFromRecord(&rec)
	}
	return infos, nil
}

// GetNodes returns the cluster's single virtual node, LocalNode.
func (m *Manager) GetNodes(ctx context.Context, clusterName string) ([]NodeInfo, error) {
	rec, err := m.store.GetCluster(ctx, clusterName)
	if err != nil {
		return nil, err
	}
	return []NodeInfo{{
		Name:        LocalNode,
		ClusterName: clusterName,
		Role:        LocalNode,
		Phase:       rec.Phase,
		CreatedAt:   time.Unix(rec.CreatedAt, 0),
	}}, nil
}

func clusterInfoFromRecord(rec *storage.ClusterRecord) *ClusterInfo {
	return &ClusterInfo{
		Name:       rec.Name,
		Runtime:    rec.Runtime,
		Profile:    rec.Profile,
		Phase:      rec.Phase,
		Nodes:      rec.NodeCount,
		ReadyNodes: rec.ReadyNodes,
		PodCIDR:    rec.PodCIDR,
		CreatedAt:  time.Unix(rec.CreatedAt, 0),
	}
}
