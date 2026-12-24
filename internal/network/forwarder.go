package network

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/storage"
)

// ForwarderImage is the image used to bridge host ports into a cluster network.
const ForwarderImage = "alpine/socat:1.8.1.3"

const (
	forwarderListenPort = 10000
	forwarderReadyWait  = 5 * time.Second
	labelForwarder      = "torresmo.dev/forwarder"
	labelLocalPort      = "torresmo.dev/local-port"
)

// Endpoint is an address reachable from inside a cluster network.
type Endpoint struct {
	Host string
	Port int
}

func (e Endpoint) String() string {
	return net.JoinHostPort(e.Host, strconv.Itoa(e.Port))
}

// NodeLookup resolves a node record by name.
type NodeLookup interface {
	GetNode(ctx context.Context, clusterName, nodeName string) (*storage.NodeRecord, error)
}

// PodEndpoint returns the address, reachable from the cluster network, that
// serves the given pod port.
//
// Pods running inside a DinD node are not addressable directly: their IP lives
// on the node's private bridge. Their ports are published on the node, so the
// node address is used instead, which requires the port to be declared on the pod.
func PodEndpoint(ctx context.Context, nodes NodeLookup, pod *storage.PodRecord, port int) (Endpoint, error) {
	if port <= 0 || port > 65535 {
		return Endpoint{}, fmt.Errorf("invalid port %d", port)
	}

	if isDinDPod(pod) {
		exposed := podPorts(pod)
		if !containsInt(exposed, port) {
			if len(exposed) == 0 {
				return Endpoint{}, fmt.Errorf("pod %q does not declare any ports; only declared ports can be forwarded", pod.Name)
			}
			return Endpoint{}, fmt.Errorf("pod %q does not declare port %d (declared: %s)", pod.Name, port, joinInts(exposed))
		}
	}

	host, err := PodHost(ctx, nodes, pod)
	if err != nil {
		return Endpoint{}, err
	}
	return Endpoint{Host: host, Port: port}, nil
}

// PodHost returns the IP, reachable from the cluster network, at which the
// pod's declared ports are served: the node address for DinD pods, the pod IP otherwise.
func PodHost(ctx context.Context, nodes NodeLookup, pod *storage.PodRecord) (string, error) {
	if !isDinDPod(pod) {
		if pod.PodIP == "" {
			return "", fmt.Errorf("pod %q has no IP address (phase: %s)", pod.Name, pod.Phase)
		}
		return pod.PodIP, nil
	}

	node, err := nodes.GetNode(ctx, pod.ClusterName, pod.Node)
	if err != nil {
		return "", fmt.Errorf("looking up node %q of pod %q: %w", pod.Node, pod.Name, err)
	}
	if node.Address == "" {
		return "", fmt.Errorf("node %q has no address", node.Name)
	}
	return node.Address, nil
}

func isDinDPod(pod *storage.PodRecord) bool {
	var labels map[string]string
	_ = json.Unmarshal([]byte(pod.Labels), &labels)
	return labels["torresmo.dev/dind"] == "true"
}

// SelectServicePod picks the pod backing a service, preferring running pods.
// It returns nil when no pod matches the service selector.
func SelectServicePod(svc *storage.ServiceRecord, pods []storage.PodRecord) *storage.PodRecord {
	var selector map[string]string
	_ = json.Unmarshal([]byte(svc.Selector), &selector)
	if len(selector) == 0 {
		return nil
	}

	var fallback *storage.PodRecord
	for i := range pods {
		p := &pods[i]
		if p.Namespace != svc.Namespace {
			continue
		}
		var labels map[string]string
		_ = json.Unmarshal([]byte(p.Labels), &labels)
		if !matchesSelector(labels, selector) {
			continue
		}
		if p.Phase == "Running" {
			return p
		}
		if fallback == nil {
			fallback = p
		}
	}
	return fallback
}

// ActiveForward is a running host-to-cluster port forward.
type ActiveForward struct {
	ContainerID string
	LocalPort   int
	Target      Endpoint
}

// Forwarder publishes cluster endpoints on the host loopback interface.
//
// The host cannot route to container IPs on every platform (notably Docker
// Desktop on macOS), so traffic is relayed by a small container attached to
// the cluster network, with its port published on 127.0.0.1 only.
type Forwarder struct {
	rt        runtime.ContainerRuntime
	dial      func(addr string, timeout time.Duration) error
	freePort  func() (int, error)
	readyWait time.Duration
}

// NewForwarder creates a Forwarder backed by the given runtime.
func NewForwarder(rt runtime.ContainerRuntime) *Forwarder {
	return &Forwarder{
		rt: rt,
		dial: func(addr string, timeout time.Duration) error {
			c, err := net.DialTimeout("tcp", addr, timeout)
			if err != nil {
				return err
			}
			return c.Close()
		},
		freePort:  freeLocalPort,
		readyWait: forwarderReadyWait,
	}
}

// Start forwards 127.0.0.1:localPort to target. A localPort of 0 picks a free port.
func (f *Forwarder) Start(ctx context.Context, clusterName string, localPort int, target Endpoint) (*ActiveForward, error) {
	if localPort < 0 || localPort > 65535 {
		return nil, fmt.Errorf("invalid local port %d", localPort)
	}
	if localPort == 0 {
		p, err := f.freePort()
		if err != nil {
			return nil, fmt.Errorf("finding a free local port: %w", err)
		}
		localPort = p
	}

	if err := f.reclaimStale(ctx, clusterName, localPort); err != nil {
		return nil, err
	}

	if ok, _ := f.rt.ImageExists(ctx, ForwarderImage); !ok {
		if err := f.rt.PullImage(ctx, ForwarderImage); err != nil {
			return nil, fmt.Errorf("pulling %s (required for port forwarding): %w", ForwarderImage, err)
		}
	}

	id, err := f.rt.CreateContainer(ctx, &runtime.ContainerConfig{
		Name:  fmt.Sprintf("torresmo-fwd-%s-%d", clusterName, localPort),
		Image: ForwarderImage,
		Command: []string{
			fmt.Sprintf("TCP-LISTEN:%d,fork,reuseaddr", forwarderListenPort),
			"TCP:" + target.String(),
		},
		Labels: map[string]string{
			"torresmo.dev/managed": "true",
			"torresmo.dev/cluster": clusterName,
			labelForwarder:         "true",
			labelLocalPort:         strconv.Itoa(localPort),
		},
		Ports: []runtime.PortMapping{{
			HostIP:        "127.0.0.1",
			HostPort:      localPort,
			ContainerPort: forwarderListenPort,
			Protocol:      "tcp",
		}},
		Networks: []string{"torresmo-" + clusterName},
	})
	if err != nil {
		return nil, fmt.Errorf("creating port forwarder: %w", err)
	}

	if err := f.rt.StartContainer(ctx, id); err != nil {
		_ = f.rt.RemoveContainer(context.Background(), id, true)
		if isPortInUse(err) {
			return nil, fmt.Errorf("local port %d is already in use", localPort)
		}
		return nil, fmt.Errorf("starting port forwarder: %w", err)
	}

	fw := &ActiveForward{ContainerID: id, LocalPort: localPort, Target: target}
	if err := f.waitReady(localPort); err != nil {
		_ = f.Stop(context.Background(), fw)
		return nil, err
	}
	return fw, nil
}

// Stop removes the forwarder container.
func (f *Forwarder) Stop(ctx context.Context, fw *ActiveForward) error {
	if fw == nil {
		return nil
	}
	_ = f.rt.StopContainer(ctx, fw.ContainerID, 1)
	return f.rt.RemoveContainer(ctx, fw.ContainerID, true)
}

// reclaimStale removes a forwarder left behind for the same local port by a
// session that did not exit cleanly, and refuses to evict a live one.
func (f *Forwarder) reclaimStale(ctx context.Context, clusterName string, localPort int) error {
	existing, err := f.rt.ListContainers(ctx, map[string]string{
		labelForwarder:         "true",
		"torresmo.dev/cluster": clusterName,
		labelLocalPort:         strconv.Itoa(localPort),
	})
	if err != nil {
		return nil
	}
	for _, c := range existing {
		if c.State == "running" {
			return fmt.Errorf("local port %d is already forwarded by another torresmo session (container %s)", localPort, c.Name)
		}
		_ = f.rt.RemoveContainer(ctx, c.ID, true)
	}
	return nil
}

func (f *Forwarder) waitReady(localPort int) error {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(localPort))
	deadline := time.Now().Add(f.readyWait)
	var lastErr error
	for {
		if lastErr = f.dial(addr, 500*time.Millisecond); lastErr == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("port forwarder on %s did not become ready: %w", addr, lastErr)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func freeLocalPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func isPortInUse(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "port is already allocated") ||
		strings.Contains(msg, "address already in use")
}

func podPorts(pod *storage.PodRecord) []int {
	var specs []struct {
		ContainerPort int `json:"containerPort"`
	}
	_ = json.Unmarshal([]byte(pod.Ports), &specs)
	ports := make([]int, 0, len(specs))
	for _, s := range specs {
		if s.ContainerPort > 0 {
			ports = append(ports, s.ContainerPort)
		}
	}
	sort.Ints(ports)
	return ports
}

func matchesSelector(labels, selector map[string]string) bool {
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return true
}

func containsInt(xs []int, x int) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func joinInts(xs []int) string {
	s := make([]string, len(xs))
	for i, x := range xs {
		s[i] = strconv.Itoa(x)
	}
	return strings.Join(s, ", ")
}
