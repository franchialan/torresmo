# Getting Started with Torresmo

## Prerequisites

- **Docker** (recommended) or **Podman** installed and running
- **Ollama** (optional) for AI agent mode

## Installation

### Homebrew (macOS/Linux)

```bash
brew tap franchialan/torresmo
brew install torresmo
```

### Shell script

```bash
curl -fsSL https://raw.githubusercontent.com/torresmo-dev/torresmo/main/scripts/install.sh | bash
```

### From source

Requires Go 1.26.2 or later.

```bash
git clone https://github.com/franchialan/torresmo.git
cd torresmo
go install ./cmd/torresmo
```

## Verify Installation

```bash
torresmo doctor
```

This checks that Docker (or Podman) is available and your system is ready.

## Create Your First Cluster

```bash
torresmo create cluster --name my-first-cluster
```

A cluster is an isolated environment on your Docker or Podman: its own networks, and the services you add to it as plain containers ([how it runs](environments.md#how-it-runs)). It takes a second; nothing is started until you add something.

You can also use a template for a pre-configured stack:

```bash
# AWS development stack with LocalStack, Vault, Postgres, and Redis
torresmo create cluster -t aws-dev --name dev
```

## Check Cluster Status

```bash
# List clusters
torresmo get clusters

# List pods
torresmo get pods --cluster my-first-cluster
```

## Install Addons

```bash
# Install Redis
torresmo addon install redis

# Install PostgreSQL
torresmo addon install postgres

# Install AWS emulator
torresmo addon install localstack

# Install Vault
torresmo addon install vault

# Install OpenBao (open-source Vault alternative)
torresmo addon install openbao

# List installed addons
torresmo addon list
```

Inside the cluster, each addon is reachable by its service name, e.g. `postgres.default:5432` (or just `postgres` from the same namespace). From your machine, expose them on localhost:

```bash
torresmo proxy --auto          # redis on 127.0.0.1:6379, postgres on 127.0.0.1:5432, ...
torresmo proxy --auto --env    # also prints REDIS_HOST=127.0.0.1, REDIS_PORT=6379, ...
```

## Deploy Your Application

Create a manifest file:

```yaml
# my-app.yaml
apiVersion: torresmo.io/v1
kind: Deployment
metadata:
  name: my-api
spec:
  replicas: 2
  template:
    metadata:
      labels: {app: my-api}
    spec:
      containers:
        - name: api
          image: my-api:dev        # built locally with `docker build -t my-api:dev .`
          ports:
            - containerPort: 8080
          env:
            - name: DATABASE_URL
              value: postgres://torresmo:torresmo@postgres.default:5432/torresmo?sslmode=disable
---
apiVersion: torresmo.io/v1
kind: Service
metadata:
  name: my-api
spec:
  selector: {app: my-api}
  ports:
    - port: 80
      targetPort: 8080
```

Apply it, and apply it again whenever you change it: unchanged resources are left alone, and a changed Deployment replaces its pods.

```bash
torresmo apply -f my-app.yaml
```

Pods use images from your Docker or Podman directly, so a local build needs no registry. Other pods reach the API at `my-api.default` (port 80, forwarded to the pods' 8080).

### Using Existing K8s Manifests

If you already have Kubernetes YAML manifests, they work directly:

```bash
# No changes needed — standard K8s apiVersions are supported
torresmo apply -f k8s/
```

Supported kinds are Pod, Deployment, Service and Namespace, using `apps/v1`, `v1` or `torresmo.io/v1`. There is no Kubernetes API server, so apps that use `kubectl` or a Kubernetes client need kind or k3d ([limits](environments.md#limits)).

## Use AI Agent Mode

If you have Ollama installed:

```bash
# Single command
torresmo "create a redis instance on test namespace"

# Interactive chat
torresmo chat
```

## Run Pipelines

Create a `Torresmofile` in your project root (see [Torresmofile Guide](torresmofile.md)), then:

```bash
torresmo pipeline run
torresmo pipeline run --target test
```

## Run GitHub Actions Locally

If your project has GitHub Actions workflows, you can run them locally:

```bash
# Install act (optional, for better performance)
brew install act

# List workflows
torresmo workflow list

# Run a workflow
torresmo workflow run --file ci.yml

# Let its jobs reach a cluster's services by name (postgres.default:5432, ...)
torresmo workflow run --file ci.yml --cluster dev

# With GitHub token (needed for some actions)
torresmo workflow run --file ci.yml --secret GITHUB_TOKEN=ghp_your_token
```

See [Workflow Guide](workflows.md) for more details.

## One-Command Environment

Describe the environment in a `torresmo-env.yaml` in your project and share it with your team:

```yaml
apiVersion: torresmo.io/v1
kind: Environment
metadata: {name: dev}
spec:
  addons:
    - name: postgres
      init:
        - run: psql -U torresmo -d torresmo -v ON_ERROR_STOP=1
          stdin: ./db/init.sql
    - name: localstack
      init:
        - run: awslocal s3 mb s3://uploads
```

```bash
torresmo up    # creates the cluster, waits for each service, runs the init steps
torresmo up    # again: reuses it, installs only what is missing, does not repeat init
```

See [Environments](environments.md) for the format, and the [tasks-api example](../examples/tasks-api) for a complete project.

## Dashboard

### Terminal (TUI)

```bash
torresmo dashboard
```

### Web Browser

```bash
torresmo dashboard --web
# Opens http://localhost:9876 in your browser
# Click on any pod to see logs and run commands
```

See [Dashboard](dashboard.md) for the full guide on live logs, in-browser terminal, and the dashboard API.

## Clean Up

```bash
# Delete a cluster
torresmo delete cluster my-first-cluster

# Clean up all resources
torresmo cleanup --all
```

## Next Steps

- [Environments](environments.md) — `torresmo-env.yaml`, init steps, service names, how it runs
- [CLI Reference](cli-reference.md) — All available commands, including [dev mode](cli-reference.md#dev-experience) and [templates](cli-reference.md#templates)
- [Dashboard](dashboard.md) — TUI and web dashboard with live logs
- [Torresmofile Guide](torresmofile.md) — Pipeline configuration
- [Addons](addons.md) — Available addons and configuration
- [Workflows](workflows.md) — Run GitHub Actions locally
- [tasks-api example](../examples/tasks-api) — A complete project
