package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/torresmo-dev/torresmo/internal/network"
	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/storage"
)

// labelRelaySpec records what a relay forwards, to tell whether it is current.
const labelRelaySpec = "torresmo.dev/relay-spec"

type servicePort struct {
	Port       int    `json:"port"`
	TargetPort int    `json:"targetPort"`
	Protocol   string `json:"protocol"`
}

func servicePorts(svc *storage.ServiceRecord) []servicePort {
	var ports []servicePort
	_ = json.Unmarshal([]byte(svc.Ports), &ports)
	return ports
}

func (p servicePort) target() int {
	if p.TargetPort == 0 {
		return p.Port
	}
	return p.TargetPort
}

func (p servicePort) udp() bool { return strings.EqualFold(p.Protocol, "udp") }

// needsRelay reports whether a service maps a port to a different target
// port. Network aliases cannot remap ports, so such a service is served by a
// relay that owns its names and forwards to its pods.
func needsRelay(svc *storage.ServiceRecord) bool {
	for _, p := range servicePorts(svc) {
		if !p.udp() && p.target() != p.Port {
			return true
		}
	}
	return false
}

// relaySpecs returns the relay's "port=backend:targetPort" arguments, and the
// UDP ports it cannot serve.
func relaySpecs(svc *storage.ServiceRecord) (specs []string, udp []servicePort) {
	backend := network.EndpointsName(svc.Name, svc.Namespace)
	for _, p := range servicePorts(svc) {
		if p.udp() {
			udp = append(udp, p)
			continue
		}
		specs = append(specs, strconv.Itoa(p.Port)+"="+backend+":"+strconv.Itoa(p.target()))
	}
	return specs, udp
}

// syncServiceRelay creates, replaces or removes a service's relay so it
// matches the service's ports.
func (o *Orchestrator) syncServiceRelay(ctx context.Context, clusterName string, svc *storage.ServiceRecord) error {
	if !needsRelay(svc) {
		return o.removeServiceRelay(ctx, clusterName, svc.Namespace, svc.Name)
	}
	specs, udp := relaySpecs(svc)
	spec := strings.Join(specs, ",")

	existing, err := o.serviceRelays(ctx, clusterName, svc.Namespace, svc.Name)
	if err != nil {
		return err
	}
	for _, c := range existing {
		if c.State == "running" && c.Labels[labelRelaySpec] == spec && len(existing) == 1 {
			return nil
		}
	}
	if err := o.removeServiceRelay(ctx, clusterName, svc.Namespace, svc.Name); err != nil {
		return err
	}

	nsNet, err := o.ensureNamespaceNetwork(ctx, clusterName, svc.Namespace)
	if err != nil {
		return err
	}
	if ok, _ := o.runtime.ImageExists(ctx, network.RelayImage); !ok {
		if err := o.runtime.PullImage(ctx, network.RelayImage); err != nil {
			return fmt.Errorf("pulling %s (required for services whose port differs from targetPort): %w", network.RelayImage, err)
		}
	}
	envNet := network.NetworkName(clusterName)
	id, err := o.runtime.CreateContainer(ctx, &runtime.ContainerConfig{
		Name:       network.RelayContainerName(clusterName, svc.Namespace, svc.Name),
		Image:      network.RelayImage,
		Entrypoint: network.RelayEntrypoint(),
		Command:    specs,
		Labels: map[string]string{
			"torresmo.dev/managed":    "true",
			"torresmo.dev/cluster":    clusterName,
			"torresmo.dev/namespace":  svc.Namespace,
			network.LabelServiceRelay: svc.Name,
			labelRelaySpec:            spec,
		},
		Networks: []string{envNet, nsNet},
		Endpoints: map[string]runtime.EndpointOptions{
			envNet: {Aliases: network.ServiceNames(svc.Name, svc.Namespace)},
			nsNet:  {Aliases: []string{svc.Name}},
		},
	})
	if err != nil {
		return fmt.Errorf("creating the port relay of service %q: %w", svc.Name, err)
	}
	if err := o.runtime.StartContainer(ctx, id); err != nil {
		_ = o.runtime.RemoveContainer(context.Background(), id, true)
		return fmt.Errorf("starting the port relay of service %q: %w", svc.Name, err)
	}
	for _, p := range udp {
		o.emitEvent(ctx, clusterName, svc.Namespace, "Service", svc.Name, "Warning", "UDPPortNotServed",
			fmt.Sprintf("UDP port %d is not served: services that remap a port are served by a TCP relay", p.Port))
	}
	return nil
}

// serviceRelays lists the relay containers of a service.
func (o *Orchestrator) serviceRelays(ctx context.Context, clusterName, namespace, service string) ([]runtime.Container, error) {
	cs, err := o.runtime.ListContainers(ctx, map[string]string{
		"torresmo.dev/cluster":    clusterName,
		"torresmo.dev/namespace":  namespace,
		network.LabelServiceRelay: service,
	})
	if err != nil {
		return nil, fmt.Errorf("listing the port relay of service %q: %w", service, err)
	}
	return cs, nil
}

func (o *Orchestrator) removeServiceRelay(ctx context.Context, clusterName, namespace, service string) error {
	relays, err := o.serviceRelays(ctx, clusterName, namespace, service)
	if err != nil {
		return err
	}
	for _, c := range relays {
		if err := o.runtime.RemoveContainer(ctx, c.ID, true); err != nil && !isNoSuchContainer(err.Error()) {
			return fmt.Errorf("removing the port relay of service %q: %w", service, err)
		}
	}
	return nil
}

// removeNamespaceRelays removes the relays of every service in a namespace.
func (o *Orchestrator) removeNamespaceRelays(ctx context.Context, clusterName, namespace string) error {
	cs, err := o.runtime.ListContainers(ctx, map[string]string{"torresmo.dev/cluster": clusterName, "torresmo.dev/namespace": namespace})
	if err != nil {
		return err
	}
	for _, c := range cs {
		if c.Labels[network.LabelServiceRelay] == "" {
			continue
		}
		if err := o.runtime.RemoveContainer(ctx, c.ID, true); err != nil && !isNoSuchContainer(err.Error()) {
			return fmt.Errorf("removing the port relay of service %q: %w", c.Labels[network.LabelServiceRelay], err)
		}
	}
	return nil
}

// relayIPs returns the environment-network IP of each relay of a cluster,
// keyed by "<namespace>/<service>".
func (o *Orchestrator) relayIPs(ctx context.Context, clusterName string) map[string]string {
	ips := map[string]string{}
	cs, err := o.runtime.ListContainers(ctx, map[string]string{"torresmo.dev/cluster": clusterName})
	if err != nil {
		return ips
	}
	for _, c := range cs {
		svc := c.Labels[network.LabelServiceRelay]
		if svc == "" {
			continue
		}
		if d, err := o.runtime.InspectContainer(ctx, c.ID); err == nil {
			ips[c.Labels["torresmo.dev/namespace"]+"/"+svc] = d.NetworkSettings.Networks[network.NetworkName(clusterName)].IPAddress
		}
	}
	return ips
}
