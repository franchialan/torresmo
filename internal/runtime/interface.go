package runtime

import (
	"context"
	"io"
)

// ContainerRuntime abstracts the container runtime (Docker or Podman).
type ContainerRuntime interface {
	Info(ctx context.Context) (*RuntimeInfo, error)

	CreateContainer(ctx context.Context, config *ContainerConfig) (string, error)
	StartContainer(ctx context.Context, id string) error
	StopContainer(ctx context.Context, id string, timeout int) error
	RemoveContainer(ctx context.Context, id string, force bool) error
	ListContainers(ctx context.Context, filters map[string]string) ([]Container, error)
	InspectContainer(ctx context.Context, id string) (*ContainerDetail, error)

	ExecInContainer(ctx context.Context, id string, cmd []string, opts ExecOptions) (*ExecResult, error)

	ContainerLogs(ctx context.Context, id string, opts LogOptions) (io.ReadCloser, error)

	CreateNetwork(ctx context.Context, name string, opts NetworkOptions) (string, error)
	RemoveNetwork(ctx context.Context, name string) error
	ListNetworks(ctx context.Context, filters map[string]string) ([]Network, error)
	// ConnectNetwork attaches a container (created or running) to a network.
	ConnectNetwork(ctx context.Context, network, containerID string, opts EndpointOptions) error
	DisconnectNetwork(ctx context.Context, network, containerID string) error

	PullImage(ctx context.Context, image string) error
	ImageExists(ctx context.Context, image string) (bool, error)

	CreateVolume(ctx context.Context, name string, labels map[string]string) (string, error)
	RemoveVolume(ctx context.Context, name string) error
	ListVolumes(ctx context.Context, filters map[string]string) ([]Volume, error)
}

type RuntimeInfo struct {
	Name       string
	Version    string
	APIVersion string
}

type ContainerConfig struct {
	Name       string
	Image      string
	Entrypoint []string // replaces the image entrypoint; empty keeps it
	Command    []string
	WorkingDir string // working directory for the main process and execs; empty = image default
	Env        []string
	Labels     map[string]string
	Ports      []PortMapping
	Volumes    []VolumeMount
	Networks   []string
	// Endpoints holds per-network options (aliases, fixed IP), keyed by a name in Networks.
	Endpoints  map[string]EndpointOptions
	ExtraHosts []string // "name:ip" entries added to /etc/hosts
	Privileged bool
	CPULimit   float64
	MemLimit   int64
}

type PortMapping struct {
	// HostIP restricts the host interface the port is published on (e.g. "127.0.0.1").
	// Empty means all interfaces.
	HostIP        string
	HostPort      int
	ContainerPort int
	Protocol      string
}

type VolumeMount struct {
	Source   string
	Target   string
	ReadOnly bool
}

type Container struct {
	ID     string
	Name   string
	Image  string
	Status string
	State  string
	Labels map[string]string
}

type ContainerDetail struct {
	Container
	// ExitCode is the exit code of the main process; meaningful once State is "exited".
	ExitCode        int
	RestartCount    int
	NetworkSettings NetworkSettings
	Mounts          []Mount
}

type NetworkSettings struct {
	IPAddress string
	Networks  map[string]NetworkEndpoint
}

type NetworkEndpoint struct {
	IPAddress string
	Gateway   string
	Aliases   []string
}

// EndpointOptions configures a container's attachment to a network.
type EndpointOptions struct {
	// Aliases are extra DNS names for the container, resolvable only from
	// containers on the same network.
	Aliases []string
	// IP pins the container's IPv4 address; empty lets the runtime pick one.
	IP string
}

type Network struct {
	ID     string
	Name   string
	Subnet string
	Labels map[string]string
}

type Volume struct {
	Name   string
	Labels map[string]string
}

type Mount struct {
	Source      string
	Destination string
	ReadOnly    bool
}

type NetworkOptions struct {
	Driver string
	Subnet string
	Labels map[string]string
}

type ExecOptions struct {
	Interactive bool
	TTY         bool
	Stdin       io.Reader
	Stdout      io.Writer
	Stderr      io.Writer
}

type ExecResult struct {
	ExitCode int
	Output   string
}

type LogOptions struct {
	Follow     bool
	Tail       string
	Since      string
	Timestamps bool
}
