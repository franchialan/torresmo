package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/torresmo-dev/torresmo/internal/network"
)

var proxyCmd = &cobra.Command{
	Use:   "proxy <pod-name> <localPort:remotePort> [flags]",
	Short: "Start a local proxy to cluster services",
	Long: `Forward a local port to a pod, or use --auto to forward all services.

Examples:
  torresmo proxy my-redis 6379:6379
  torresmo proxy --auto --cluster dev
  torresmo proxy --auto --env`,
	Args: cobra.ArbitraryArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()

		clusterFlag, _ := cmd.Flags().GetString("cluster")
		clusterName, err := resolveCluster(clusterFlag)
		if err != nil {
			return err
		}

		autoMode, _ := cmd.Flags().GetBool("auto")
		envMode, _ := cmd.Flags().GetBool("env")
		namespace, _ := cmd.Flags().GetString("namespace")

		if autoMode {
			return runAutoProxy(ctx, clusterName, namespace, envMode)
		}

		if len(args) < 2 {
			return fmt.Errorf("usage: torresmo proxy <pod-name> <localPort:remotePort>")
		}

		podName := args[0]
		portMapping := args[1]

		localPort, remotePort, err := parsePortMapping(portMapping)
		if err != nil {
			return err
		}

		hf, err := newHostForwarder(clusterName)
		if err != nil {
			return err
		}

		pf, err := hf.pod(ctx, namespace, podName, remotePort, localPort)
		if err != nil {
			return fmt.Errorf("failed to start port-forward: %w", err)
		}
		defer hf.stop(pf)

		fmt.Printf("Forwarding localhost:%d → pod/%s:%d\n", pf.LocalPort, podName, remotePort)
		fmt.Println("Press Ctrl+C to stop.")

		ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
		defer stop()
		<-ctx.Done()

		fmt.Println("\nStopping port-forward...")
		return nil
	},
}

func parsePortMapping(mapping string) (localPort, remotePort int, err error) {
	parts := strings.SplitN(mapping, ":", 2)
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("port mapping must be in localPort:remotePort format (e.g., 6379:6379)")
	}
	localPort, err = strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, fmt.Errorf("invalid local port %q: %w", parts[0], err)
	}
	remotePort, err = strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, fmt.Errorf("invalid remote port %q: %w", parts[1], err)
	}
	return localPort, remotePort, nil
}

func runAutoProxy(ctx context.Context, clusterName, namespace string, envMode bool) error {
	o, err := getOrchestrator()
	if err != nil {
		return err
	}

	services, err := o.ListServices(ctx, clusterName, namespace)
	if err != nil {
		return fmt.Errorf("failed to list services: %w", err)
	}

	if len(services) == 0 {
		fmt.Println("No services found to forward.")
		return nil
	}

	hf, err := newHostForwarder(clusterName)
	if err != nil {
		return err
	}
	var active []*network.ActiveForward
	defer func() {
		for _, f := range active {
			hf.stop(f)
		}
	}()

	type autoServicePort struct {
		Name       string `json:"name"`
		Port       int    `json:"port"`
		TargetPort int    `json:"targetPort"`
		Protocol   string `json:"protocol"`
	}

	for i := range services {
		svc := &services[i]
		var ports []autoServicePort
		if svc.Ports != "" {
			if err := json.Unmarshal([]byte(svc.Ports), &ports); err != nil {
				fmt.Fprintf(os.Stderr, "warning: failed to parse ports for service %q: %v\n", svc.Name, err)
				continue
			}
		}

		var forwarded []envPort
		for _, p := range ports {
			pf, err := hf.service(ctx, svc, p.TargetPort, p.Port)
			if err != nil {
				fmt.Fprintf(os.Stderr, "warning: failed to forward port %d for service %q: %v\n", p.Port, svc.Name, err)
				continue
			}
			active = append(active, pf)
			forwarded = append(forwarded, envPort{Name: p.Name, TargetPort: p.TargetPort, LocalPort: pf.LocalPort})

			if !envMode {
				fmt.Printf("Forwarding localhost:%d → service/%s:%d\n", pf.LocalPort, svc.Name, p.TargetPort)
			}
		}
		if envMode {
			for _, line := range serviceEnvLines(svc.Name, forwarded) {
				fmt.Println(line)
			}
		}
	}

	if len(active) == 0 {
		return fmt.Errorf("no services could be forwarded")
	}

	if !envMode {
		fmt.Println("Press Ctrl+C to stop all forwards.")
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	<-ctx.Done()

	if !envMode {
		fmt.Println("\nStopping all port-forwards...")
	}
	return nil
}

type envPort struct {
	Name       string
	TargetPort int
	LocalPort  int
}

// serviceEnvLines renders the KEY=value lines for a forwarded service.
// <SVC>_PORT is always the first port; services with several ports also get
// one key per port, named after the port (<SVC>_<NAME>_PORT) or its number
// (<SVC>_PORT_<n>), so no key is ever emitted twice.
func serviceEnvLines(service string, ports []envPort) []string {
	if len(ports) == 0 {
		return nil
	}
	key := envKey(service)
	lines := []string{
		key + "_HOST=127.0.0.1",
		fmt.Sprintf("%s_PORT=%d", key, ports[0].LocalPort),
	}
	if len(ports) == 1 {
		return lines
	}
	seen := map[string]bool{key + "_PORT": true}
	for _, p := range ports {
		k := fmt.Sprintf("%s_PORT_%d", key, p.TargetPort)
		if p.Name != "" {
			k = key + "_" + envKey(p.Name) + "_PORT"
		}
		if seen[k] {
			k = fmt.Sprintf("%s_PORT_%d", key, p.TargetPort)
		}
		if seen[k] {
			continue
		}
		seen[k] = true
		lines = append(lines, fmt.Sprintf("%s=%d", k, p.LocalPort))
	}
	return lines
}

// envKey turns a name into an environment variable fragment (e.g. my-api → MY_API).
func envKey(name string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(name) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func init() {
	proxyCmd.Flags().String("cluster", "", "cluster name")
	proxyCmd.Flags().StringP("namespace", "n", "default", "namespace")
	proxyCmd.Flags().Bool("auto", false, "auto-forward all services")
	proxyCmd.Flags().Bool("env", false, "output in KEY=value format (with --auto)")
	addCommand(proxyCmd)
}
