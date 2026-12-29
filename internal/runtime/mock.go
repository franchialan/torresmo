package runtime

import (
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// MockRuntime is a test implementation of ContainerRuntime.
type MockRuntime struct {
	mu         sync.Mutex
	containers map[string]*MockContainer
	networks   map[string]*mockNetwork
	volumes    map[string]map[string]string // name -> labels
	images     map[string]bool
	idCounter  atomic.Int64
	execs      []ExecCall
	onExec     func(id string, cmd []string) *ExecResult
	onCreate   func(config *ContainerConfig) error
	onRemove   func(id string) error
}

// ExecCall records a command run through ExecInContainer (test helper).
type ExecCall struct {
	ContainerID string
	Cmd         []string
	Stdin       string // what the caller sent to the command's standard input
}

type mockNetwork struct {
	subnet string
	labels map[string]string
	nextIP int // last host number handed out in subnet
}

// MockContainer holds the state of a mock container.
type MockContainer struct {
	ID     string
	Config *ContainerConfig
	State  string // "created", "running", "stopped"
	IP     string
	// ExitCode is reported by InspectContainer once the container has exited.
	ExitCode     int
	RestartCount int
	// Endpoints holds the container's attachment to each network.
	Endpoints map[string]EndpointOptions
}

// NewMockRuntime creates a MockRuntime pre-loaded with common images.
func NewMockRuntime() *MockRuntime {
	return &MockRuntime{
		containers: make(map[string]*MockContainer),
		networks:   make(map[string]*mockNetwork),
		volumes:    make(map[string]map[string]string),
		images:     map[string]bool{"alpine:3.19": true, "redis:7.2-alpine": true, "postgres:16-alpine": true, "openbao/openbao:2.7.3": true},
	}
}

func (m *MockRuntime) Info(_ context.Context) (*RuntimeInfo, error) {
	return &RuntimeInfo{Name: "mock", Version: "1.0.0", APIVersion: "1.0"}, nil
}

func (m *MockRuntime) CreateContainer(_ context.Context, config *ContainerConfig) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.onCreate != nil {
		if err := m.onCreate(config); err != nil {
			return "", err
		}
	}
	id := fmt.Sprintf("mock-%d", m.idCounter.Add(1))
	c := &MockContainer{
		ID:        id,
		Config:    config,
		State:     "created",
		IP:        fmt.Sprintf("10.244.0.%d", m.idCounter.Load()+1),
		Endpoints: map[string]EndpointOptions{},
	}
	for i, n := range config.Networks {
		opts := config.Endpoints[n]
		if i == 0 && opts.IP == "" && (m.networks[n] == nil || m.networks[n].subnet == "") {
			opts.IP = c.IP
		}
		if err := m.attachLocked(c, n, opts, true); err != nil {
			return "", err
		}
	}
	if len(config.Networks) > 0 {
		c.IP = c.Endpoints[config.Networks[0]].IP
	}
	m.containers[id] = c
	return id, nil
}

// attachLocked connects c to a network following Docker's rules. Networks
// named at creation that were never created are accepted (implicit), so tests
// that don't care about networking need not create them.
func (m *MockRuntime) attachLocked(c *MockContainer, name string, opts EndpointOptions, implicit bool) error {
	n, ok := m.networks[name]
	if !ok {
		if !implicit {
			return fmt.Errorf("network %s not found", name)
		}
		n = &mockNetwork{}
		m.networks[name] = n
	}
	if _, dup := c.Endpoints[name]; dup {
		return fmt.Errorf("endpoint with name %s already exists in network %s", c.Config.Name, name)
	}
	if opts.IP == "" {
		ip, err := m.nextFreeIPLocked(name, n)
		if err != nil {
			return err
		}
		opts.IP = ip
	} else {
		if n.subnet != "" {
			_, cidr, _ := net.ParseCIDR(n.subnet)
			if cidr != nil && !cidr.Contains(net.ParseIP(opts.IP)) {
				return fmt.Errorf("invalid address %s: it does not belong to any of this network's subnets", opts.IP)
			}
		}
		if m.ipInUseLocked(name, opts.IP) {
			return fmt.Errorf("address already in use: %s on network %s", opts.IP, name)
		}
	}
	opts.Aliases = slices.Clone(opts.Aliases)
	c.Endpoints[name] = opts
	return nil
}

func (m *MockRuntime) ipInUseLocked(network, ip string) bool {
	for _, c := range m.containers {
		if ep, ok := c.Endpoints[network]; ok && ep.IP == ip {
			return true
		}
	}
	return false
}

// nextFreeIPLocked hands out addresses from the network's subnet (from .2,
// the gateway being .1), or from 172.30.0.0/16 for networks without one.
func (m *MockRuntime) nextFreeIPLocked(name string, n *mockNetwork) (string, error) {
	subnet := n.subnet
	if subnet == "" {
		subnet = "172.30.0.0/16"
	}
	_, cidr, err := net.ParseCIDR(subnet)
	if err != nil {
		return "", fmt.Errorf("network %s has an invalid subnet %q", name, subnet)
	}
	base := cidr.IP.To4()
	ones, bits := cidr.Mask.Size()
	size := 1 << (bits - ones)
	for n.nextIP = max(n.nextIP+1, 2); n.nextIP < size-1; n.nextIP++ {
		v := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])
		v += uint32(n.nextIP)
		ip := net.IPv4(byte(v>>24), byte(v>>16), byte(v>>8), byte(v)).String()
		if !m.ipInUseLocked(name, ip) {
			return ip, nil
		}
	}
	return "", fmt.Errorf("no available IPv4 addresses on network %s", name)
}

func (m *MockRuntime) StartContainer(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.containers[id]
	if !ok {
		return fmt.Errorf("container %s not found", id)
	}
	c.State = "running"
	return nil
}

func (m *MockRuntime) StopContainer(_ context.Context, id string, _ int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.containers[id]
	if !ok {
		return fmt.Errorf("container %s not found", id)
	}
	c.State = "stopped"
	return nil
}

func (m *MockRuntime) RemoveContainer(_ context.Context, id string, _ bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.onRemove != nil {
		if err := m.onRemove(id); err != nil {
			return err
		}
	}
	delete(m.containers, id)
	return nil
}

func (m *MockRuntime) ListContainers(_ context.Context, filters map[string]string) ([]Container, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []Container
	for _, c := range m.containers {
		match := true
		for k, v := range filters {
			if c.Config.Labels[k] != v {
				match = false
				break
			}
		}
		if match {
			result = append(result, Container{
				ID:     c.ID,
				Name:   c.Config.Name,
				Image:  c.Config.Image,
				Status: c.State,
				State:  c.State,
				Labels: c.Config.Labels,
			})
		}
	}
	return result, nil
}

func (m *MockRuntime) InspectContainer(_ context.Context, id string) (*ContainerDetail, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.containers[id]
	if !ok {
		return nil, fmt.Errorf("container %s not found", id)
	}
	networks := make(map[string]NetworkEndpoint, len(c.Endpoints))
	for name, ep := range c.Endpoints {
		networks[name] = NetworkEndpoint{IPAddress: ep.IP, Gateway: "10.244.0.1", Aliases: slices.Clone(ep.Aliases)}
	}
	return &ContainerDetail{
		Container: Container{
			ID:     c.ID,
			Name:   c.Config.Name,
			Image:  c.Config.Image,
			Status: c.State,
			State:  c.State,
			Labels: c.Config.Labels,
		},
		ExitCode:     c.ExitCode,
		RestartCount: c.RestartCount,
		NetworkSettings: NetworkSettings{
			IPAddress: c.IP,
			Networks:  networks,
		},
	}, nil
}

func (m *MockRuntime) ExecInContainer(_ context.Context, id string, cmd []string, opts ExecOptions) (*ExecResult, error) {
	var stdin []byte
	if opts.Stdin != nil {
		stdin, _ = io.ReadAll(opts.Stdin)
	}
	m.mu.Lock()
	_, ok := m.containers[id]
	if ok {
		m.execs = append(m.execs, ExecCall{ContainerID: id, Cmd: append([]string(nil), cmd...), Stdin: string(stdin)})
	}
	onExec := m.onExec
	m.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("container %s not found", id)
	}
	var res *ExecResult
	if onExec != nil {
		res = onExec(id, cmd)
	}
	if res == nil {
		res = &ExecResult{ExitCode: 0}
	}
	// Mimic the real runtimes: Output goes to the caller's Stdout if set, so
	// tests exercising code that reads the stream work as in production.
	if res.Output != "" && opts.Stdout != nil {
		_, _ = opts.Stdout.Write([]byte(res.Output))
	}
	return res, nil
}

func (m *MockRuntime) ContainerLogs(_ context.Context, _ string, _ LogOptions) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("mock log output\n")), nil
}

// CreateNetwork fails like Docker when the subnet overlaps another network's.
func (m *MockRuntime) CreateNetwork(_ context.Context, name string, opts NetworkOptions) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.networks[name]; exists {
		return "", fmt.Errorf("network with name %s already exists", name)
	}
	if opts.Subnet != "" {
		for _, n := range m.networks {
			if subnetsOverlap(n.subnet, opts.Subnet) {
				return "", fmt.Errorf("error response from daemon: invalid pool request: Pool overlaps with other one on this address space")
			}
		}
	}
	m.networks[name] = &mockNetwork{subnet: opts.Subnet, labels: opts.Labels}
	return name, nil
}

// RemoveNetwork fails like Docker while containers are still attached.
func (m *MockRuntime) RemoveNetwork(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.networks[name]; !ok {
		return fmt.Errorf("network %s not found", name)
	}
	for _, c := range m.containers {
		if _, ok := c.Endpoints[name]; ok {
			return fmt.Errorf("error while removing network: network %s has active endpoints", name)
		}
	}
	delete(m.networks, name)
	return nil
}

func (m *MockRuntime) ListNetworks(_ context.Context, filters map[string]string) ([]Network, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []Network
	for name, n := range m.networks {
		if labelsMatch(n.labels, filters) {
			result = append(result, Network{ID: name, Name: name, Subnet: n.subnet, Labels: n.labels})
		}
	}
	return result, nil
}

func (m *MockRuntime) ConnectNetwork(_ context.Context, network, containerID string, opts EndpointOptions) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.containers[containerID]
	if !ok {
		return fmt.Errorf("container %s not found", containerID)
	}
	return m.attachLocked(c, network, opts, false)
}

func (m *MockRuntime) DisconnectNetwork(_ context.Context, network, containerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.containers[containerID]
	if !ok {
		return fmt.Errorf("container %s not found", containerID)
	}
	if _, ok := c.Endpoints[network]; !ok {
		return fmt.Errorf("container %s is not connected to network %s", containerID, network)
	}
	delete(c.Endpoints, network)
	return nil
}

// subnetsOverlap reports whether two CIDRs share any address.
func subnetsOverlap(a, b string) bool {
	_, x, errA := net.ParseCIDR(a)
	_, y, errB := net.ParseCIDR(b)
	if errA != nil || errB != nil {
		return false
	}
	return x.Contains(y.IP) || y.Contains(x.IP)
}

func labelsMatch(labels, filters map[string]string) bool {
	for k, v := range filters {
		if labels[k] != v {
			return false
		}
	}
	return true
}

func (m *MockRuntime) PullImage(_ context.Context, image string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.images[image] = true
	return nil
}

func (m *MockRuntime) ImageExists(_ context.Context, image string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.images[image], nil
}

// CreateVolume is idempotent, like Docker: an existing volume is returned as is.
func (m *MockRuntime) CreateVolume(_ context.Context, name string, labels map[string]string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.volumes[name]; !ok {
		m.volumes[name] = labels
	}
	return "/volumes/" + name, nil
}

// RemoveVolume fails like Docker while a container still mounts the volume.
func (m *MockRuntime) RemoveVolume(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.containers {
		for _, v := range c.Config.Volumes {
			if v.Source == name {
				return fmt.Errorf("remove %s: volume is in use - [%s]", name, c.ID)
			}
		}
	}
	delete(m.volumes, name)
	return nil
}

func (m *MockRuntime) ListVolumes(_ context.Context, filters map[string]string) ([]Volume, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []Volume
	for name, labels := range m.volumes {
		if labelsMatch(labels, filters) {
			result = append(result, Volume{Name: name, Labels: labels})
		}
	}
	return result, nil
}

// ContainerCount returns the number of tracked containers (test helper).
func (m *MockRuntime) ContainerCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.containers)
}

// NetworkExists reports whether a network has been created (test helper).
func (m *MockRuntime) NetworkExists(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.networks[name]
	return ok
}

// NetworkSubnet returns the subnet a network was created with (test helper).
func (m *MockRuntime) NetworkSubnet(name string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n, ok := m.networks[name]; ok {
		return n.subnet
	}
	return ""
}

// Resolve answers a DNS query made from inside a container the way Docker's
// embedded DNS does: only container names and aliases on networks shared with
// the querying container match. It returns the matching IPs, sorted (test helper).
func (m *MockRuntime) Resolve(fromID, name string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	from, ok := m.containers[fromID]
	if !ok {
		return nil
	}
	var ips []string
	for network := range from.Endpoints {
		for _, c := range m.containers {
			ep, ok := c.Endpoints[network]
			if !ok {
				continue
			}
			if c.Config.Name == name || slices.Contains(ep.Aliases, name) {
				ips = append(ips, ep.IP)
			}
		}
	}
	slices.Sort(ips)
	return slices.Compact(ips)
}

// VolumeExists reports whether a volume exists (test helper).
func (m *MockRuntime) VolumeExists(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.volumes[name]
	return ok
}

// SetRestartCount sets the restart count InspectContainer reports (test helper).
func (m *MockRuntime) SetRestartCount(id string, n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.containers[id]; ok {
		c.RestartCount = n
	}
}

// SetExited marks a container as exited with the given code (test helper).
func (m *MockRuntime) SetExited(id string, code int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.containers[id]; ok {
		c.State = "exited"
		c.ExitCode = code
	}
}

// OnCreateContainer installs a hook that can make CreateContainer fail (test helper).
func (m *MockRuntime) OnCreateContainer(fn func(config *ContainerConfig) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onCreate = fn
}

// OnRemoveContainer installs a hook that can make RemoveContainer fail (test helper).
func (m *MockRuntime) OnRemoveContainer(fn func(id string) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onRemove = fn
}

// OnExec installs a handler that can answer ExecInContainer calls; returning
// nil falls back to the default empty success (test helper).
func (m *MockRuntime) OnExec(fn func(id string, cmd []string) *ExecResult) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onExec = fn
}

// ExecStdins returns what each command run in a container got on stdin,
// oldest first (test helper).
func (m *MockRuntime) ExecStdins(id string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, e := range m.execs {
		if e.ContainerID == id {
			out = append(out, e.Stdin)
		}
	}
	return out
}

// ExecCalls returns the commands run in a container, oldest first (test helper).
func (m *MockRuntime) ExecCalls(id string) [][]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out [][]string
	for _, e := range m.execs {
		if e.ContainerID == id {
			out = append(out, e.Cmd)
		}
	}
	return out
}

// ContainerConfigOf returns the config a container was created with, or nil (test helper).
func (m *MockRuntime) ContainerConfigOf(id string) *ContainerConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.containers[id]; ok {
		return c.Config
	}
	return nil
}
