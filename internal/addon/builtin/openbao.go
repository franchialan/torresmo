package builtin

import (
	"context"
	"fmt"

	v1 "github.com/torresmo-dev/torresmo/api/v1"
	"github.com/torresmo-dev/torresmo/internal/addon"
	"github.com/torresmo-dev/torresmo/internal/orchestrator"
	"github.com/torresmo-dev/torresmo/internal/storage"
)

var _ addon.Addon = (*OpenBao)(nil)

type OpenBao struct {
	addon.BaseAddon
}

func NewOpenBao(orch *orchestrator.Orchestrator, store storage.Store) *OpenBao {
	return &OpenBao{BaseAddon: addon.NewBaseAddon(orch, store)}
}

func (o *OpenBao) Name() string              { return "openbao" }
func (o *OpenBao) DisplayName() string        { return "OpenBao" }
func (o *OpenBao) Description() string        { return "Open-source secrets management, encryption, and identity-based access" }
func (o *OpenBao) DefaultVersion() string     { return "2.7.3" }
func (o *OpenBao) AvailableVersions() []string { return []string{"2.7.3", "2.6.6", "2.5.5"} }

func (o *OpenBao) Install(ctx context.Context, opts addon.InstallOptions) error {
	version := opts.Version
	if version == "" {
		version = o.DefaultVersion()
	}
	image := fmt.Sprintf("openbao/openbao:%s", version)

	rootToken := "root"
	if val, ok := opts.Config["root_token"]; ok {
		rootToken = val
	}

	pod := &v1.Pod{
		TypeMeta: v1.TypeMeta{APIVersion: "torresmo.io/v1", Kind: "Pod"},
		ObjectMeta: v1.ObjectMeta{
			Name:      "openbao-0",
			Namespace: opts.Namespace,
			Labels: map[string]string{
				"app":                "openbao",
				"torresmo.dev/addon": "openbao",
			},
		},
		Spec: v1.PodSpec{
			Containers: []v1.ContainerSpec{
				{
					Name:    "openbao",
					Image:   image,
					Command: []string{"server", "-dev"},
					Ports: []v1.PortSpec{
						{ContainerPort: 8200, Protocol: "tcp"},
					},
					Env: []v1.EnvVar{
						{Name: "BAO_DEV_ROOT_TOKEN_ID", Value: rootToken},
						{Name: "BAO_DEV_LISTEN_ADDRESS", Value: "0.0.0.0:8200"},
						{Name: "BAO_ADDR", Value: "http://0.0.0.0:8200"},
						{Name: "BAO_TOKEN", Value: rootToken},
						{Name: "SKIP_SETCAP", Value: "true"},
					},
				},
			},
		},
	}

	if err := o.Orchestrator().CreatePod(ctx, opts.ClusterName, pod); err != nil {
		return fmt.Errorf("creating openbao pod: %w", err)
	}

	svc := &v1.Service{
		TypeMeta: v1.TypeMeta{APIVersion: "torresmo.io/v1", Kind: "Service"},
		ObjectMeta: v1.ObjectMeta{
			Name:      "openbao",
			Namespace: opts.Namespace,
		},
		Spec: v1.ServiceSpec{
			Type: "ClusterIP",
			Ports: []v1.ServicePort{
				{Name: "http", Port: 8200, TargetPort: 8200, Protocol: "tcp"},
			},
			Selector: map[string]string{"app": "openbao"},
		},
	}

	if err := o.Orchestrator().ApplyService(ctx, opts.ClusterName, svc); err != nil {
		return fmt.Errorf("creating openbao service: %w", err)
	}

	return nil
}

func (o *OpenBao) Uninstall(ctx context.Context, opts addon.UninstallOptions) error {
	_ = o.Orchestrator().DeleteService(ctx, opts.ClusterName, opts.Namespace, "openbao")
	_ = o.Orchestrator().DeletePod(ctx, opts.ClusterName, opts.Namespace, "openbao-0")
	return nil
}

func (o *OpenBao) Status(ctx context.Context, clusterName, namespace string) (string, error) {
	pod, err := o.Orchestrator().GetPod(ctx, clusterName, namespace, "openbao-0")
	if err != nil {
		return "Not installed", nil
	}
	return pod.Phase, nil
}
