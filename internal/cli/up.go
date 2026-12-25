package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	v1 "github.com/torresmo-dev/torresmo/api/v1"
	"github.com/torresmo-dev/torresmo/internal/addon"
	"github.com/torresmo-dev/torresmo/internal/cluster"
	"github.com/torresmo-dev/torresmo/internal/orchestrator"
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

	if len(env.Spec.Cluster.Nodes) > 0 {
		warnNodesIgnored(file)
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

	mgr, store, err := initDeps()
	if err != nil {
		return err
	}
	// Relative paths in the file (manifests, init stdin) are relative to it.
	base := filepath.Dir(file)

	fmt.Printf("🐷 Setting up environment %q...\n", clusterName)
	fmt.Printf("   Profile: %s\n", profileName)
	if len(addonRefs) > 0 {
		names := make([]string, len(addonRefs))
		for i, a := range addonRefs {
			names[i] = a.Name
		}
		fmt.Printf("   Addons: %s\n", strings.Join(names, ", "))
	}
	fmt.Println()

	// An existing environment is reused: only what is missing is installed,
	// and init steps run only for addons installed now.
	if existing, err := mgr.GetCluster(ctx, clusterName); err == nil {
		if err := refuseLegacyCluster(clusterName); err != nil {
			return err
		}
		fmt.Printf("✓ Cluster %q exists; reusing it (only what is missing is installed)\n", clusterName)
		if existing.Profile != profileName {
			fmt.Fprintf(os.Stderr, "⚠ the cluster uses profile %q, not %q; recreate it to change the profile\n", existing.Profile, profileName)
		}
	} else {
		fmt.Printf("Creating cluster %q...\n", clusterName)
		if err := mgr.CreateCluster(ctx, clusterName, profileName, podCIDR); err != nil {
			return fmt.Errorf("failed to create cluster: %w", err)
		}
		fmt.Printf("✓ Cluster %q is ready!\n", clusterName)
	}
	_ = cluster.SetContext(clusterName)
	fmt.Printf("  Context set to %s\n", cluster.ContextName(clusterName))

	failures := 0
	if len(addonRefs) > 0 {
		registry, err := getAddonRegistry()
		if err != nil {
			return fmt.Errorf("initializing addon registry: %w", err)
		}
		o, err := getOrchestrator()
		if err != nil {
			return err
		}

		fmt.Println()
		var ready []v1.AddonRef           // installed, to wait for
		installedNow := map[string]bool{} // namespace/name: init runs for these
		for _, ref := range addonRefs {
			ns := addonNamespace(ref)
			if rec, err := store.GetAddon(ctx, clusterName, ns, ref.Name); err == nil && rec.Phase == "Running" {
				if a, err := registry.Get(ref.Name); err == nil && addonRunning(ctx, a, clusterName, ns) {
					fmt.Printf("  ✓ %s already installed\n", ref.Name)
					ready = append(ready, ref)
					continue
				}
			}
			fmt.Printf("  Installing addon %q", ref.Name)
			if ref.Version != "" {
				fmt.Printf(" (version %s)", ref.Version)
			}
			fmt.Printf(" in namespace %q...\n", ns)
			err := registry.Install(ctx, ref.Name, addon.InstallOptions{
				ClusterName: clusterName,
				Namespace:   ns,
				Version:     ref.Version,
				Config:      ref.Config,
				Args:        ref.Args,
			})
			if err != nil {
				fmt.Printf("  ✗ Failed to install %q: %v\n", ref.Name, err)
				failures++
				continue
			}
			fmt.Printf("  ✓ %s installed\n", ref.Name)
			ready = append(ready, ref)
			installedNow[ns+"/"+ref.Name] = true
		}

		// Every addon is ready before any init step runs, so a step may use
		// another addon.
		fmt.Println()
		var initialize []v1.AddonRef
		for _, ref := range ready {
			ns := addonNamespace(ref)
			if err := o.WaitServiceReady(ctx, clusterName, ns, ref.Name, addonReadyTimeout); err != nil && !errors.Is(err, orchestrator.ErrNotFound) {
				fmt.Printf("  ✗ %s is not ready: %v\n", ref.Name, err)
				failures++
				continue
			}
			fmt.Printf("  ✓ %s is ready\n", ref.Name)
			if installedNow[ns+"/"+ref.Name] && len(ref.Init) > 0 {
				initialize = append(initialize, ref)
			}
		}
		for _, ref := range initialize {
			fmt.Printf("  Initializing %s...\n", ref.Name)
			if err := addon.RunInit(ctx, o, clusterName, addonNamespace(ref), ref.Name, ref.Init, base, os.Stdout); err != nil {
				fmt.Printf("  ✗ %v\n", err)
				failures++
				continue
			}
			fmt.Printf("  ✓ %s initialized\n", ref.Name)
		}
	}

	if len(env.Spec.Manifests) > 0 {
		o, err := getOrchestrator()
		if err != nil {
			return err
		}
		fmt.Println()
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

func addonRunning(ctx context.Context, a addon.Addon, clusterName, namespace string) bool {
	status, err := a.Status(ctx, clusterName, namespace)
	return err == nil && status == "Running"
}

func addonNamespace(ref v1.AddonRef) string {
	if ref.Namespace == "" {
		return "default"
	}
	return ref.Namespace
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
