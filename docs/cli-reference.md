# CLI Reference

Complete reference for all `torresmo` commands, organized by category.

## Global Flags

These flags are available on most commands:

| Flag | Short | Description |
|------|-------|-------------|
| `--cluster <name>` | | Target cluster (defaults to current) |
| `--verbose` | | Enable verbose output |
| `--output <format>` | `-o` | Output format: `table`, `json`, `yaml` |

---

## Cluster Management

### `torresmo create cluster`

Create a new cluster.

```bash
torresmo create cluster [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--name <name>` | | Cluster name (required, unless `-f` or a template provides it) |
| `--profile <name>` | | Resource profile: CPU and memory limit of each pod (see [Profiles](#profiles)) |
| `--template <name>` | `-t` | Template with pre-configured addons |
| `--pod-cidr <cidr>` | | Pod CIDR range. By default the first free `/16` from `10.244.0.0/16` to `10.254.0.0/16` is used, so several clusters can run side by side |
| `-f <file>` | | Create from a cluster manifest file |
| `--nodes <n>` | | **Deprecated, ignored**: pods run directly on the container runtime since v0.9 |

A cluster is its networks and its record: no container runs until you add an addon or a pod. Several clusters can run side by side. See [how it runs](environments.md#how-it-runs).

```bash
# Create a cluster with the fullstack template
torresmo create cluster --name dev -t fullstack

# Create from a manifest file
torresmo create cluster -f cluster.yaml
```

### `torresmo create namespace`

Create a namespace in a cluster.

```bash
torresmo create namespace <name> [--cluster <name>]
```

### `torresmo context`

Show, set or clear the active cluster. Commands that take `--cluster` use the active cluster when the flag is omitted. `create cluster` sets it automatically.

```bash
torresmo context                 # show the active cluster
torresmo context set <cluster>   # make <cluster> the active one
torresmo context clear           # unset the active cluster
```

### `torresmo delete cluster`

Delete a cluster and all its resources: containers, networks and volumes, including the data inside them.

```bash
torresmo delete cluster <name>
```

It also deletes clusters created before v0.9 (see [migrating them](environments.md#clusters-created-before-v09)).

### `torresmo delete namespace`

Delete a namespace from a cluster.

```bash
torresmo delete namespace <name> [--cluster <name>]
```

### `torresmo delete pod`

Delete a pod. Its process gets 3 seconds to exit after SIGTERM, then it is killed.

```bash
torresmo delete pod <name> [-n <namespace>] [--cluster <name>]
```

### `torresmo delete deployment`

Delete a deployment and its pods. If a pod cannot be removed, the deployment is kept so the command can be run again.

```bash
torresmo delete deployment <name> [-n <namespace>] [--cluster <name>]
```

### `torresmo delete service`

Delete a service (and the relay of a service whose `port` differs from its `targetPort`). Its pods are kept; they no longer answer to its name.

```bash
torresmo delete service <name> [-n <namespace>] [--cluster <name>]
```

Deleting a resource that does not exist fails with `… not found in namespace …`.

### `torresmo get clusters`

List all clusters.

```bash
torresmo get clusters
```

### `torresmo get nodes`

Show the cluster's node. Since v0.9 pods run directly on the container runtime, so there is a single virtual node, `local`; the command is kept for scripts.

```bash
torresmo get nodes [--cluster <name>]
```

### `torresmo get pods`

List pods in a cluster.

```bash
torresmo get pods [-n <namespace>] [--cluster <name>]
```

`STATUS` reflects the pod's container when the command runs:

| Status | Meaning |
|---|---|
| `Running` | Container is running |
| `Pending` | Container was created but has not started |
| `Succeeded` | Container exited with code 0 |
| `Failed` | Container exited with a non-zero code, or no longer exists |

Transitions are recorded as events (`ContainerExited`, `Completed`, `ContainerMissing`), visible with `torresmo events`. `RESTARTS` is the container's restart count, and `NODE` is always `local`.

### `torresmo get services`

List services in a cluster.

```bash
torresmo get services [-n <namespace>] [--cluster <name>]
```

`CLUSTER-IP` is the address behind the service's name: its backing pod, or the relay of a service that remaps a port. Clients should use the name (`redis.default`); see [service names](environments.md#service-names).

### `torresmo get deployments`

List deployments in a cluster.

```bash
torresmo get deployments [-n <namespace>] [--cluster <name>]
```

### `torresmo get namespaces`

List namespaces in a cluster.

```bash
torresmo get namespaces [--cluster <name>]
```

---

## Resource Management

### `torresmo apply`

Apply a manifest file or directory to the cluster.

```bash
torresmo apply -f <file|dir> [--cluster <name>]
```

**Supported apiVersions:**

| apiVersion | Kinds |
|---|---|
| `torresmo.io/v1` | Pod, Deployment, Service, Namespace |
| `apps/v1` | Deployment |
| `v1` | Pod, Service, Namespace |

Only a subset of each kind is read: the fields below. Everything else in the manifest (probes, resources, `imagePullPolicy`, `envFrom`, `volumes`, `initContainers`, …) is accepted without error and **has no effect**, because there is no Kubernetes API server to act on it. Other kinds (`ConfigMap`, `Secret`, `Ingress`, `Job`, `StatefulSet`, CRDs, …) are rejected with `unsupported kind`.

**What each kind uses:**

| Kind | Used | Ignored |
|---|---|---|
| `Pod` | `metadata.name`, `metadata.namespace`, `metadata.labels`; `spec.containers[0].name`, `.image`, `.command`, `.args`, `.ports[].containerPort` / `.protocol`, `.env[]` | every other container in `containers[]`; probes, `resources`, `imagePullPolicy`, `envFrom`, `valueFrom`, `volumes`/`volumeMounts`, `initContainers`, `restartPolicy`, `nodeSelector`, `tolerations`, `affinity` |
| `Deployment` | `metadata.name`, `metadata.namespace`, `metadata.labels`; `spec.replicas`; `spec.template.metadata.labels` (used as the service selector); `spec.template.spec.containers[0]` (same subset as Pod) |`spec.selector.matchLabels` (the template's labels are used instead), `spec.strategy`, `revisionHistoryLimit`; everything the Pod subset ignores |
| `Service` | `metadata.name`, `metadata.namespace`; `spec.selector`, `spec.ports[].port` / `.targetPort` / `.protocol` / `.name` | `spec.type` (every service behaves like `ClusterIP`), `clusterIP`, `sessionAffinity`, `externalTrafficPolicy`; UDP ports of a service whose `port` differs from `targetPort` (a relay serves the TCP ones, [environments](environments.md#service-names)) |
| `Namespace` | `metadata.name` | `spec` |

Images come from your Docker or Podman directly: a local build (`docker build -t my-api:dev .`) works without a registry. Private registries use your usual `docker login`.

**Applying again** makes the cluster match the file:

| Resource | Unchanged | Changed |
|---|---|---|
| Pod | left alone | recreated |
| Deployment | only the replica count is reconciled | a new pod template (image, command, env, ports) replaces all its pods at once |
| Service | left alone | its names follow the new selector and ports |

Images are taken from your Docker or Podman, so an image built locally (`docker build -t my-api:dev .`) works without a registry. Re-building the same tag does not change the manifest: delete the deployment (`torresmo delete deployment`) and apply again to start pods from the new image.

```bash
# Apply a single file
torresmo apply -f deployment.yaml

# Apply all manifests in a directory
torresmo apply -f manifests/

# Standard K8s manifests work as-is
torresmo apply -f k8s/deployment.yaml    # apiVersion: apps/v1 ✅
torresmo apply -f k8s/service.yaml       # apiVersion: v1 ✅
torresmo apply -f k8s/                   # entire directory ✅
```

> **Note:** there is no Kubernetes API server, so RBAC, CRDs, operators, ConfigMaps and Secrets are not supported. See [Limits](environments.md#limits).

### `torresmo logs`

View pod logs.

```bash
torresmo logs <pod> [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `-n <namespace>` | | Target namespace (default: `default`) |
| `-f` | | Follow log output in real-time |
| `--tail <n>` | | Number of recent lines to show |
| `--timestamps` | | Show timestamps on each line |
| `--cluster <name>` | | Target cluster |

```bash
# Follow logs from a pod
torresmo logs my-api -f --tail 100

# Show logs with timestamps
torresmo logs redis-0 --timestamps
```

### `torresmo exec`

Execute a command inside a pod.

```bash
torresmo exec [-it] <pod> [-n <namespace>] [--cluster <name>] -- <command>
```

```bash
# Interactive shell
torresmo exec -it my-api -- /bin/sh

# Run a one-off command
torresmo exec redis-0 -- redis-cli ping
```

### `torresmo events`

View cluster events.

```bash
torresmo events [flags]
```

| Flag | Description |
|------|-------------|
| `-n <namespace>` | Filter by namespace |
| `--watch` | Watch for new events in real-time |
| `--type <type>` | Filter by event type (`Normal`, `Warning`) |
| `<resource/name>` | Filter events for a specific resource |
| `--cluster <name>` | Target cluster |

```bash
# Watch all warning events
torresmo events --watch --type Warning

# Events for a specific pod
torresmo events pod/my-api
```

---

## Addons

### `torresmo addon install`

Install an addon into the cluster.

```bash
torresmo addon install <name> [flags]
```

| Flag | Description |
|------|-------------|
| `-n <namespace>` | Target namespace (default: `default`) |
| `--version <ver>` | Addon version |
| `--config key=value` | Configuration key-value pairs (repeatable) |

Init steps and server `args` are set in `torresmo-env.yaml` ([environments](environments.md)). `addon install` does not wait for the addon to be ready; `torresmo up` does.
| `--from-manifest <file>` | Install from a custom addon manifest |
| `--cluster <name>` | Target cluster |

```bash
# Install Redis with defaults
torresmo addon install redis

# Install Postgres with custom config
torresmo addon install postgres --config user=dev --config database=myapp

# Install a community addon from a manifest
torresmo addon install --from-manifest custom-addon.yaml
```

### `torresmo addon remove`

Remove an installed addon.

```bash
torresmo addon remove <name> [-n <namespace>] [--cluster <name>]
```

### `torresmo addon list`

List installed addons.

```bash
torresmo addon list [--cluster <name>]
```

### `torresmo addon search`

Search available addons in the registry.

```bash
torresmo addon search [query]
```

### `torresmo addon info`

Show detailed information about an addon.

```bash
torresmo addon info <name>
```

### `torresmo addon publish`

Save a community addon manifest to the local addon store (`~/.torresmo/addons/`), so it can be installed by name. There is no shared registry; share the manifest file to share the addon.

```bash
torresmo addon publish <manifest-path>
```

---

## Pipelines

### `torresmo pipeline run`

Run pipeline targets from a Torresmofile.

```bash
torresmo pipeline run [flags]
```

| Flag | Description |
|------|-------------|
| `--target <name>` | Run a specific target (default: all) |
| `--verbose` | Show detailed build output |
| `--file <path>` | Path to Torresmofile (default: `./Torresmofile`) |
| `--no-parallel` | Disable parallel execution |
| `--cluster <name>` | Cluster for targets with `needs_cluster`/`addons` (default: the active cluster, else an ephemeral one) |
| `--keep` | Keep the ephemeral cluster created for those targets |

```bash
# Run all targets
torresmo pipeline run --verbose

# Run a specific target
torresmo pipeline run --target test
```

### `torresmo pipeline list`

List pipeline runs and their results.

```bash
torresmo pipeline list [--file <path>]
```

### `torresmo pipeline targets`

List all targets defined in a Torresmofile.

```bash
torresmo pipeline targets [--file <path>]
```

### `torresmo pipeline cache clear`

Clear the pipeline build cache.

```bash
torresmo pipeline cache clear
```

### `torresmo test`

Run test targets from a Torresmofile (shortcut for `pipeline run` with test targets).

```bash
torresmo test [flags]
```

| Flag | Description |
|------|-------------|
| `--integration` | Include integration test targets |
| `--target <name>` | Run a specific test target |
| `--file <path>` | Path to Torresmofile |
| `--verbose` | Show detailed test output |
| `--cluster <name>` | Cluster for targets that need one |
| `--keep` | Keep the ephemeral cluster after the run |

Targets with `needs_cluster` or `addons` run against `--cluster`, the active cluster, or, if there is none, an ephemeral cluster that is deleted afterwards (`--keep` keeps it). See [`needs_cluster`](torresmofile.md#needs_cluster). The `--report` and `--output` flags are accepted but not implemented yet.

---

## Workflows

### `torresmo workflow list`

List available GitHub Actions workflows in `.github/workflows/`.

```bash
torresmo workflow list
```

### `torresmo workflow run`

Run GitHub Actions workflows locally using act.

```bash
torresmo workflow run [workflow-file] [flags]
```

**Flags:**

| Flag | Description |
|---|---|
| `-f, --file` | Specific workflow file (e.g., `ci.yml`) |
| `-j, --job` | Specific job to run |
| `--event` | Trigger event (default: `push`) |
| `-v, --verbose` | Verbose output |
| `--dry-run` | Show steps without executing |
| `--secret` | Pass secrets `KEY=VALUE` (repeatable) |
| `--env` | Pass env vars `KEY=VALUE` (repeatable) |
| `--cluster <name>` | Job containers join the cluster's network and reach its services by name (`postgres.default:5432`) |

**Examples:**

```bash
torresmo workflow run --file ci.yml --job test
torresmo workflow run --file ci.yml --dry-run
torresmo workflow run --secret GITHUB_TOKEN=ghp_xxx
torresmo workflow run ci.yml --cluster dev      # integration jobs against the "dev" environment
```

Containers and volumes of failed jobs are removed (`act --rm`). See [Workflows](workflows.md).

---

## Dev Experience

### `torresmo dev start`

Start a development session with live file sync and hot-reload.

```bash
torresmo dev start --pod <name> --sync <local:remote> [flags]
```

| Flag | Description |
|------|-------------|
| `--pod <name>` | Pod to sync with |
| `--sync <local:remote>` | Local and remote paths to sync (e.g. `./src:/app/src`) |
| `--command <cmd>` | Command to run in the pod. It keeps running (e.g. a server) and is stopped and started again after each sync |
| `-n <namespace>` | Target namespace |
| `--cluster <name>` | Target cluster |

```bash
torresmo dev start --pod my-api --sync ./src:/app/src --command "go run ."
```

### `torresmo dev stop`

A dev session runs in the foreground: stop it with **Ctrl+C** in the terminal running `torresmo dev start`. This also stops the command it started in the pod. `torresmo dev stop` only prints this reminder.

### `torresmo dashboard`

Open the Torresmo dashboard.

```bash
torresmo dashboard [flags]
```

| Flag | Description |
|------|-------------|
| `--cluster <name>` | Target cluster |
| `--refresh <seconds>` | Auto-refresh interval (TUI mode) |
| `--web` | Open the web-based dashboard in a browser |
| `--port <port>` | Port for the web dashboard (default: `9876`) |
| `--host <address>` | Listen address for the web dashboard (default: `127.0.0.1`). Non-loopback addresses expose pod `exec` to the network; see [Dashboard security](dashboard.md#security) |

```bash
# Terminal (TUI) dashboard
torresmo dashboard

# Web browser dashboard
torresmo dashboard --web
# Opens http://localhost:9876
```

See [Dashboard documentation](dashboard.md) for details on the web dashboard features including live pod logs and in-browser terminal.

### `torresmo up`

Set up the environment described by a `torresmo-env.yaml` file ([format](environments.md#the-environment-file)):

1. create the cluster, or **reuse it** if it exists;
2. install the addons that are missing, with their version, `config` and `args`;
3. wait until every addon accepts connections at its service name (up to 90 s);
4. run the `init` steps of the addons installed in step 2;
5. apply the files and directories listed in `manifests`.

Paths (manifests, `stdin` of init steps) are relative to the environment file. The command fails if any addon, init step or manifest fails, and shows the failing step's output. Running it again is safe: nothing is reinstalled and init steps do not run again.

```bash
torresmo up [-f <file>]
```

```bash
# Use default torresmo-env.yaml
torresmo up

# Use a custom file
torresmo up -f environments/staging.yaml
```

---

## Networking

### `torresmo proxy`

Forward local ports to services and pods in the cluster.

```bash
torresmo proxy <pod> <localPort:remotePort> [-n <namespace>] [--cluster <name>]
torresmo proxy --auto [--cluster <name>] [--env]
```

| Flag | Description |
|------|-------------|
| `--auto` | Auto-discover and forward all service ports |
| `--env` | With `--auto`, print forwarded endpoints as `KEY=value` lines (e.g. `REDIS_HOST`, `REDIS_PORT`). For services with several ports, `<SVC>_PORT` is the first one and each port also gets its own key: `<SVC>_<NAME>_PORT` (e.g. `NATS_CLIENT_PORT`, `NATS_MONITOR_PORT`), or `<SVC>_PORT_<n>` if the port has no name |

```bash
# Forward a specific port
torresmo proxy redis-0 6379:6379

# Auto-forward all services and save the endpoints to a .env file
torresmo proxy --auto --env > .env
```

**How it works:** the host cannot reach container IPs on every platform (for example Docker Desktop on macOS), so each forward runs a small relay container (`alpine/socat`, pulled on first use) attached to the cluster network. Ports are published on `127.0.0.1` only, so nothing is exposed to your local network. Relays are removed on Ctrl+C, and any left behind by an interrupted session are removed by `torresmo delete cluster`.

Forwards target **names**: `--auto` forwards each service's port to `<service>.<namespace>`, so connections are spread over its replicas and keep working when a pod is recreated with another IP; a pod forward targets `<pod>.<namespace>` and works for any port the pod listens on. `tunnel` and `benchmark` use the same mechanism.

### `torresmo tunnel`

Expose a pod to the internet via a tunnel provider.

```bash
torresmo tunnel <pod> --port <port> [flags]
torresmo tunnel --auto [--cluster <name>]
```

| Flag | Description |
|------|-------------|
| `--port <port>` | Remote port to expose |
| `--local-port <port>` | Local port to bind |
| `--provider <name>` | Tunnel provider: `local` (default) or `cloudflared` (**experimental**: the public URL is not displayed yet) |
| `-n <namespace>` | Target namespace |
| `--cluster <name>` | Target cluster |
| `--auto` | Auto-discover and tunnel all services |

```bash
# Expose a pod via cloudflared
torresmo tunnel my-api --port 8080 --provider cloudflared

# Auto-tunnel all services
torresmo tunnel --auto
```

---

## Snapshots

### `torresmo snapshot create`

Create a snapshot of the current cluster state.

```bash
torresmo snapshot create --name <name> [--cluster <name>]
```

### `torresmo snapshot list`

List available snapshots.

```bash
torresmo snapshot list
```

### `torresmo snapshot restore`

Recreate the resources recorded in a snapshot: namespaces, addons (with their version and config), services, deployments (scaled back to their replica count) and standalone pods.

```bash
torresmo snapshot restore <name> [--cluster <name>]
```

| Flag | Description |
|------|-------------|
| `--cluster <name>` | Restore into this cluster instead of the snapshot's; it is created (same profile) if it does not exist |

Restoring is additive and can be repeated: missing resources are created, existing ones are left as is, and resources created after the snapshot are kept. **Snapshots hold configuration, not the data inside containers**: a restored database starts empty. Addons keep their `args`; init steps are not part of a snapshot (they live in the environment file).

Snapshots are also how a cluster created before v0.9 is moved ([details](environments.md#clusters-created-before-v09)).

### `torresmo snapshot delete`

Delete a snapshot.

```bash
torresmo snapshot delete <name>
```

### `torresmo snapshot export`

Export a snapshot to a file.

```bash
torresmo snapshot export <name> -o <file>
```

### `torresmo snapshot import`

Import a snapshot from a file.

```bash
torresmo snapshot import <file>
```

---

## Templates

### `torresmo template list`

List available environment templates.

```bash
torresmo template list
```

### `torresmo template save`

Save the current cluster environment as a reusable template.

```bash
torresmo template save --name <name> [-d <description>] [--cluster <name>]
```

### `torresmo template export`

Export a template to a file.

```bash
torresmo template export <name> -o <file>
```

### `torresmo template import`

Import a template from a file.

```bash
torresmo template import <file>
```

---

## Environment Sharing

### `torresmo share export`

Export the current cluster state to a portable bundle that teammates can import.

```bash
torresmo share export [--cluster <name>] -o <file>
```

### `torresmo share import`

Create the environment described by a bundle written by `share export` (cluster, addons with their config). It is the same as `torresmo up -f <file>`.

```bash
torresmo share import <file>
```

### `torresmo compose import`

Convert a Docker Compose file into Torresmo manifests.

```bash
torresmo compose import <docker-compose.yaml> [-o <dir>]
```

```bash
torresmo compose import docker-compose.yaml -o manifests/
# ℹ Detected addon → use `torresmo addon install redis`
# ✓ Converted service "web" → Deployment
```

### `torresmo compose up`

Start services directly from a Docker Compose file.

```bash
torresmo compose up -f <docker-compose.yaml> [--cluster <name>]
```

---

## Mock Servers

### `torresmo mock create`

Create a mock server from a definition file or inline.

```bash
torresmo mock create -f <mock.yaml> [--cluster <name>]
torresmo mock create --name <name> --port <port> [--cluster <name>]
```

```bash
# From a mock definition file
torresmo mock create -f stripe-api.yaml

# Quick inline mock
torresmo mock create --name payment-api --port 8080
```

### `torresmo mock list`

List running mock servers.

```bash
torresmo mock list [--cluster <name>]
```

### `torresmo mock delete`

Delete a mock server.

```bash
torresmo mock delete <name> [-n <namespace>] [--cluster <name>]
```

### `torresmo mock logs`

View logs from a mock server.

```bash
torresmo mock logs <name> [-n <namespace>] [-f] [--cluster <name>]
```

---

## Benchmarking

### `torresmo benchmark redis`

Run benchmarks against a Redis instance.

```bash
torresmo benchmark redis [-n <namespace>] [--cluster <name>] [--duration <time>] [--concurrency <n>]
```

### `torresmo benchmark postgres`

Run benchmarks against a PostgreSQL instance.

```bash
torresmo benchmark postgres [-n <namespace>] [--cluster <name>] [--duration <time>] [--concurrency <n>]
```

### `torresmo benchmark http`

Run HTTP benchmarks against a pod.

```bash
torresmo benchmark http <pod> --port <port> [flags]
```

| Flag | Description |
|------|-------------|
| `--port <port>` | Target port |
| `--path <path>` | URL path (default: `/`) |
| `--method <method>` | HTTP method (default: `GET`) |
| `--duration <time>` | Benchmark duration (default: `10s`) |
| `--concurrency <n>` | Number of concurrent connections |
| `-n <namespace>` | Target namespace |
| `--cluster <name>` | Target cluster |

```bash
torresmo benchmark http my-api --port 8080 --path /api/health --duration 30s --concurrency 10
```

---

## Profiles

### `torresmo profile list`

List available resource profiles. A profile limits the CPU and memory of **each pod** of a cluster: `light` 0.5 CPU / 512 MiB, `standard` 1 CPU / 1 GiB (default), `heavy` 2 CPU / 2 GiB. `MAX-PODS` is informative and not enforced.

```bash
torresmo profile list
```

To use a profile, pass it when creating a cluster (or set `spec.cluster.profile` in `torresmo-env.yaml`):

```bash
torresmo create cluster --name dev --profile heavy
```

### `torresmo profile set` / `torresmo profile create`

> **Not implemented yet.** These commands exist but currently return `not implemented yet`. Choose the profile at cluster creation with `--profile`.

---

## Utilities

### `torresmo doctor`

Check system requirements and diagnose issues.

```bash
torresmo doctor
```

### `torresmo version`

Print the current version of Torresmo.

```bash
torresmo version
```

### `torresmo cleanup`

Remove Torresmo resources and clean up: containers, networks and volumes labelled by Torresmo, including those of clusters whose record is gone, and the clusters' records.

```bash
torresmo cleanup [flags]
```

| Flag | Description |
|------|-------------|
| `--all` | Remove all clusters |
| `--clusters` | Remove all clusters |
| `--images` | List the images Torresmo pulled (**experimental**: they are not removed yet) |
| `--dry-run` | Show what would be removed without doing it |

```bash
# Preview what would be cleaned
torresmo cleanup --all --dry-run

# Clean everything
torresmo cleanup --all
```

---

## AI Agent

### Natural Language Commands

Execute commands using natural language, powered by Ollama running locally.

```bash
torresmo "<natural language query>"
```

```bash
torresmo "create a redis instance on the staging namespace"
torresmo "show me all failing pods"
torresmo "install postgres with user=dev and database=myapp"
```

### `torresmo chat`

Start an interactive AI chat session.

```bash
torresmo chat [--model <name>]
```

| Flag | Description |
|------|-------------|
| `--model <name>` | Ollama model to use (default: `llama3.1:8b`) |

```bash
torresmo chat
🐷 Torresmo Chat v0.1.0 (ollama/llama3.1:8b)
> install redis and postgres on the test namespace
✓ Addon "redis" installed in namespace "test"
✓ Addon "postgres" installed in namespace "test"
```
