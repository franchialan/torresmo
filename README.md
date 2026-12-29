# <img src="docs/assets/logo.png" width="64" alt="Torresmo Logo"> Torresmo

**Local test environments in one binary.**

Torresmo gives your app the services it needs for local tests (Postgres, Redis, Kafka, S3, Vault and more) as plain containers on Docker or Podman. It names, waits for and initializes them, runs your pipelines and GitHub Actions against them, and removes everything when you are done.

> *From `git clone` to a tested stack in one command.*

---

## Why Torresmo?

Running integration tests locally means bringing up real dependencies, waiting for them, seeding them, pointing your app at them, and cleaning up. Today that is usually a Docker Compose file plus a pile of scripts:

```bash
docker compose up -d
until pg_isready -h localhost; do sleep 1; done          # wait, per service
docker compose exec -T postgres psql -U app < init.sql  # seed, per service
docker compose exec localstack awslocal s3 mb s3://uploads
go test ./...
docker compose down -v                                  # and hope nothing is left
```

With Torresmo, the environment is one file:

```yaml
# torresmo-env.yaml
apiVersion: torresmo.io/v1
kind: Environment
metadata: {name: shop}
spec:
  addons:
    - name: postgres
      args: ["-c", "max_connections=300"]
      init:
        - run: psql -U torresmo -d torresmo -v ON_ERROR_STOP=1
          stdin: ./db/init.sql
    - name: localstack
      init:
        - run: awslocal s3 mb s3://uploads
    - name: redis
```

```bash
torresmo up                      # create, wait until ready, initialize; safe to re-run
torresmo proxy --auto --env      # POSTGRES_HOST=127.0.0.1, POSTGRES_PORT=5432, ...
go test ./...
torresmo delete cluster shop     # containers, networks and volumes: all gone
```

Inside the environment, services are reachable by name (`postgres.default:5432`), from your pods, pipeline steps and GitHub Actions jobs alike. See [Environments](docs/environments.md) for the details.

---

## Feature Comparison

| Feature | Docker Compose | kind + kubectl + Helm | **Torresmo** |
|---|:---:|:---:|:---:|
| One-command environment | ✅ | ❌ | ✅ `torresmo up` |
| Waits until services are ready | ⚠️ per-service healthchecks | ⚠️ readiness probes | ✅ built in |
| Init steps (SQL, buckets, secrets) | ⚠️ scripts / init containers | ⚠️ Jobs, hooks | ✅ `init:` in the file |
| Ready-made services (Postgres, Redis, Kafka, LocalStack…) | ❌ write them yourself | ⚠️ Helm charts | ✅ 13 built-in addons |
| Service names across namespaces | ⚠️ one network per project | ✅ | ✅ `redis.cache` |
| Kubernetes manifests (Deployment, Service, Pod) | ❌ | ✅ | ✅ `torresmo apply -f` |
| Kubernetes API (`kubectl`, client libraries) | ❌ | ✅ | ❌ |
| Local CI pipelines against the environment | ❌ | ❌ | ✅ `pipeline run` |
| GitHub Actions locally against the environment | ❌ | ❌ | ✅ `workflow run --cluster` |
| Environment snapshots | ❌ | ❌ | ✅ `snapshot create` |
| Dashboard | ❌ | ⚠️ k9s, separate | ✅ `dashboard` |
| Mock servers, benchmarks | ❌ | ❌ | ✅ `mock`, `benchmark` |
| Tools to install | 1 | 3+ | **1** |

If your app needs the Kubernetes API itself (it watches ConfigMaps, uses an operator…), use kind or k3d for that part.

---

## Key Features

### 🚀 One File, One Command

Describe the environment in `torresmo-env.yaml` ([format](docs/environments.md)), or start from a template:

```bash
torresmo create cluster -t go-api --name dev
# → Redis + Postgres + Prometheus

torresmo create cluster -t aws-dev --name dev
# → LocalStack + Vault + Postgres + Redis
```

`torresmo up` creates the environment, or reuses it: run it again and only what is missing is installed. Each addon's service is waited for before its `init` steps run inside it, with the tools of its image (`psql`, `awslocal`, `vault`…).

### 🤖 Natural-Language CLI

Talk to your cluster in plain English, powered by [Ollama](https://ollama.ai) running locally:

```bash
torresmo "create a redis instance on the staging namespace"
torresmo "show me all failing pods"
torresmo "what's the status of my cluster?"
torresmo "install postgres with user=dev and database=myapp"

# Interactive chat mode
torresmo chat
🐷 Torresmo Chat v0.1.0 (ollama/llama3.1:8b)
> install redis and postgres on the test namespace
✓ Addon "redis" installed in namespace "test"
✓ Addon "postgres" installed in namespace "test"
```

### 📦 13 Built-in Addons

Install production-grade services with a single command:

```bash
torresmo addon install redis          # In-memory cache (port 6379)
torresmo addon install postgres       # Relational DB (port 5432)
torresmo addon install mongodb        # Document DB (port 27017)
torresmo addon install prometheus     # Monitoring (port 9090)
torresmo addon install grafana        # Dashboards (port 3000)
torresmo addon install istio          # Istio control plane (experimental)
torresmo addon install jaeger         # Distributed tracing (port 16686)
torresmo addon install kafka          # Event streaming (port 9092)
torresmo addon install nats           # Messaging (port 4222)
torresmo addon install minio          # S3 storage (port 9000)
torresmo addon install localstack     # AWS emulator (port 4566)
torresmo addon install vault          # Secrets management (port 8200)
torresmo addon install openbao        # Open-source secrets management (port 8200)
```

Each addon is fully configured and ready to use — no Helm charts, no values files, no guessing.

### 🔧 Local CI/CD Pipelines

Run your CI/CD pipelines locally using `Torresmofile` (HCL syntax), with dependency graphs, parallel execution, and artifact passing:

```hcl
# Torresmofile
version = "0.1"

base "golang" {
  image   = "golang:1.22-alpine"
  workdir = "/app"
}

target "test" {
  from = "golang"
  copy { src = "." dest = "/app" }
  run "go test -race ./..." {}
}

target "build" {
  from       = "golang"
  depends_on = ["test"]
  copy { src = "." dest = "/app" }
  run "go build -o /out/app ./cmd/app" {}
  artifact { path = "/out/app" }
}
```

```bash
torresmo pipeline run --verbose
# 🐷 Torresmo Pipeline
#   [test]  run: go test -race ./...
#   [test]  done (5.2s)
#   [build] run: go build -o /out/app ./cmd/app
#   [build] saving artifact /out/app
#   [build] done (3.1s)
# Pipeline completed: 2 passed, 0 failed (8.3s total)
```

Targets with `addons` or `needs_cluster` run on the environment's network and reach its services by name. Test locally with the **same containers** that run in your CI.

### 📸 Environment Snapshots

Save your cluster's setup and bring it back, or clone it into a new cluster:

```bash
torresmo snapshot create --name "baseline"
# ... experiment: remove addons, scale deployments, delete pods ...
torresmo snapshot restore baseline                  # recreate what is missing
torresmo snapshot restore baseline --cluster copy   # or rebuild it in a new cluster
```

Snapshots capture configuration (addons with their config, deployments, services, pods), not the data inside containers.

### 🔌 One-Command Team Onboarding

Share your environment with the team. Commit a `torresmo-env.yaml` to your repo:

```bash
# You: export the environment
torresmo share export -o torresmo-env.yaml
git add torresmo-env.yaml && git commit -m "Add dev environment"

# New teammate: one command
git clone my-project
torresmo up
# → Cluster created, addons installed, manifests applied
# → "Works on my machine" becomes "works on everyone's machine"
```

### 🔄 Kubernetes Manifests (a small subset)

`torresmo apply -f` reads Kubernetes YAML for `Pod`, `Deployment`, `Service` and `Namespace`, so a file from your project runs without a new format:

```bash
torresmo apply -f k8s/deployment.yaml    # apiVersion: apps/v1
torresmo apply -f k8s/                   # whole directory
```

Only a **small subset of fields** has an effect; the rest is read and ignored, because there is no Kubernetes API server to act on it. The [CLI reference for `torresmo apply`](docs/cli-reference.md#torresmo-apply) lists each kind, what is used and what is ignored (probes, resources, `imagePullPolicy`, `envFrom`, `volumes`, `initContainers`, several containers in a pod, …).

Everything else (`ConfigMap`, `Secret`, `Ingress`, `Job`, `StatefulSet`, CRDs, RBAC, operators) is rejected with `unsupported kind` or `unsupported apiVersion`. If your app talks to the Kubernetes API itself, use kind or k3d.

### 🐳 Docker Compose Migration

Already using Docker Compose? Migrate in seconds:

```bash
torresmo compose import docker-compose.yaml -o manifests/
# ℹ Detected addon → use `torresmo addon install redis`
# ℹ Detected addon → use `torresmo addon install postgres`
# ✓ Converted service "web" → Deployment
# ✓ Converted service "api" → Deployment
# ✓ Generated 4 manifests in manifests/
```

Torresmo automatically detects known services (Redis, Postgres, etc.) and suggests using native addons instead.

### 📊 Built-in Dashboard

Pods, services, events and logs of an environment, in the terminal or the browser (`--web`):

```bash
torresmo dashboard

🐷 Torresmo Dashboard — cluster: dev          (refreshed: 14:32:05)

Pods (4)
  NAMESPACE  NAME          IMAGE                    STATUS   NODE
  default    redis-0       redis:7.2-alpine         Running  local
  default    postgres-0    postgres:16-alpine       Running  local
  default    prometheus-0  prom/prometheus:v2.51.0  Running  local
  default    grafana-0     grafana/grafana:10.4.0   Running  local
```

---

## More Features

| Feature | Command |
|---|---|
| Hot-reload dev mode | `torresmo dev start --pod my-api --sync ./src:/app/src` |
| Mock external APIs | `torresmo mock create -f stripe-api.yaml` |
| Benchmark services | `torresmo benchmark redis --duration 10s` |
| Port forwarding | `torresmo proxy --auto` (all services) or `torresmo proxy redis-0 6379:6379` |
| Expose to internet | `torresmo tunnel my-api --port 8080 --provider cloudflared` |
| System diagnostics | `torresmo doctor` |
| Run GitHub Actions locally, against an environment | `torresmo workflow run ci.yml --cluster dev` |
| Resource cleanup | `torresmo cleanup --all` |
| Community addons | `torresmo addon install --from-manifest custom-addon.yaml` |

---

## Prerequisites

- [Docker](https://docs.docker.com/get-docker/) **or** [Podman](https://podman.io/getting-started/installation) — Torresmo works with both!
- [Ollama](https://ollama.ai) (optional, for AI agent mode)

## Installation

### Homebrew (macOS/Linux)

```bash
brew tap franchialan/torresmo
brew install torresmo
```

### Shell script

```bash
curl -fsSL https://raw.githubusercontent.com/franchialan/torresmo/main/scripts/install.sh | bash
```

### From source

Requires Go 1.26.2 or later.

```bash
git clone https://github.com/franchialan/torresmo.git
cd torresmo
go install ./cmd/torresmo
```

## Quick Start

```bash
# 1. Check your system
torresmo doctor

# 2. Create an environment (or `torresmo up` with a torresmo-env.yaml)
torresmo create cluster -t go-api --name dev

# 3. Check what's running
torresmo get pods
torresmo dashboard

# 4. Interact with services
torresmo exec redis-0 -- redis-cli ping
torresmo exec postgres-0 -- psql -U torresmo -c "SELECT version();"

# 5. Deploy your app (a locally built image works: no registry needed)
torresmo apply -f deployment.yaml

# 6. Run pipelines
torresmo pipeline run

# 7. Clean up when done
torresmo delete cluster dev
```

## Available Templates

| Template | Description | Addons |
|---|---|---|
| `minimal` | No addons | — |
| `go-api` | Go API backend | Redis, Postgres, Prometheus |
| `node-fullstack` | Node.js + React | Redis, Postgres |
| `java-spring` | Spring Boot microservices | Postgres, Prometheus, Grafana |
| `python-ml` | Python ML/Data stack | Postgres, Redis |
| `microservices` | Service mesh + tracing | Istio, Jaeger, Prometheus, Grafana |
| `data-pipeline` | Streaming + storage | Kafka, Postgres, Redis, MinIO |
| `fullstack` | Full monitoring stack | Redis, Postgres, Prometheus, Grafana |
| `aws-dev` | AWS development stack | LocalStack, Vault, Postgres, Redis |
| `oss-secrets` | Open-source secrets management | OpenBao, Postgres, Redis |

## Examples

- [tasks-api](examples/tasks-api): a Go API with Postgres, Redis, S3 (LocalStack) and Vault. A script checks the prerequisites, starts the environment, runs the API and its integration tests, and cleans up (`./torresmo.sh all`); it also deploys the API inside the environment, and runs its CI with a Torresmo pipeline and with GitHub Actions (`act`).

## Documentation

- [Getting Started](docs/getting-started.md)
- [Environments](docs/environments.md): `torresmo-env.yaml`, init steps, service names, how it runs
- [CLI Reference](docs/cli-reference.md)
- [Dashboard](docs/dashboard.md)
- [Torresmofile Guide](docs/torresmofile.md)
- [Workflows](docs/workflows.md)
- [Addons](docs/addons.md)

## Contributing

Contributions are welcome! See [CONTRIBUTING.md](CONTRIBUTING.md) for guidelines.

## License

MIT
