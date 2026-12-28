package cli

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/torresmo-dev/torresmo/internal/addon"
	"github.com/torresmo-dev/torresmo/internal/addon/builtin"
	"github.com/torresmo-dev/torresmo/internal/addon/community"
	"github.com/torresmo-dev/torresmo/internal/agent"
	"github.com/torresmo-dev/torresmo/internal/cluster"
	"github.com/torresmo-dev/torresmo/internal/orchestrator"
	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/runtime/docker"
	"github.com/torresmo-dev/torresmo/internal/runtime/podman"
	"github.com/torresmo-dev/torresmo/internal/storage"
	"github.com/torresmo-dev/torresmo/internal/storage/sqlite"
)

var (
	Version = "0.1.0-dev"
	Commit  = "none"
	Date    = "unknown"
)

var rootCmd = &cobra.Command{
	Use:   "torresmo",
	Short: "A container orchestrator for local development",
	Long: `Torresmo is a container orchestrator for local development.

It runs on top of Docker or Podman and gives you Kubernetes-style
multi-node clusters, one-command addon installs (Redis, Postgres,
Istio, Prometheus, …), local CI/CD pipelines, and an AI-powered
agent mode — all without leaving your laptop.`,
	Args: cobra.ArbitraryArgs,
	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		// Future: load config, detect runtime, etc.
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			return cmd.Help()
		}
		query := strings.Join(args, " ")

		ag, err := initAgent("")
		if err != nil {
			return err
		}

		fmt.Printf("🐷 %s\n\n", query)

		result, err := ag.Execute(context.Background(), query)
		if err != nil {
			return fmt.Errorf("agent: %w", err)
		}

		fmt.Println(result)
		return nil
	},
	SilenceUsage:  true,
	SilenceErrors: true,
}

// knownCommands is populated by init() in each subcommand file.
var knownCommands []*cobra.Command

func addCommand(cmd *cobra.Command) {
	knownCommands = append(knownCommands, cmd)
}

// Execute runs the root command.
func Execute() error {
	for _, cmd := range knownCommands {
		rootCmd.AddCommand(cmd)
	}
	return rootCmd.Execute()
}

var (
	initOnce      sync.Once
	initErr       error
	clusterMgr    *cluster.Manager
	storeClient   storage.Store
	orch          *orchestrator.Orchestrator
	runtimeClient runtime.ContainerRuntime
	addonRegistry *addon.Registry

	agentClient  *agent.Agent
	ollamaClient *agent.OllamaClient
)

func initDeps() (*cluster.Manager, storage.Store, error) {
	initOnce.Do(func() {
		dbPath, err := sqlite.DefaultDBPath()
		if err != nil {
			initErr = fmt.Errorf("failed to determine database path: %w", err)
			return
		}
		storeClient, err = sqlite.New(dbPath)
		if err != nil {
			initErr = fmt.Errorf("failed to open storage: %w", err)
			return
		}

		rtName, err := runtime.Detect()
		if err != nil {
			initErr = err
			return
		}

		var rt runtime.ContainerRuntime
		switch rtName {
		case "docker":
			rt, err = docker.New(context.Background())
			if err != nil {
				initErr = fmt.Errorf("failed to connect to Docker: %w", err)
				return
			}
		case "podman":
			rt, err = podman.New(context.Background())
			if err != nil {
				initErr = fmt.Errorf("failed to connect to Podman: %w", err)
				return
			}
		default:
			initErr = fmt.Errorf("runtime %q is not yet supported", rtName)
			return
		}

		clusterMgr = cluster.NewManager(rt, storeClient)
		orch = orchestrator.New(rt, storeClient)
		runtimeClient = rt

		addonRegistry = addon.NewRegistry(orch, storeClient)
		builtin.RegisterAll(addonRegistry, orch, storeClient)

		// Register community addons
		_ = community.RegisterAll(addonRegistry, orch, storeClient)
	})
	return clusterMgr, storeClient, initErr
}

// initAgent connects to the configured Ollama model; model, when set, overrides it.
func initAgent(model string) (*agent.Agent, error) {
	cfg := agent.LoadConfig()
	if model != "" {
		cfg.Agent.Model = model
	}

	ollamaClient = agent.NewOllamaClient(cfg.ToOllamaConfig())

	if !ollamaClient.IsAvailable(context.Background()) {
		fmt.Fprintf(os.Stderr, "\nInstall Ollama from https://ollama.ai and run:\n  ollama pull %s\n", cfg.Agent.Model)
		return nil, fmt.Errorf("ollama is not available at %s", cfg.Agent.BaseURL)
	}

	_, _, err := initDeps()
	if err != nil {
		return nil, err
	}

	agentClient = agent.NewAgent(ollamaClient, clusterMgr, orch, storeClient, addonRegistry)
	return agentClient, nil
}

func getOrchestrator() (*orchestrator.Orchestrator, error) {
	_, _, err := initDeps()
	if err != nil {
		return nil, err
	}
	return orch, nil
}

func getRuntime() (runtime.ContainerRuntime, error) {
	_, _, err := initDeps()
	if err != nil {
		return nil, err
	}
	return runtimeClient, nil
}

func getAddonRegistry() (*addon.Registry, error) {
	_, _, err := initDeps()
	if err != nil {
		return nil, err
	}
	return addonRegistry, nil
}

// resolveCluster returns the cluster name, using the flag if provided,
// then checking the active context, then auto-selecting if there is exactly one cluster.
// nodesIgnored explains why node counts no longer have an effect.
const nodesIgnored = "nodes are not used since v0.9: pods run directly on the container runtime"

func warnNodesIgnored(source string) {
	fmt.Fprintf(os.Stderr, "⚠ %s: \"nodes\" is ignored (%s)\n", source, nodesIgnored)
}

// resolveCluster returns the cluster to act on (the flag, else the active
// context, else the only cluster) and refuses clusters created before v0.9.
func resolveCluster(flagValue string) (string, error) {
	name, err := resolveClusterAllowLegacy(flagValue)
	if err != nil {
		return "", err
	}
	if err := refuseLegacyCluster(name); err != nil {
		return "", err
	}
	return name, nil
}

// refuseLegacyCluster fails for a cluster whose pods run inside the
// Docker-in-Docker nodes of Torresmo before v0.9, and explains how to move it.
func refuseLegacyCluster(name string) error {
	mgr, _, err := initDeps()
	if err != nil {
		return err
	}
	legacy, err := mgr.IsLegacy(context.Background(), name)
	if err != nil || !legacy {
		return nil
	}
	return fmt.Errorf(`cluster %q was created by Torresmo before v0.9, whose pods ran inside cluster nodes; recreate it:
  torresmo snapshot create --cluster %[1]s --name %[1]s-pre-0.9   # its configuration: addons, deployments, services
  torresmo delete cluster %[1]s
  torresmo snapshot restore %[1]s-pre-0.9                           # creates the cluster again
Container data (e.g. database contents) is not kept`, name)
}

// resolveClusterAllowLegacy is resolveCluster without the pre-v0.9 check, for
// the commands that move such a cluster (snapshot create, share export).
func resolveClusterAllowLegacy(flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}

	// Check active context
	if ctx := cluster.GetContext(); ctx != "" {
		return ctx, nil
	}

	mgr, _, err := initDeps()
	if err != nil {
		return "", err
	}
	clusters, err := mgr.ListClusters(context.Background())
	if err != nil {
		return "", err
	}
	if len(clusters) == 0 {
		return "", fmt.Errorf("no clusters found; create one with 'torresmo create cluster'")
	}
	if len(clusters) == 1 {
		return clusters[0].Name, nil
	}
	return "", fmt.Errorf("multiple clusters found; use --cluster to specify one or set context with 'torresmo context set <name>'")
}

// resolveClusterOptional is like resolveCluster but returns an empty cluster
// name instead of an error when no cluster exists. Used by commands that can
// operate on a global view (workflows, pipelines) in addition to a cluster.
func resolveClusterOptional(flagValue string) (string, error) {
	if flagValue != "" {
		return resolveCluster(flagValue)
	}
	if ctx := cluster.GetContext(); ctx != "" {
		return resolveCluster(ctx)
	}
	mgr, _, err := initDeps()
	if err != nil {
		return "", err
	}
	clusters, err := mgr.ListClusters(context.Background())
	if err != nil {
		return "", err
	}
	switch len(clusters) {
	case 0:
		return "", nil
	case 1:
		return resolveCluster(clusters[0].Name)
	default:
		return "", fmt.Errorf("multiple clusters found; use --cluster to specify one or set context with 'torresmo context set <name>'")
	}
}
