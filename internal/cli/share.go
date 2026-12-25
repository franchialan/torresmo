package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	v1 "github.com/torresmo-dev/torresmo/api/v1"
)

var shareCmd = &cobra.Command{
	Use:   "share",
	Short: "Share cluster state with teammates",
	RunE: func(cmd *cobra.Command, args []string) error {
		return cmd.Help()
	},
}

var shareExportCmd = &cobra.Command{
	Use:   "export",
	Short: "Export cluster state to a portable bundle",
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()

		clusterFlag, _ := cmd.Flags().GetString("cluster")
		clusterName, err := resolveClusterAllowLegacy(clusterFlag)
		if err != nil {
			return err
		}

		output, _ := cmd.Flags().GetString("output")
		if output == "" {
			output = "torresmo-env.yaml"
		}

		_, store, err := initDeps()
		if err != nil {
			return err
		}

		cluster, err := store.GetCluster(ctx, clusterName)
		if err != nil {
			return fmt.Errorf("cluster %q not found: %w", clusterName, err)
		}

		addons, _ := store.ListAddons(ctx, clusterName)

		var addonRefs []v1.AddonRef
		for _, a := range addons {
			if a.Phase == "Failed" {
				continue // a failed install is not part of the environment
			}
			var config map[string]string
			var args []string
			_ = json.Unmarshal([]byte(a.Config), &config)
			_ = json.Unmarshal([]byte(a.Args), &args)
			// Init steps are not recorded: they live in the environment file,
			// which is what should be shared.
			addonRefs = append(addonRefs, v1.AddonRef{
				Name:      a.Name,
				Version:   a.Version,
				Namespace: a.Namespace,
				Config:    config,
				Args:      args,
			})
		}

		env := v1.Environment{
			TypeMeta:   v1.TypeMeta{APIVersion: "torresmo.io/v1", Kind: "Environment"},
			ObjectMeta: v1.ObjectMeta{Name: clusterName},
			Spec: v1.EnvironmentSpec{
				Cluster: v1.ClusterSpec{
					Profile: cluster.Profile,
					// The pod CIDR is left out on purpose: it is local to this
					// machine, and `up` picks a free range.
				},
				Addons: addonRefs,
			},
		}

		data, err := yaml.Marshal(env)
		if err != nil {
			return fmt.Errorf("marshaling environment: %w", err)
		}

		if err := os.WriteFile(output, data, 0o644); err != nil {
			return fmt.Errorf("writing file: %w", err)
		}

		fmt.Printf("✓ Cluster %q exported to %s\n", clusterName, output)
		fmt.Printf("  Addons: %d\n", len(addons))
		return nil
	},
}

var shareImportCmd = &cobra.Command{
	Use:   "import <file>",
	Short: "Create the environment described by a bundle (same as up -f <file>)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runUp(context.Background(), args[0])
	},
}

func init() {
	shareExportCmd.Flags().String("cluster", "", "cluster name")
	shareExportCmd.Flags().StringP("output", "o", "", "output file path")

	shareCmd.AddCommand(shareExportCmd)
	shareCmd.AddCommand(shareImportCmd)
	addCommand(shareCmd)
}
