package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	v1 "github.com/torresmo-dev/torresmo/api/v1"
	"github.com/torresmo-dev/torresmo/internal/addon"
	"github.com/torresmo-dev/torresmo/internal/cluster"
)

var upCmd = &cobra.Command{
	Use:   "up",
	Short: "Set up a complete development environment in one command",
	RunE: func(cmd *cobra.Command, args []string) error {
		file, _ := cmd.Flags().GetString("file")
		if file == "" {
			file = "torresmo-env.yaml"
		}
		return runUp(context.Background(), file)
	},
}

// runUp creates the environment described by an Environment file: the
// cluster, its addons and its manifests.
func runUp(ctx context.Context, file string) error {
	data, err := os.ReadFile(file)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Hint: Create one with 'torresmo share export' or write a torresmo-env.yaml manually.\n")
		return fmt.Errorf("reading %s: %w", file, err)
	}

	var env v1.Environment
	if err := yaml.Unmarshal(data, &env); err != nil {
		return fmt.Errorf("parsing %s: %w", file, err)
	}

	if env.APIVersion != "torresmo.io/v1" {
		return fmt.Errorf("unsupported apiVersion %q (expected torresmo.io/v1)", env.APIVersion)
	}
	if env.Kind != "Environment" {
		return fmt.Errorf("unexpected kind %q (expected Environment)", env.Kind)
	}

	clusterName := env.Name
	if clusterName == "" {
		return fmt.Errorf("environment name is required in metadata.name")
	}

	nodeCount := 0
	for _, n := range env.Spec.Cluster.Nodes {
		c := n.Count
		if c < 1 {
			c = 1
		}
		nodeCount += c
	}
	if nodeCount < 1 {
		nodeCount = 1
	}

	profileName := env.Spec.Cluster.Profile
	if profileName == "" {
		profileName = "standard"
	}

	podCIDR := env.Spec.Cluster.Networking.PodCIDR

	// Merge addons from spec.cluster.addons and spec.addons.
	addonRefs := env.Spec.Cluster.Addons
	for _, a := range env.Spec.Addons {
		addonRefs = appendAddonIfMissing(addonRefs, a)
	}

	mgr, _, err := initDeps()
	if err != nil {
		return err
	}

	fmt.Printf("🐷 Setting up environment %q...\n", clusterName)
	fmt.Printf("   Nodes: %d, Profile: %s\n", nodeCount, profileName)
	if len(addonRefs) > 0 {
		names := make([]string, len(addonRefs))
		for i, a := range addonRefs {
			names[i] = a.Name
		}
		fmt.Printf("   Addons: %s\n", strings.Join(names, ", "))
	}
	fmt.Println()

	fmt.Printf("Creating cluster %q...\n", clusterName)
	if err := mgr.CreateCluster(ctx, clusterName, nodeCount, profileName, podCIDR); err != nil {
		return fmt.Errorf("failed to create cluster: %w", err)
	}
	_ = cluster.SetContext(clusterName)
	fmt.Printf("✓ Cluster %q is ready!\n", clusterName)
	fmt.Printf("  Context set to %s\n", cluster.ContextName(clusterName))

	failures := 0
	if len(addonRefs) > 0 {
		registry, err := getAddonRegistry()
		if err != nil {
			return fmt.Errorf("initializing addon registry: %w", err)
		}
		fmt.Println()
		for _, ref := range addonRefs {
			ns := ref.Namespace
			if ns == "" {
				ns = "default"
			}
			version := ref.Version
			fmt.Printf("  Installing addon %q", ref.Name)
			if version != "" {
				fmt.Printf(" (version %s)", version)
			}
			fmt.Printf(" in namespace %q...\n", ns)

			err := registry.Install(ctx, ref.Name, addon.InstallOptions{
				ClusterName: clusterName,
				Namespace:   ns,
				Version:     version,
				Config:      ref.Config,
			})
			if err != nil {
				fmt.Printf("  ✗ Failed to install %q: %v\n", ref.Name, err)
				failures++
			} else {
				fmt.Printf("  ✓ %s installed\n", ref.Name)
			}
		}
	}

	if len(env.Spec.Manifests) > 0 {
		o, err := getOrchestrator()
		if err != nil {
			return err
		}
		fmt.Println()
		// Manifest paths are relative to the environment file, so it works from any directory.
		base := filepath.Dir(file)
		for _, m := range env.Spec.Manifests {
			path := m
			if !filepath.IsAbs(path) {
				path = filepath.Join(base, path)
			}
			fmt.Printf("  Applying %s...\n", m)
			if err := o.ApplyManifestFile(ctx, clusterName, path); err != nil {
				fmt.Printf("  ✗ %s: %v\n", m, err)
				failures++
				continue
			}
			fmt.Printf("  ✓ %s applied\n", m)
		}
	}

	fmt.Println()
	if failures > 0 {
		return fmt.Errorf("environment %q is up, but %d step(s) failed (see above)", clusterName, failures)
	}
	fmt.Printf("🐷 Environment %q is ready!\n", clusterName)
	return nil
}

func appendAddonIfMissing(refs []v1.AddonRef, ref v1.AddonRef) []v1.AddonRef {
	for _, existing := range refs {
		if existing.Name == ref.Name {
			return refs
		}
	}
	return append(refs, ref)
}

func init() {
	upCmd.Flags().StringP("file", "f", "", "environment file (default: torresmo-env.yaml)")
	addCommand(upCmd)
}
