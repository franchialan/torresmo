package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/spf13/cobra"

	"github.com/torresmo-dev/torresmo/internal/benchmark"
)

var benchmarkCmd = &cobra.Command{
	Use:   "benchmark",
	Short: "Run performance benchmarks on the cluster",
}

var benchmarkRedisCmd = &cobra.Command{
	Use:   "redis",
	Short: "Benchmark a Redis instance in the cluster",
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stopSignals()

		clusterFlag, _ := cmd.Flags().GetString("cluster")
		clusterName, err := resolveCluster(clusterFlag)
		if err != nil {
			return err
		}

		namespace, _ := cmd.Flags().GetString("namespace")
		duration, _ := cmd.Flags().GetDuration("duration")
		concurrency, _ := cmd.Flags().GetInt("concurrency")

		target, cleanup, err := benchmarkTarget(ctx, clusterName, namespace, "redis-0", 6379)
		if err != nil {
			return err
		}
		defer cleanup()
		fmt.Printf("Running benchmark against redis at %s...\n", target)

		result, err := benchmark.BenchmarkRedis(ctx, benchmark.Options{
			Target:      target,
			Duration:    duration,
			Concurrency: concurrency,
		})
		if err != nil {
			return fmt.Errorf("benchmark failed: %w", err)
		}

		fmt.Println()
		fmt.Print(benchmark.FormatResult(result))
		return benchmarkVerdict(result)
	},
}

var benchmarkPostgresCmd = &cobra.Command{
	Use:   "postgres",
	Short: "Benchmark a Postgres instance in the cluster",
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stopSignals()

		clusterFlag, _ := cmd.Flags().GetString("cluster")
		clusterName, err := resolveCluster(clusterFlag)
		if err != nil {
			return err
		}

		namespace, _ := cmd.Flags().GetString("namespace")
		duration, _ := cmd.Flags().GetDuration("duration")
		concurrency, _ := cmd.Flags().GetInt("concurrency")

		target, cleanup, err := benchmarkTarget(ctx, clusterName, namespace, "postgres-0", 5432)
		if err != nil {
			return err
		}
		defer cleanup()
		fmt.Printf("Running benchmark against postgres at %s...\n", target)

		result, err := benchmark.BenchmarkPostgres(ctx, benchmark.Options{
			Target:      target,
			Duration:    duration,
			Concurrency: concurrency,
		})
		if err != nil {
			return fmt.Errorf("benchmark failed: %w", err)
		}

		fmt.Println()
		fmt.Print(benchmark.FormatResult(result))
		return benchmarkVerdict(result)
	},
}

var benchmarkHTTPCmd = &cobra.Command{
	Use:   "http <pod-name>",
	Short: "Benchmark an HTTP endpoint in the cluster",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stopSignals()
		podName := args[0]

		clusterFlag, _ := cmd.Flags().GetString("cluster")
		clusterName, err := resolveCluster(clusterFlag)
		if err != nil {
			return err
		}

		namespace, _ := cmd.Flags().GetString("namespace")
		duration, _ := cmd.Flags().GetDuration("duration")
		concurrency, _ := cmd.Flags().GetInt("concurrency")
		port, _ := cmd.Flags().GetInt("port")
		path, _ := cmd.Flags().GetString("path")
		method, _ := cmd.Flags().GetString("method")

		target, cleanup, err := benchmarkTarget(ctx, clusterName, namespace, podName, port)
		if err != nil {
			return err
		}
		defer cleanup()
		fmt.Printf("Running benchmark against http at %s...\n", target)

		result, err := benchmark.BenchmarkHTTP(ctx, benchmark.Options{
			Target:      target,
			Duration:    duration,
			Concurrency: concurrency,
			Path:        path,
			Method:      method,
		})
		if err != nil {
			return fmt.Errorf("benchmark failed: %w", err)
		}

		fmt.Println()
		fmt.Print(benchmark.FormatResult(result))
		return benchmarkVerdict(result)
	},
}

// benchmarkVerdict makes the command fail when nothing was measured or the
// error rate is too high, so scripts and CI notice.
func benchmarkVerdict(r *benchmark.Result) error {
	if r.Healthy() {
		return nil
	}
	return fmt.Errorf("benchmark unhealthy: %d of %d operations failed", r.FailedOps, r.TotalOps)
}

// benchmarkTarget exposes a pod port on the host loopback interface so the
// benchmark, which runs on the host, can reach it.
func benchmarkTarget(ctx context.Context, clusterName, namespace, podName string, port int) (string, func(), error) {
	hf, err := newHostForwarder(clusterName)
	if err != nil {
		return "", nil, err
	}
	fwd, err := hf.pod(ctx, namespace, podName, port, 0)
	if err != nil {
		return "", nil, fmt.Errorf("benchmark setup: %w", err)
	}
	return fmt.Sprintf("127.0.0.1:%d", fwd.LocalPort), func() { hf.stop(fwd) }, nil
}

func init() {
	benchmarkRedisCmd.Flags().StringP("namespace", "n", "default", "Namespace")
	benchmarkRedisCmd.Flags().String("cluster", "", "Cluster name")
	benchmarkRedisCmd.Flags().Duration("duration", 10*time.Second, "Benchmark duration")
	benchmarkRedisCmd.Flags().Int("concurrency", 10, "Number of concurrent workers")

	benchmarkPostgresCmd.Flags().StringP("namespace", "n", "default", "Namespace")
	benchmarkPostgresCmd.Flags().String("cluster", "", "Cluster name")
	benchmarkPostgresCmd.Flags().Duration("duration", 10*time.Second, "Benchmark duration")
	benchmarkPostgresCmd.Flags().Int("concurrency", 5, "Number of concurrent workers")

	benchmarkHTTPCmd.Flags().StringP("namespace", "n", "default", "Namespace")
	benchmarkHTTPCmd.Flags().String("cluster", "", "Cluster name")
	benchmarkHTTPCmd.Flags().Duration("duration", 10*time.Second, "Benchmark duration")
	benchmarkHTTPCmd.Flags().Int("concurrency", 10, "Number of concurrent workers")
	benchmarkHTTPCmd.Flags().Int("port", 80, "Target port")
	benchmarkHTTPCmd.Flags().String("path", "/", "HTTP path")
	benchmarkHTTPCmd.Flags().String("method", "GET", "HTTP method")

	benchmarkCmd.AddCommand(benchmarkRedisCmd)
	benchmarkCmd.AddCommand(benchmarkPostgresCmd)
	benchmarkCmd.AddCommand(benchmarkHTTPCmd)
	addCommand(benchmarkCmd)
}
