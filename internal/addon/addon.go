package addon

import (
	"context"
	"errors"

	"github.com/torresmo-dev/torresmo/internal/orchestrator"
	"github.com/torresmo-dev/torresmo/internal/storage"
)

// Addon defines the interface for installable addons.
type Addon interface {
	// Name returns the addon identifier (e.g., "redis", "postgres")
	Name() string

	// DisplayName returns a human-readable name
	DisplayName() string

	// Description returns a short description
	Description() string

	// DefaultVersion returns the default version to install
	DefaultVersion() string

	// AvailableVersions returns supported versions
	AvailableVersions() []string

	// Install deploys the addon into the cluster
	Install(ctx context.Context, opts InstallOptions) error

	// Uninstall removes the addon from the cluster
	Uninstall(ctx context.Context, opts UninstallOptions) error

	// Status returns the current addon status
	Status(ctx context.Context, clusterName, namespace string) (string, error)
}

type InstallOptions struct {
	ClusterName string
	Namespace   string
	Version     string
	Config      map[string]string
	Args        []string // extra server arguments; see ArgsAccepter
}

// ArgsAccepter is implemented by addons whose server takes extra arguments
// (InstallOptions.Args). Installing another addon with Args fails.
type ArgsAccepter interface {
	AcceptsArgs() bool
}

type UninstallOptions struct {
	ClusterName string
	Namespace   string
}

// BaseAddon provides common functionality for addons.
type BaseAddon struct {
	orch  *orchestrator.Orchestrator
	store storage.Store
}

func NewBaseAddon(orch *orchestrator.Orchestrator, store storage.Store) BaseAddon {
	return BaseAddon{orch: orch, store: store}
}

func (b *BaseAddon) Orchestrator() *orchestrator.Orchestrator {
	return b.orch
}

func (b *BaseAddon) Store() storage.Store {
	return b.store
}

// RemovePodAndService deletes an addon's service and pod. Resources that are
// already gone are ignored, so a half-removed addon can still be removed;
// any other failure is returned and the addon stays installed.
func (b *BaseAddon) RemovePodAndService(ctx context.Context, opts UninstallOptions, service, pod string) error {
	var errs []error
	if err := b.orch.DeleteService(ctx, opts.ClusterName, opts.Namespace, service); err != nil && !errors.Is(err, orchestrator.ErrNotFound) {
		errs = append(errs, err)
	}
	if err := b.orch.DeletePod(ctx, opts.ClusterName, opts.Namespace, pod); err != nil && !errors.Is(err, orchestrator.ErrNotFound) {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
