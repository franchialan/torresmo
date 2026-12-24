package cli

import (
	"context"
	"fmt"

	"github.com/torresmo-dev/torresmo/internal/network"
	"github.com/torresmo-dev/torresmo/internal/storage"
)

// hostForwarder bundles what is needed to expose cluster endpoints on the host.
type hostForwarder struct {
	fw      *network.Forwarder
	store   storage.Store
	cluster string
}

func newHostForwarder(clusterName string) (*hostForwarder, error) {
	_, store, err := initDeps()
	if err != nil {
		return nil, err
	}
	rt, err := getRuntime()
	if err != nil {
		return nil, err
	}
	return &hostForwarder{fw: network.NewForwarder(rt), store: store, cluster: clusterName}, nil
}

// pod forwards 127.0.0.1:localPort (0 = any free port) to a port of a pod.
func (h *hostForwarder) pod(ctx context.Context, namespace, podName string, port, localPort int) (*network.ActiveForward, error) {
	pod, err := h.store.GetPod(ctx, h.cluster, namespace, podName)
	if err != nil {
		return nil, fmt.Errorf("failed to find pod %q: %w", podName, err)
	}
	ep, err := network.PodEndpoint(ctx, h.store, pod, port)
	if err != nil {
		return nil, err
	}
	return h.fw.Start(ctx, h.cluster, localPort, ep)
}

// service forwards 127.0.0.1:localPort to targetPort of a pod backing the service.
func (h *hostForwarder) service(ctx context.Context, svc *storage.ServiceRecord, targetPort, localPort int) (*network.ActiveForward, error) {
	pods, err := h.store.ListPods(ctx, h.cluster, svc.Namespace)
	if err != nil {
		return nil, fmt.Errorf("listing pods for service %q: %w", svc.Name, err)
	}
	pod := network.SelectServicePod(svc, pods)
	if pod == nil {
		return nil, fmt.Errorf("service %q has no backing pod", svc.Name)
	}
	ep, err := network.PodEndpoint(ctx, h.store, pod, targetPort)
	if err != nil {
		return nil, err
	}
	return h.fw.Start(ctx, h.cluster, localPort, ep)
}

// stop removes a forward. It uses a fresh context so cleanup still runs after
// the command context has been cancelled (e.g. by Ctrl+C).
func (h *hostForwarder) stop(fw *network.ActiveForward) {
	_ = h.fw.Stop(context.Background(), fw)
}
