package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/torresmo-dev/torresmo/internal/cluster"
	"github.com/torresmo-dev/torresmo/internal/orchestrator"
)

var deleteCmd = &cobra.Command{
	Use:   "delete",
	Short: "Delete a resource (cluster, namespace, pod, deployment, service)",
	RunE: func(cmd *cobra.Command, args []string) error {
		return cmd.Help()
	},
}

var deleteClusterCmd = &cobra.Command{
	Use:   "cluster [name]",
	Short: "Delete a cluster",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		name := args[0]

		mgr, _, err := initDeps()
		if err != nil {
			return err
		}

		fmt.Printf("🐷 Deleting cluster %q...\n", name)

		if err := mgr.DeleteCluster(ctx, name); err != nil {
			return fmt.Errorf("failed to delete cluster: %w", err)
		}

		// Clear context if this was the active cluster.
		if cluster.GetContext() == name {
			_ = cluster.ClearContext()
		}

		fmt.Printf("✓ Cluster %q deleted\n", name)
		return nil
	},
}

var deleteNamespaceCmd = &cobra.Command{
	Use:   "namespace [name]",
	Short: "Delete a namespace",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		name := args[0]

		clusterFlag, _ := cmd.Flags().GetString("cluster")
		clusterName, err := resolveCluster(clusterFlag)
		if err != nil {
			return err
		}

		o, err := getOrchestrator()
		if err != nil {
			return err
		}

		if err := o.DeleteNamespace(ctx, clusterName, name); err != nil {
			return fmt.Errorf("failed to delete namespace: %w", err)
		}

		fmt.Printf("✓ Namespace %q deleted from cluster %q\n", name, clusterName)
		return nil
	},
}

var deletePodCmd = &cobra.Command{
	Use:   "pod [name]",
	Short: "Delete a pod",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		name := args[0]

		clusterFlag, _ := cmd.Flags().GetString("cluster")
		clusterName, err := resolveCluster(clusterFlag)
		if err != nil {
			return err
		}

		namespace, _ := cmd.Flags().GetString("namespace")

		o, err := getOrchestrator()
		if err != nil {
			return err
		}

		if err := o.DeletePod(ctx, clusterName, namespace, name); err != nil {
			return fmt.Errorf("failed to delete pod: %w", err)
		}

		fmt.Printf("✓ Pod %q deleted\n", name)
		return nil
	},
}

var deleteDeploymentCmd = &cobra.Command{
	Use:   "deployment [name]",
	Short: "Delete a deployment and its pods",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return deleteNamespaced(cmd, "deployment", args[0], func(o *orchestrator.Orchestrator, ctx context.Context, cluster, ns, name string) error {
			return o.DeleteDeployment(ctx, cluster, ns, name)
		})
	},
}

var deleteServiceCmd = &cobra.Command{
	Use:   "service [name]",
	Short: "Delete a service",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return deleteNamespaced(cmd, "service", args[0], func(o *orchestrator.Orchestrator, ctx context.Context, cluster, ns, name string) error {
			return o.DeleteService(ctx, cluster, ns, name)
		})
	},
}

// deleteNamespaced resolves the cluster and namespace flags and deletes one resource.
func deleteNamespaced(cmd *cobra.Command, kind, name string, del func(*orchestrator.Orchestrator, context.Context, string, string, string) error) error {
	clusterFlag, _ := cmd.Flags().GetString("cluster")
	clusterName, err := resolveCluster(clusterFlag)
	if err != nil {
		return err
	}
	namespace, _ := cmd.Flags().GetString("namespace")
	o, err := getOrchestrator()
	if err != nil {
		return err
	}
	if err := del(o, context.Background(), clusterName, namespace, name); err != nil {
		if errors.Is(err, orchestrator.ErrNotFound) {
			return fmt.Errorf("%s %q not found in namespace %q", kind, name, namespace)
		}
		return fmt.Errorf("failed to delete %s: %w", kind, err)
	}
	fmt.Printf("✓ %s%s %q deleted\n", strings.ToUpper(kind[:1]), kind[1:], name)
	return nil
}

func init() {
	deleteNamespaceCmd.Flags().String("cluster", "", "cluster name")

	for _, c := range []*cobra.Command{deleteDeploymentCmd, deleteServiceCmd} {
		c.Flags().String("cluster", "", "cluster name")
		c.Flags().StringP("namespace", "n", "default", "namespace")
		deleteCmd.AddCommand(c)
	}

	deletePodCmd.Flags().String("cluster", "", "cluster name")
	deletePodCmd.Flags().StringP("namespace", "n", "default", "namespace")

	deleteCmd.AddCommand(deleteClusterCmd)
	deleteCmd.AddCommand(deleteNamespaceCmd)
	deleteCmd.AddCommand(deletePodCmd)
	addCommand(deleteCmd)
}
