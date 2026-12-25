package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/torresmo-dev/torresmo/internal/network"
	"github.com/torresmo-dev/torresmo/internal/storage"
)

// WaitServiceReady waits until every port of a service accepts TCP
// connections at the service's name, as in-cluster clients reach it. It
// probes from inside the environment network, so it also proves the name
// resolves. A server that is still initializing is not ready: Postgres, for
// one, only listens on TCP once its init scripts are done.
func (o *Orchestrator) WaitServiceReady(ctx context.Context, clusterName, namespace, service string, timeout time.Duration) error {
	svc, err := o.store.GetService(ctx, clusterName, namespace, service)
	if err != nil {
		return fmt.Errorf("service %q: %w", service, ErrNotFound)
	}
	var ports []struct {
		Port       int `json:"port"`
		TargetPort int `json:"targetPort"`
	}
	_ = json.Unmarshal([]byte(svc.Ports), &ports)
	var targets []network.Endpoint
	for _, p := range ports {
		port := p.Port // what clients connect to, even when remapped
		if port == 0 {
			port = p.TargetPort
		}
		targets = append(targets, network.Endpoint{Host: svc.Name + "." + svc.Namespace, Port: port})
	}
	return network.NewProber(o.runtime).WaitTCP(ctx, clusterName, targets, timeout)
}

// ServicePod returns the pod backing a service, preferring a running one.
func (o *Orchestrator) ServicePod(ctx context.Context, clusterName, namespace, service string) (*storage.PodRecord, error) {
	svc, err := o.store.GetService(ctx, clusterName, namespace, service)
	if err != nil {
		return nil, fmt.Errorf("service %q: %w", service, ErrNotFound)
	}
	pods, err := o.ListPods(ctx, clusterName, namespace)
	if err != nil {
		return nil, err
	}
	pod := network.SelectServicePod(svc, pods)
	if pod == nil {
		return nil, fmt.Errorf("service %q has no backing pod", service)
	}
	return pod, nil
}
