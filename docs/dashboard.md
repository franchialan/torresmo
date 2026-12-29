# Dashboard

## Overview

Torresmo includes a built-in dashboard for monitoring your cluster in real-time. It operates in two modes:

- **TUI Mode** — A terminal-based dashboard that runs directly in your shell with auto-refresh.
- **Web Mode** — A browser-based dashboard with interactive features like live log streaming and in-browser terminal.

No external tools or dashboards to install — it's all part of the `torresmo` binary.

## Quick Start

```bash
# Terminal dashboard
torresmo dashboard

# Web dashboard — opens in your browser
torresmo dashboard --web
```

---

## TUI Mode

The terminal dashboard provides a real-time overview of your cluster directly in the terminal.

```bash
torresmo dashboard [--cluster <name>] [--refresh <seconds>]
```

Features:
- Cluster overview with pod, service, and addon counts
- Color-coded status indicators
- Auto-refresh at a configurable interval (default: 5 seconds)
- Works over SSH and in remote terminals

Example output:

```
🐷 Torresmo Dashboard — cluster: dev          (refreshed: 14:32:05)

Clusters (1)
  NAME  PROFILE   STATUS   POD CIDR
* dev   standard  Running  10.244.0.0/16

Pods (4)
  NAMESPACE  NAME          IMAGE                    STATUS   NODE
  default    redis-0       redis:7.2-alpine         Running  local
  default    postgres-0    postgres:16-alpine       Running  local
  default    prometheus-0  prom/prometheus:v2.51.0  Running  local
  default    grafana-0     grafana/grafana:10.4.0   Running  local

Services (4)
  NAMESPACE  NAME        TYPE       CLUSTER-IP    PORT(S)
  default    redis       ClusterIP  10.244.0.2    6379
  default    postgres    ClusterIP  10.244.0.3    5432
  default    prometheus  ClusterIP  10.244.0.4    9090
  default    grafana     ClusterIP  10.244.0.5    3000
```

---

## Web Mode

The web dashboard provides a rich, interactive browser-based experience.

```bash
torresmo dashboard --web [--port <port>] [--host <address>] [--cluster <name>]
```

| Flag | Default | Description |
|------|---------|-------------|
| `--port` | `9876` | Port for the web server |
| `--host` | `127.0.0.1` | Address to listen on |
| `--cluster` | Current | Target cluster |

This starts a local web server and opens `http://localhost:9876` in your default browser.

### Security

The dashboard can run commands in your pods, so it only accepts requests from your own machine and from the dashboard page itself:

- It listens on `127.0.0.1` by default, so other machines on your network cannot reach it.
- Requests whose `Host` is not `localhost`/`127.0.0.1` are rejected (protection against DNS rebinding).
- Requests that change state (such as running a command) must be JSON and, when sent by a browser, come from the dashboard's own origin. Other websites open in your browser cannot trigger them.

Pass `--host 0.0.0.0` only if you really need to reach the dashboard from another machine (for example a VM). Torresmo prints a warning, because anyone who can reach that address can run commands in your pods.

---

## Workflow-only mode

The dashboard opens without a cluster: a banner at the top of the web panel (and a one-line message in the TUI) says so, and the cluster-scoped sections are hidden. **Workflows** and **pipelines** keep working, so you can inspect their history after a `torresmo workflow run` or `torresmo pipeline run` even before creating a cluster.

- `GET /api/overview` returns `cluster: null` and empty lists for the cluster-scoped sections; workflow and pipeline fields are populated.
- Cluster-scoped endpoints (`/api/pods`, `/api/nodes`, `/api/services`, …) answer **`409 Conflict`** with a JSON body: `{"error": "no cluster selected: …"}`. The web panel does not call them in this mode.

Open a cluster-scoped view with `torresmo dashboard --cluster <name>`, or create a cluster with `torresmo create cluster`.

---

## Dashboard Sections

### Cluster Overview

The top of the dashboard shows stat cards with key metrics at a glance:

- **Clusters** — Total clusters known to Torresmo; the subtitle names the one the dashboard is viewing, or "none selected" in workflow-only mode
- **Pods** — Total running pods across all namespaces
- **Services** — Total services
- **Addons** — Installed addons

### Clusters Table

Lists every cluster, with its profile, status and pod CIDR. The one the dashboard is viewing is highlighted and carries an `active` badge in the web panel; the TUI prefixes it with `*`. Switch with `torresmo dashboard --cluster <name>`, or open without a cluster to see them all in [workflow-only mode](#workflow-only-mode).

### Pods Table

Lists all pods across namespaces. **Click any pod to open the Pod Detail Panel** with live logs and an interactive terminal.

| Column | Description |
|--------|-------------|
| Namespace | Pod namespace |
| Name | Pod name (clickable in web mode) |
| Image | Container image |
| Status | `Running`, `Pending`, `Succeeded` or `Failed`, read from the container (see [`get pods`](cli-reference.md#torresmo-get-pods)) |
| Node | Always `local` |

### Services Table

Lists all services in the cluster.

| Column | Description |
|--------|-------------|
| Namespace | Service namespace |
| Name | Service name |
| Type | ClusterIP, NodePort, etc. (all behave like ClusterIP) |
| Cluster IP | Address behind the service's name: its backing pod, or the relay of a service that remaps a port; empty when no pod backs the service. Clients use the name, see [service names](environments.md#service-names) |
| Ports | Exposed ports |

### Addons Table

Shows all installed addons and their status.

| Column | Description |
|--------|-------------|
| Name | Addon name |
| Namespace | Installation namespace |
| Version | Addon version |
| Status | Running, Stopped, etc. |

### Pipelines

The Pipelines tab shows:

- **Pipeline history** — Past runs with status, duration, and target results
- **Live progress** — When a pipeline is running, target steps stream in real-time via SSE (Server-Sent Events)

Each pipeline run shows:
- Overall status (success/failed)
- Start time and total duration
- Per-target status with individual durations
- Source Torresmofile path

### Recent Events

The Events tab shows a chronological feed of cluster events:

- Timestamp
- Event type (Normal / Warning) with color coding
- Resource type and name
- Event reason and message

---

## Pod Detail Panel

In the web dashboard, clicking any pod in the Pods table opens a detail panel with three sections:

### Pod Info

Displays detailed metadata about the pod:

- **Namespace** and **Name**
- **Container image**
- **Pod IP** address
- **Labels** as key-value pairs
- **Exposed ports**
- **Status** and restart count

### Live Logs

Stream pod logs in real-time directly in the browser.

- Logs are delivered via **Server-Sent Events (SSE)** for zero-latency streaming
- Auto-scrolls to the latest output
- Supports the same options as the CLI `logs` command (follow, tail, timestamps)

### Interactive Terminal

Execute commands inside the pod directly from the browser.

- Type a command and press Enter to execute
- Output is displayed inline
- Equivalent to `torresmo exec <pod> -- <command>`

---

## Pipeline Live Progress

When a pipeline is running, the Pipelines tab shows a live progress view:

- Each target step appears as it starts
- Status updates stream in real-time via SSE
- Duration counters update live
- Final result appears when the pipeline completes

This lets you monitor `torresmo pipeline run` from the browser without switching to the terminal.

---

## Workflow Runs

The ⚡ Workflows section shows the history of GitHub Actions workflow executions:

- **Status**: ✅ success, ❌ failed, 🔄 running
- **Workflow**: The workflow file name
- **Job**: The specific job that was run
- **Event**: The trigger event (push, pull_request, etc.)
- **Duration**: How long the workflow took

### Viewing Workflow Logs

Click on any workflow run to expand and view the full execution logs inline. The log viewer features:
- Terminal-style dark display
- Syntax highlighting (green for success, red for errors, blue for steps)
- Scrollable output for long logs

Logs are captured from the act execution output and persisted in the database.

---

## API Reference

The web dashboard is backed by a REST API. All endpoints return JSON unless noted.

### Overview

```
GET /api/overview
```

Returns cluster summary stats (node count, always 1; pod count, service count, addon count).

### Cluster

```
GET /api/cluster
```

Returns cluster metadata (name, status, creation time, profile).

### Clusters

```
GET /api/clusters
```

Returns every cluster known to Torresmo; each has an `active` field, set to `true` for the one the dashboard is viewing. Works without a selected cluster. Also included in the `clusters` field of `/api/overview`.

### Nodes (legacy)

```
GET /api/nodes
```

Returns the cluster's single virtual node, `local`, kept for scripts that call it. Replaced by `/api/clusters` in the web panel.

### Pods

```
GET /api/pods
```

Returns a list of all pods across namespaces.

### Services

```
GET /api/services
```

Returns a list of all services.

### Deployments

```
GET /api/deployments
```

Returns a list of all deployments.

### Namespaces

```
GET /api/namespaces
```

Returns a list of all namespaces.

### Addons

```
GET /api/addons
```

Returns a list of installed addons with status and version.

### Events

```
GET /api/events
```

Returns recent cluster events.

### Pod Detail

```
GET /api/pods/{namespace}/{name}
```

Returns detailed information about a specific pod, including labels, ports, IP, node, and status.

### Pod Logs (SSE)

```
GET /api/pods/{namespace}/{name}/logs
```

Streams pod logs in real-time using Server-Sent Events. Connect with an `EventSource` in the browser or `curl`:

```bash
curl -N http://localhost:9876/api/pods/default/redis-0/logs
```

### Pod Exec

```
POST /api/pods/{namespace}/{name}/exec
```

Execute a command inside a pod. Request body:

```json
{
  "command": "redis-cli ping"
}
```

Response:

```json
{
  "output": "PONG\n",
  "exit_code": 0
}
```

### Pipelines

```
GET /api/pipelines
```

Returns pipeline run history.

### Pipeline Targets

```
GET /api/pipelines/{id}/targets
```

Returns target details for a specific pipeline run.

### Pipeline Live (SSE)

```
GET /api/pipelines/live
```

Streams live pipeline progress updates via Server-Sent Events. Events include target start, status change, and pipeline completion.

### Workflows

```
GET /api/workflows
```

Returns the 20 most recent workflow runs (`torresmo workflow run`).

### Workflow Logs

```
GET /api/workflows/{id}/logs
```

Returns the captured output of a workflow run as `{"id": "...", "output": "..."}`.
