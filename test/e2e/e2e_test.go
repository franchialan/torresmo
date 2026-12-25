//go:build dockere2e

// Package e2e runs the torresmo binary against a real Docker daemon, the way
// a user does, and checks that every test leaves the daemon as it found it.
//
//	go test -tags=dockere2e -count=1 -v ./test/e2e/
//
// Tests run one after another (the leftover check compares the daemon's
// containers, networks and volumes before and after each test), each with its
// own HOME, so they never touch the user's clusters.
package e2e

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var torresmo string // path of the binary under test

func TestMain(m *testing.M) {
	if err := exec.Command("docker", "info").Run(); err != nil {
		fmt.Println("skipping: no Docker daemon")
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("", "torresmo-e2e-bin")
	if err != nil {
		panic(err)
	}
	torresmo = filepath.Join(dir, "torresmo")
	build := exec.Command("go", "build", "-o", torresmo, "../../cmd/torresmo")
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// env is a cluster created for one test, in an isolated HOME.
type env struct {
	t       *testing.T
	home    string
	cluster string
}

// newEnv creates a cluster and registers its deletion, followed by a check
// that no container, network or volume created during the test is left.
func newEnv(t *testing.T, cluster string, addons ...string) *env {
	t.Helper()
	e := envFor(t, cluster)
	e.must("create", "cluster", "--name", cluster)
	for _, a := range addons {
		e.must("addon", "install", a, "--cluster", cluster)
	}
	return e
}

// envFor registers the cleanup and leftover check of a cluster the test
// creates itself (e.g. with up).
func envFor(t *testing.T, cluster string) *env {
	t.Helper()
	before := dockerObjects(t)
	e := &env{t: t, home: t.TempDir(), cluster: cluster}
	t.Cleanup(func() {
		_, _ = e.tm("delete", "cluster", cluster)
		eventually(t, 30*time.Second, func() error {
			if left := diff(dockerObjects(t), before); len(left) > 0 {
				return fmt.Errorf("left behind: %s", strings.Join(left, ", "))
			}
			return nil
		})
	})
	return e
}

func (e *env) cmd(args ...string) *exec.Cmd {
	c := exec.Command(torresmo, args...)
	c.Env = append(os.Environ(), "HOME="+e.home)
	if os.Getenv("DOCKER_CONFIG") == "" {
		if home, err := os.UserHomeDir(); err == nil {
			c.Env = append(c.Env, "DOCKER_CONFIG="+filepath.Join(home, ".docker"))
		}
	}
	return c
}

func (e *env) tm(args ...string) (string, error) {
	out, err := e.cmd(args...).CombinedOutput()
	return string(out), err
}

func (e *env) must(args ...string) string {
	e.t.Helper()
	out, err := e.tm(args...)
	if err != nil {
		e.t.Fatalf("torresmo %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// sh runs a shell script in a pod and returns its trimmed output and error.
func (e *env) sh(namespace, pod, script string) (string, error) {
	out, err := e.tm("exec", "--cluster", e.cluster, "-n", namespace, pod, "--", "sh", "-c", script)
	return strings.TrimSpace(out), err
}

func (e *env) apply(manifest string) {
	e.t.Helper()
	f := filepath.Join(e.t.TempDir(), "manifest.yaml")
	if err := os.WriteFile(f, []byte(manifest), 0o644); err != nil {
		e.t.Fatal(err)
	}
	e.must("apply", "--cluster", e.cluster, "-f", f)
}

// waitRunning waits until a pod reports Running.
func (e *env) waitRunning(namespace, pod string) {
	e.t.Helper()
	eventually(e.t, 90*time.Second, func() error {
		out, _ := e.tm("get", "pods", "--cluster", e.cluster)
		for _, line := range strings.Split(out, "\n") {
			f := strings.Fields(line)
			if len(f) >= 4 && f[0] == namespace && f[1] == pod {
				if f[3] == "Running" {
					return nil
				}
				return fmt.Errorf("%s/%s is %s", namespace, pod, f[3])
			}
		}
		return fmt.Errorf("%s/%s not listed", namespace, pod)
	})
}

// podsOf returns the pods whose name starts with prefix.
func (e *env) podsOf(prefix string) []string {
	out, _ := e.tm("get", "pods", "--cluster", e.cluster)
	var pods []string
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) >= 2 && strings.HasPrefix(f[1], prefix) {
			pods = append(pods, f[1])
		}
	}
	return pods
}

func eventually(t *testing.T, timeout time.Duration, fn func() error) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		err := fn()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after %s: %v", timeout, err)
		}
		time.Sleep(time.Second)
	}
}

// dockerObjects lists the daemon's containers, networks and volumes.
func dockerObjects(t *testing.T) []string {
	t.Helper()
	var all []string
	for _, kind := range []string{"container", "network", "volume"} {
		args := []string{kind, "ls", "-q"}
		if kind == "container" {
			args = append(args, "-a")
		}
		out, err := exec.Command("docker", args...).Output()
		if err != nil {
			t.Fatalf("docker %s: %v", strings.Join(args, " "), err)
		}
		for _, id := range strings.Fields(string(out)) {
			all = append(all, kind+":"+id)
		}
	}
	return all
}

// sharedCaches are created once and reused by every later run, like pulled
// images: act's tool cache (e.g. the Go that setup-go installs).
var sharedCaches = []string{"volume:act-toolcache"}

func diff(now, before []string) []string {
	var extra []string
	for _, o := range now {
		if !slices.Contains(before, o) && !slices.Contains(sharedCaches, o) {
			extra = append(extra, o)
		}
	}
	return extra
}

// echoServer is a pod spec answering "from <hostname>" on port 8080.
const echoServer = `{name: s, image: alpine:3.19, command: [sh, -c, 'while true; do echo "from $HOSTNAME" | nc -l -p 8080; done'], ports: [{containerPort: 8080}]}`

const sleeper = `[sleep, "3600"]`

// --- tests -------------------------------------------------------------------

// Service names resolve from musl (Alpine) and glibc (Debian) clients; short
// names only inside the service's namespace; pods resolve by <pod>.<ns>.
func TestServiceDNS(t *testing.T) {
	e := newEnv(t, "e2e-dns", "redis")
	e.apply(`apiVersion: v1
kind: Pod
metadata: {name: alpine, namespace: default}
spec: {containers: [{name: c, image: alpine:3.19, command: ` + sleeper + `}]}
---
apiVersion: v1
kind: Pod
metadata: {name: debian, namespace: default}
spec: {containers: [{name: c, image: debian:bookworm-slim, command: ` + sleeper + `}]}
---
apiVersion: v1
kind: Pod
metadata: {name: other, namespace: jobs}
spec: {containers: [{name: c, image: alpine:3.19, command: ` + sleeper + `}]}
`)
	for _, p := range [][2]string{{"default", "redis-0"}, {"default", "alpine"}, {"default", "debian"}, {"jobs", "other"}} {
		e.waitRunning(p[0], p[1])
	}

	redisIP, err := e.sh("default", "alpine", "getent hosts redis.default | cut -d' ' -f1")
	if err != nil || net.ParseIP(redisIP) == nil {
		t.Fatalf("redis.default from alpine: %q %v", redisIP, err)
	}
	for _, client := range []string{"alpine", "debian"} {
		for _, name := range []string{"redis", "redis.default", "redis.default.svc", "redis.default.svc.torresmo.local"} {
			if out, err := e.sh("default", client, "getent hosts "+name); err != nil || !strings.Contains(out, ".") {
				t.Errorf("%s from %s (same namespace): %q %v", name, client, out, err)
			}
		}
	}
	if out, err := e.sh("default", "alpine", "echo PING | nc -w 2 redis 6379"); err != nil || !strings.Contains(out, "PONG") {
		t.Errorf("redis:6379 from alpine: %q %v", out, err)
	}
	if out, err := e.sh("jobs", "other", "getent hosts redis.default | cut -d' ' -f1"); err != nil || out != redisIP {
		t.Errorf("redis.default from another namespace = %q %v, want %s", out, err, redisIP)
	}
	if out, err := e.sh("jobs", "other", "getent hosts redis"); err == nil {
		t.Errorf("the short name resolved from another namespace: %q", out)
	}
	if out, err := e.sh("jobs", "other", "getent hosts debian.default"); err != nil || out == "" {
		t.Errorf("pod name debian.default from another namespace: %q %v", out, err)
	}
}

// Replicas listen on the same port; a service mapping 80 to 8080 is served
// by a relay that spreads connections; without the remap the pods are reached
// directly.
func TestReplicasAndPortRemap(t *testing.T) {
	e := newEnv(t, "e2e-remap")
	web := func(port, target string) string {
		return `apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: default}
spec:
  replicas: 2
  template:
    metadata: {labels: {app: web}}
    spec: {containers: [` + echoServer + `]}
---
apiVersion: v1
kind: Service
metadata: {name: web, namespace: default}
spec: {selector: {app: web}, ports: [{port: ` + port + `, targetPort: ` + target + `}]}
---
apiVersion: v1
kind: Pod
metadata: {name: client, namespace: default}
spec: {containers: [{name: c, image: alpine:3.19, command: ` + sleeper + `}]}
`
	}
	e.apply(web("80", "8080"))
	e.waitRunning("default", "client")
	pods := e.podsOf("web-")
	if len(pods) != 2 {
		t.Fatalf("replicas = %v", pods)
	}
	for _, p := range pods {
		e.waitRunning("default", p)
	}

	seen := map[string]bool{}
	eventually(t, 60*time.Second, func() error {
		out, _ := e.sh("default", "client", "for i in $(seq 1 12); do nc -w 1 web 80; done")
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, "from ") {
				seen[line] = true
			}
		}
		if len(seen) < 2 {
			return fmt.Errorf("answers through web:80: %v, want both replicas", seen)
		}
		return nil
	})
	if out, err := e.sh("default", "client", "nc -w 1 web.default.svc.torresmo.local 80"); err != nil || !strings.HasPrefix(out, "from ") {
		t.Errorf("FQDN on the service port: %q %v", out, err)
	}

	// Without a remap, the relay goes away and the pods serve the name.
	e.apply(web("8080", "8080"))
	eventually(t, 30*time.Second, func() error {
		out, _ := exec.Command("docker", "ps", "-aq", "--filter", "label=torresmo.dev/service-relay=web", "--filter", "label=torresmo.dev/cluster="+e.cluster).Output()
		if len(bytes.TrimSpace(out)) > 0 {
			return fmt.Errorf("relay still present")
		}
		return nil
	})
	if out, err := e.sh("default", "client", "nc -w 1 web 8080"); err != nil || !strings.HasPrefix(out, "from ") {
		t.Errorf("web:8080 without a relay: %q %v", out, err)
	}
}

// proxy --auto --env exposes services on the host's loopback.
func TestProxyFromTheHost(t *testing.T) {
	e := newEnv(t, "e2e-proxy", "redis")
	e.waitRunning("default", "redis-0")

	proxy := e.cmd("proxy", "--auto", "--env", "--cluster", e.cluster)
	var out bytes.Buffer
	proxy.Stdout = &out
	if err := proxy.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = proxy.Process.Signal(os.Interrupt)
		_ = proxy.Wait()
	}()

	var port string
	eventually(t, 60*time.Second, func() error {
		for _, line := range strings.Split(out.String(), "\n") {
			if p, ok := strings.CutPrefix(line, "REDIS_PORT="); ok {
				port = p
				return nil
			}
		}
		return fmt.Errorf("no REDIS_PORT in %q", out.String())
	})
	eventually(t, 30*time.Second, func() error {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 2*time.Second)
		if err != nil {
			return err
		}
		defer func() { _ = c.Close() }()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := c.Write([]byte("PING\r\n")); err != nil {
			return err
		}
		buf := make([]byte, 16)
		n, _ := c.Read(buf)
		if !strings.Contains(string(buf[:n]), "PONG") {
			return fmt.Errorf("redis through the proxy answered %q", buf[:n])
		}
		return nil
	})
}

// Re-applying an unchanged file is a no-op; a changed image replaces the
// pods; deployments and services can be deleted.
func TestReapplyAndDelete(t *testing.T) {
	e := newEnv(t, "e2e-reapply")
	manifest := func(image string) string {
		return `apiVersion: v1
kind: Pod
metadata: {name: tool, namespace: default}
spec: {containers: [{name: c, image: ` + image + `, command: ` + sleeper + `}]}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: default}
spec:
  replicas: 2
  template:
    metadata: {labels: {app: web}}
    spec: {containers: [{name: s, image: ` + image + `, command: ` + sleeper + `}]}
---
apiVersion: v1
kind: Service
metadata: {name: web, namespace: default}
spec: {selector: {app: web}, ports: [{port: 80, targetPort: 80}]}
`
	}
	containers := func() string {
		out, _ := exec.Command("docker", "ps", "--filter", "label=torresmo.dev/cluster="+e.cluster, "--format", "{{.Names}}={{.Image}}").Output()
		lines := strings.Fields(string(out))
		slices.Sort(lines)
		return strings.Join(lines, " ")
	}

	e.apply(manifest("alpine:3.19"))
	first := containers()
	e.apply(manifest("alpine:3.19"))
	if got := containers(); got != first {
		t.Errorf("re-applying an unchanged file changed the containers:\n%s\n%s", first, got)
	}
	e.apply(manifest("alpine:3.20"))
	if got := containers(); strings.Contains(got, "alpine:3.19") || strings.Count(got, "alpine:3.20") != 3 {
		t.Errorf("after changing the image: %s", got)
	}
	e.must("delete", "service", "web", "--cluster", e.cluster)
	// Its pods run sleep, which ignores SIGTERM as PID 1: they are killed
	// after the short grace period instead of the runtime's 10 seconds each.
	start := time.Now()
	e.must("delete", "deployment", "web", "--cluster", e.cluster)
	if took := time.Since(start); took > 9*time.Second {
		t.Errorf("deleting 2 pods took %s", took.Round(time.Second))
	}
	if out, err := e.tm("delete", "deployment", "web", "--cluster", e.cluster); err == nil || !strings.Contains(out, "not found") {
		t.Errorf("deleting a missing deployment: %q %v", out, err)
	}
	if pods := e.podsOf("web-"); len(pods) != 0 {
		t.Errorf("pods left after delete deployment: %v", pods)
	}
}

// A pipeline target with addons runs on the cluster network.
func TestPipelineWithAddons(t *testing.T) {
	e := newEnv(t, "e2e-pipeline")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Torresmofile"), []byte(`version = "1"
target "integration" {
  from_image = "alpine:3.19"
  addons     = ["redis"]
  run "echo PING | nc -w 2 redis.default 6379 | grep PONG" {}
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	c := e.cmd("pipeline", "run", "--cluster", e.cluster)
	c.Dir = dir
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("pipeline: %v\n%s", err, out)
	}
}

// Workflow jobs run by act reach the cluster's services with --cluster.
func TestWorkflowJobsReachTheCluster(t *testing.T) {
	if _, err := exec.LookPath("act"); err != nil {
		t.Skip("act is not installed")
	}
	e := newEnv(t, "e2e-workflow", "redis")
	e.waitRunning("default", "redis-0")
	dir := t.TempDir()
	write := func(name, content string) {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A small job image instead of act's 1.6 GB default.
	write(".actrc", "-P ubuntu-latest=alpine:3.19\n")
	write(".github/workflows/ci.yml", `name: ci
on: push
jobs:
  reach:
    runs-on: ubuntu-latest
    defaults:
      run:
        shell: sh
    steps:
      - run: echo PING | nc -w 2 redis.default 6379 | grep PONG
`)
	git := exec.Command("sh", "-c", "git init -q && git -c commit.gpgsign=false -c user.email=e2e@torresmo -c user.name=e2e commit -q --allow-empty -m init")
	git.Dir = dir
	if out, err := git.CombinedOutput(); err != nil {
		t.Fatalf("git: %v\n%s", err, out)
	}

	run := func(args ...string) (string, error) {
		c := e.cmd(append([]string{"workflow", "run", "ci.yml"}, args...)...)
		c.Dir = dir
		c.Env = slices.DeleteFunc(c.Env, func(v string) bool { return strings.HasPrefix(v, "GITHUB_TOKEN=") })
		out, err := c.CombinedOutput()
		return string(out), err
	}
	if out, err := run("--cluster", e.cluster); err != nil {
		t.Fatalf("with --cluster: %v\n%s", err, out)
	}
	if out, err := run(); err == nil {
		t.Errorf("without --cluster the job reached the cluster:\n%s", out)
	}
}

// A snapshot restores a deleted cluster's configuration.
func TestSnapshotRestore(t *testing.T) {
	e := newEnv(t, "e2e-snapshot", "redis")
	e.waitRunning("default", "redis-0")
	e.must("snapshot", "create", "--cluster", e.cluster, "--name", "e2e-snap")
	e.must("delete", "cluster", e.cluster)
	e.must("snapshot", "restore", "e2e-snap")
	e.waitRunning("default", "redis-0")
	if out, err := e.sh("default", "redis-0", "redis-cli ping"); err != nil || out != "PONG" {
		t.Errorf("restored redis: %q %v", out, err)
	}
}

// up waits for the addons, applies server args and runs init steps (with a
// stdin file) once; running it again reuses the environment without
// repeating them. A failing step fails up with its output.
func TestUpWithInitAndArgs(t *testing.T) {
	e := envFor(t, "e2e-up")
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("init.sql", "CREATE TABLE runs (n int); INSERT INTO runs VALUES (1);\n")
	write("env.yaml", `apiVersion: torresmo.io/v1
kind: Environment
metadata: {name: e2e-up}
spec:
  addons:
    - name: postgres
      config: {user: app, password: app, database: app}
      args: ["-c", "max_connections=123"]
      init:
        - run: psql -U app -d app -v ON_ERROR_STOP=1
          stdin: init.sql
    - name: redis
      init:
        - run: redis-cli set seeded yes
`)
	up := func(file string) (string, error) {
		c := e.cmd("up", "-f", filepath.Join(dir, file))
		out, err := c.CombinedOutput()
		return string(out), err
	}

	if out, err := up("env.yaml"); err != nil {
		t.Fatalf("up: %v\n%s", err, out)
	}
	// up returned, so the services accept connections already.
	if out, err := e.sh("default", "postgres-0", "psql -U app -d app -tAc 'show max_connections'"); err != nil || out != "123" {
		t.Errorf("max_connections = %q %v, want 123 (args)", out, err)
	}
	count := func() string {
		out, _ := e.sh("default", "postgres-0", "psql -U app -d app -tAc 'select count(*) from runs'")
		return out
	}
	if got := count(); got != "1" {
		t.Errorf("rows from init.sql = %q, want 1", got)
	}
	if out, err := e.sh("default", "redis-0", "redis-cli get seeded"); err != nil || out != "yes" {
		t.Errorf("redis init: %q %v", out, err)
	}

	out, err := up("env.yaml")
	if err != nil {
		t.Fatalf("second up: %v\n%s", err, out)
	}
	if !strings.Contains(out, "reusing it") || !strings.Contains(out, "postgres already installed") {
		t.Errorf("second up did not reuse the environment:\n%s", out)
	}
	if got := count(); got != "1" {
		t.Errorf("rows after a second up = %q, want 1 (init must not run again)", got)
	}

	write("bad.yaml", `apiVersion: torresmo.io/v1
kind: Environment
metadata: {name: e2e-up}
spec:
  addons:
    - name: vault
      init:
        - run: echo broken-step; exit 7
`)
	out, err = up("bad.yaml")
	if err == nil || !strings.Contains(out, "exited with code 7") || !strings.Contains(out, "broken-step") {
		t.Errorf("a failing init step: err=%v\n%s", err, out)
	}
}
