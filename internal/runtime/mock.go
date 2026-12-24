package runtime

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
)

// MockRuntime is a test implementation of ContainerRuntime.
type MockRuntime struct {
	mu         sync.Mutex
	containers map[string]*MockContainer
	networks   map[string]string // name -> subnet
	images     map[string]bool
	idCounter  atomic.Int64
	execs      []ExecCall
	onExec     func(id string, cmd []string) *ExecResult
	onCreate   func(config *ContainerConfig) error
}

// ExecCall records a command run through ExecInContainer (test helper).
type ExecCall struct {
	ContainerID string
	Cmd         []string
}

// MockContainer holds the state of a mock container.
type MockContainer struct {
	ID     string
	Config *ContainerConfig
	State  string // "created", "running", "stopped"
	IP     string
	// ExitCode is reported by InspectContainer once the container has exited.
	ExitCode int
}

// NewMockRuntime creates a MockRuntime pre-loaded with common images.
func NewMockRuntime() *MockRuntime {
	return &MockRuntime{
		containers: make(map[string]*MockContainer),
		networks:   make(map[string]string),
		images:     map[string]bool{"alpine:3.19": true, "torresmo/node:latest": true, "redis:7.2-alpine": true, "postgres:16-alpine": true, "openbao/openbao:2.7.3": true},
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
	m.containers[id] = &MockContainer{
		ID:     id,
		Config: config,
		State:  "created",
		IP:     fmt.Sprintf("10.244.0.%d", m.idCounter.Load()+1),
	}
	return id, nil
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
	networkName := ""
	if len(c.Config.Networks) > 0 {
		networkName = c.Config.Networks[0]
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
		ExitCode: c.ExitCode,
		NetworkSettings: NetworkSettings{
			IPAddress: c.IP,
			Networks: map[string]NetworkEndpoint{
				networkName: {IPAddress: c.IP, Gateway: "10.244.0.1"},
			},
		},
	}, nil
}

func (m *MockRuntime) ExecInContainer(_ context.Context, id string, cmd []string, _ ExecOptions) (*ExecResult, error) {
	m.mu.Lock()
	_, ok := m.containers[id]
	if ok {
		m.execs = append(m.execs, ExecCall{ContainerID: id, Cmd: append([]string(nil), cmd...)})
	}
	onExec := m.onExec
	m.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("container %s not found", id)
	}
	if onExec != nil {
		if r := onExec(id, cmd); r != nil {
			return r, nil
		}
	}
	return &ExecResult{ExitCode: 0, Output: ""}, nil
}

func (m *MockRuntime) ContainerLogs(_ context.Context, _ string, _ LogOptions) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("mock log output\n")), nil
}

// CreateNetwork fails like Docker when the subnet is already used by another network.
func (m *MockRuntime) CreateNetwork(_ context.Context, name string, opts NetworkOptions) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.networks[name]; exists {
		return "", fmt.Errorf("network with name %s already exists", name)
	}
	if opts.Subnet != "" {
		for _, subnet := range m.networks {
			if subnet == opts.Subnet {
				return "", fmt.Errorf("error response from daemon: invalid pool request: Pool overlaps with other one on this address space")
			}
		}
	}
	m.networks[name] = opts.Subnet
	return name, nil
}

func (m *MockRuntime) RemoveNetwork(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.networks, name)
	return nil
}

func (m *MockRuntime) ConnectNetwork(_ context.Context, _, _ string) error {
	return nil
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

func (m *MockRuntime) CreateVolume(_ context.Context, name string) (string, error) {
	return "/volumes/" + name, nil
}

func (m *MockRuntime) RemoveVolume(_ context.Context, _ string) error {
	return nil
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
	return m.networks[name]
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

// OnExec installs a handler that can answer ExecInContainer calls; returning
// nil falls back to the default empty success (test helper).
func (m *MockRuntime) OnExec(fn func(id string, cmd []string) *ExecResult) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onExec = fn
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
