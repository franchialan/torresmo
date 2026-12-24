package cli

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/torresmo-dev/torresmo/internal/agent"
	"github.com/torresmo-dev/torresmo/internal/runtime"
	"github.com/torresmo-dev/torresmo/internal/runtime/docker"
	"github.com/torresmo-dev/torresmo/internal/runtime/podman"
	"github.com/torresmo-dev/torresmo/internal/storage/sqlite"
)

var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Check system requirements and diagnose issues",
	RunE: func(cmd *cobra.Command, args []string) error {
		fmt.Printf("🐷 Torresmo Doctor v%s\n\n", Version)

		ready := true

		// --- Runtime check ---
		fmt.Println("Runtime:")
		rtName, err := runtime.Detect()
		if err != nil {
			fmt.Println("  ✗ No container runtime found (install Docker or Podman)")
			ready = false
		} else {
			switch rtName {
			case "docker":
				ctx := context.Background()
				client, err := docker.New(ctx)
				if err != nil {
					fmt.Printf("  ⚠ Docker detected but daemon is not running\n")
					ready = false
				} else {
					info, err := client.Info(ctx)
					if err != nil {
						fmt.Printf("  ⚠ Docker connected but failed to get version\n")
					} else {
						fmt.Printf("  ✓ Docker v%s detected\n", info.Version)
					}
					fmt.Println("  ✓ Docker daemon is running")
				}
			case "podman":
				ctx := context.Background()
				client, err := podman.New(ctx)
				if err != nil {
					fmt.Printf("  ⚠ Podman detected but daemon is not running\n")
					ready = false
				} else {
					info, err := client.Info(ctx)
					if err != nil {
						fmt.Printf("  ⚠ Podman connected but failed to get version\n")
					} else {
						fmt.Printf("  ✓ Podman v%s detected\n", info.Version)
					}
					fmt.Println("  ✓ Podman daemon is running")
				}
			default:
				fmt.Printf("  ✓ %s detected\n", rtName)
			}
		}

		// --- Storage check ---
		fmt.Println("\nStorage:")
		dbPath, err := sqlite.DefaultDBPath()
		if err != nil {
			fmt.Printf("  ✗ Failed to determine database path: %v\n", err)
			ready = false
		} else {
			store, err := sqlite.New(dbPath)
			if err != nil {
				fmt.Printf("  ✗ Failed to open database: %v\n", err)
				ready = false
			} else {
				fmt.Printf("  ✓ Database at %s\n", dbPath)
				_ = store.Close()
			}
		}

		// --- Node image check ---
		if rt, err := getRuntime(); err == nil {
			fmt.Println("\nNode image:")
			if ok, _ := rt.ImageExists(context.Background(), "torresmo/node:latest"); ok {
				fmt.Println("  ✓ torresmo/node:latest is available")
			} else {
				fmt.Println("  ⚠ torresmo/node:latest not found: clusters fall back to plain alpine nodes")
				fmt.Println("    (no pods inside nodes). Build it with scripts/build-node-image.sh")
			}
		}

		// --- Agent check (optional: only the AI commands need it) ---
		fmt.Println("\nAgent (optional, for natural-language commands):")
		checkAgent()

		// --- Clusters check ---
		fmt.Println("\nClusters:")
		mgr, _, depsErr := initDeps()
		if depsErr != nil {
			fmt.Println("  ⚠ Cannot check clusters (runtime unavailable)")
		} else {
			clusters, err := mgr.ListClusters(context.Background())
			if err != nil {
				fmt.Printf("  ⚠ Failed to list clusters: %v\n", err)
			} else if len(clusters) == 0 {
				fmt.Println("  No clusters found")
			} else {
				for _, c := range clusters {
					mark := "•"
					if c.Phase != "Running" {
						mark = "⚠"
					}
					fmt.Printf("  %s %s (%s, %d/%d nodes ready)\n", mark, c.Name, c.Phase, c.ReadyNodes, c.Nodes)
				}
			}
		}

		// --- Overall ---
		fmt.Println()
		if !ready {
			fmt.Println("Overall: Not ready ✗")
			return fmt.Errorf("torresmo is not ready (see the checks above)")
		}
		fmt.Println("Overall: Ready ✓")
		return nil
	},
}

// checkAgent reports whether the Ollama server configured for the agent
// answers and has the configured model. The agent is optional, so problems
// are warnings and do not make the system "not ready".
func checkAgent() {
	cfg := agent.LoadConfig()
	if _, err := exec.LookPath("ollama"); err != nil {
		fmt.Println("  ⚠ Ollama not found (install from https://ollama.ai)")
	}
	client := agent.NewOllamaClient(cfg.ToOllamaConfig())
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	models, err := client.ListModels(ctx)
	if err != nil {
		fmt.Printf("  ⚠ Ollama server not reachable at %s (start it with: ollama serve)\n", cfg.Agent.BaseURL)
		return
	}
	fmt.Printf("  ✓ Ollama server at %s\n", cfg.Agent.BaseURL)
	for _, m := range models {
		if m == cfg.Agent.Model || strings.TrimSuffix(m, ":latest") == cfg.Agent.Model {
			fmt.Printf("  ✓ Model %s is available\n", cfg.Agent.Model)
			return
		}
	}
	fmt.Printf("  ⚠ Model %s not pulled (run: ollama pull %s)\n", cfg.Agent.Model, cfg.Agent.Model)
}

func init() {
	addCommand(doctorCmd)
}
