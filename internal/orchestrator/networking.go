package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/torresmo-dev/torresmo/internal/cluster"
	"github.com/torresmo-dev/torresmo/internal/network"
	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/storage"
)

// LocalNode is the node every pod reports: pods are containers on the host
// runtime, not inside cluster nodes.
const LocalNode = cluster.LocalNode

// ensureNamespaceNetwork returns the namespace's network, creating it on first
// use. Its subnet comes from the upper half of the cluster's pod CIDR (see
// network.SplitPodCIDR); when none is free, or the cluster's block is too
// small to split, the runtime picks one.
func (o *Orchestrator) ensureNamespaceNetwork(ctx context.Context, clusterName, namespace string) (string, error) {
	name := network.NamespaceNetworkName(clusterName, namespace)
	clusterNets, err := o.runtime.ListNetworks(ctx, map[string]string{"torresmo.dev/cluster": clusterName})
	if err != nil {
		return "", fmt.Errorf("listing networks of cluster %q: %w", clusterName, err)
	}
	used := map[string]bool{}
	for _, n := range clusterNets {
		if n.Name == name {
			return name, nil
		}
		used[n.Subnet] = true
	}

	var candidates []string
	if cl, err := o.store.GetCluster(ctx, clusterName); err == nil {
		_, candidates, _ = network.SplitPodCIDR(cl.PodCIDR)
	}
	labels := map[string]string{
		"torresmo.dev/managed":   "true",
		"torresmo.dev/cluster":   clusterName,
		"torresmo.dev/namespace": namespace,
		network.LabelNetworkRole: network.RoleNamespace,
	}
	create := func(subnet string) error {
		_, err := o.runtime.CreateNetwork(ctx, name, runtime.NetworkOptions{Driver: "bridge", Subnet: subnet, Labels: labels})
		if err != nil && network.IsAlreadyExists(err) {
			return nil // created concurrently by another command
		}
		return err
	}
	for _, subnet := range candidates {
		if used[subnet] {
			continue
		}
		err := create(subnet)
		if err == nil {
			return name, nil
		}
		if !network.IsSubnetOverlap(err) {
			return "", fmt.Errorf("creating network for namespace %q: %w", namespace, err)
		}
	}
	if err := create(""); err != nil {
		return "", fmt.Errorf("creating network for namespace %q: %w", namespace, err)
	}
	return name, nil
}

// removeNamespaceNetwork removes a namespace's network; a missing one is fine.
func (o *Orchestrator) removeNamespaceNetwork(ctx context.Context, clusterName, namespace string) error {
	name := network.NamespaceNetworkName(clusterName, namespace)
	if err := o.runtime.RemoveNetwork(ctx, name); err != nil && !isNotFound(err.Error()) {
		return fmt.Errorf("removing network of namespace %q: %w", namespace, err)
	}
	return nil
}

// podEndpoints returns a pod's attachments: on the environment network it is
// <pod>.<ns> plus the qualified names of every service selecting it; on its
// namespace network, the short names. Services served by a relay (see
// needsRelay) give their pods only the relay's backend name instead.
func (o *Orchestrator) podEndpoints(ctx context.Context, clusterName, namespace, podName string, labels map[string]string) map[string]runtime.EndpointOptions {
	env := []string{podName + "." + namespace}
	short := []string{podName}
	if services, err := o.store.ListServices(ctx, clusterName, namespace); err == nil {
		for i := range services {
			svc := &services[i]
			switch {
			case !network.ServiceSelects(svc, namespace, labels):
			case needsRelay(svc):
				env = append(env, network.EndpointsName(svc.Name, namespace))
			default:
				env = append(env, network.ServiceNames(svc.Name, namespace)...)
				short = append(short, svc.Name)
			}
		}
	}
	slices.Sort(env)
	slices.Sort(short)
	return map[string]runtime.EndpointOptions{
		network.NetworkName(clusterName):                     {Aliases: slices.Compact(env)},
		network.NamespaceNetworkName(clusterName, namespace): {Aliases: slices.Compact(short)},
	}
}

// syncServiceAliases brings the aliases of every pod in a namespace in line
// with the services that select it, after a service was applied or deleted.
// A pod whose aliases changed is detached and re-attached to the network,
// keeping its IP on the environment network; its process keeps running.
func (o *Orchestrator) syncServiceAliases(ctx context.Context, clusterName, namespace string) {
	pods, err := o.store.ListPods(ctx, clusterName, namespace)
	if err != nil {
		return
	}
	envNet := network.NetworkName(clusterName)
	for i := range pods {
		pod := &pods[i]
		if pod.ContainerID == "" {
			continue
		}
		detail, err := o.runtime.InspectContainer(ctx, pod.ContainerID)
		if err != nil {
			continue
		}
		var labels map[string]string
		_ = json.Unmarshal([]byte(pod.Labels), &labels)
		for net, want := range o.podEndpoints(ctx, clusterName, namespace, pod.Name, labels) {
			current, attached := detail.NetworkSettings.Networks[net]
			if attached && sameAliases(current.Aliases, want.Aliases, detail.ID) {
				continue
			}
			if net == envNet {
				want.IP = current.IPAddress // keep the address services and forwards point at
			}
			if attached {
				if err := o.runtime.DisconnectNetwork(ctx, net, pod.ContainerID); err != nil {
					o.aliasUpdateFailed(ctx, pod, net, err)
					continue
				}
			}
			if err := o.runtime.ConnectNetwork(ctx, net, pod.ContainerID, want); err != nil {
				o.aliasUpdateFailed(ctx, pod, net, err)
			}
		}
	}
}

func (o *Orchestrator) aliasUpdateFailed(ctx context.Context, pod *storage.PodRecord, net string, err error) {
	o.emitEvent(ctx, pod.ClusterName, pod.Namespace, "Pod", pod.Name, "Warning", "ServiceNamesNotUpdated",
		fmt.Sprintf("could not update the service names of the pod on network %s: %v", net, err))
}

// sameAliases compares alias sets. Older daemons add the container's short ID
// to its aliases, so that entry is ignored.
func sameAliases(current, want []string, containerID string) bool {
	shortID := containerID
	if len(shortID) > 12 {
		shortID = shortID[:12]
	}
	got := slices.DeleteFunc(slices.Clone(current), func(a string) bool { return a == shortID })
	slices.Sort(got)
	return slices.Equal(slices.Compact(got), want)
}

// refreshServiceEndpoints records, as each service's ClusterIP, the address
// serving its names: its relay, or else the pod backing it (preferring a
// running one), or none. In-cluster clients don't use it (they resolve the
// service name); it is shown by `get services` and used for clients outside
// the namespace networks, such as pipeline steps.
func (o *Orchestrator) refreshServiceEndpoints(ctx context.Context, clusterName string) {
	services, err := o.store.ListServices(ctx, clusterName, "")
	if err != nil {
		return
	}
	pods, err := o.store.ListPods(ctx, clusterName, "")
	if err != nil {
		return
	}
	var relays map[string]string
	now := time.Now().Unix()
	for i := range services {
		svc := &services[i]
		ip := ""
		if needsRelay(svc) {
			if relays == nil {
				relays = o.relayIPs(ctx, clusterName)
			}
			ip = relays[svc.Namespace+"/"+svc.Name]
		} else if pod := network.SelectServicePod(svc, pods); pod != nil {
			ip = pod.PodIP
		}
		if svc.ClusterIP != ip {
			svc.ClusterIP = ip
			svc.UpdatedAt = now
			_ = o.store.SaveService(ctx, svc)
		}
	}
}

func isNotFound(msg string) bool {
	return isNoSuchContainer(msg)
}
