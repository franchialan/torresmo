# Design 0001: Direct networking (no Docker-in-Docker)

| | |
|---|---|
| Status | **Implemented** (#12–#15, #17, #20, #21; user docs in [Environments](../docs/environments.md)) |
| Target | v0.9 (everything lands before v1.0) |
| Scope | Runtime, orchestrator, network, cluster, CLI |

## 1. Context

Torresmo's focus is **local test environments**: start dependencies, run tests
against them, tear everything down, repeat. It does not aim to be Kubernetes
(no Kubernetes API); it borrows Kubernetes concepts (namespaces, pods,
deployments, services) because they are familiar.

Today every cluster node is a Docker-in-Docker (DinD) container, and pods are
containers **inside** those nodes. Most of the networking bugs fixed in
v0.5–v0.7 came from this design, and several limits remain:

| Problem with DinD | Effect |
|---|---|
| Pods live in a nested daemon | Host cannot reach pods; every port goes through the node; `exec`, `logs` and status need `docker exec <node> docker ...` |
| Service DNS via `/etc/hosts` sync | Needs a shell in the image (distroless/scratch images get no DNS); races with pod start |
| Ports published on the node | Two replicas listening on the same port cannot share a node; the scheduler has to be port-aware |
| `port` ≠ `targetPort` | Not supported |
| Each node has its own image store | Every image is pulled once **per node**: slow first start and several GB per cluster (the v0.7.1 disk leak was this data) |
| Nested daemon has no host credentials | Private registries that work on the host fail inside nodes |
| Privileged containers | Required by DinD; not available on every runtime/CI |

For local testing, "several nodes" brings almost no value: nothing in a test
environment needs node failure, affinity or spreading.

## 2. Goals

1. Pods are **plain containers on the host runtime** (Docker or Podman).
2. Service DNS works for **every image**, with no shell or file edits.
3. Same names as today: `<svc>`, `<svc>.<ns>`, `<svc>.<ns>.svc`,
   `<svc>.<ns>.svc.torresmo.local`.
4. Short names (`<svc>`) resolve **only inside the same namespace**.
5. Any number of replicas on the same port; `port` ≠ `targetPort` supported.
6. Images pulled once, with the host's registry credentials.
7. `delete cluster` leaves nothing behind (containers, networks, volumes).
8. Workflows run with `act` can reach the environment's services.

## 3. Non-goals

- A Kubernetes API (`kubectl`, client-go). Apps that need it keep using kind/k3d.
- Multi-node semantics (scheduling, node failure, affinity).
- Network policies between namespaces.

## 4. Design

### 4.1 Resources on the host

For a cluster (environment) `dev` with namespaces `default` and `cache`:

```
network  torresmo-dev                 environment network: every pod, FQDN aliases
network  torresmo-dev--default        namespace network: short aliases of "default"
network  torresmo-dev--cache          namespace network: short aliases of "cache"

container torresmo-dev_cache_redis-0   on torresmo-dev + torresmo-dev--cache
container torresmo-dev_default_api-1   on torresmo-dev + torresmo-dev--default
volume    torresmo-dev_cache_redis-0_data   (named, labelled)
```

Every resource carries `torresmo.dev/managed=true` and
`torresmo.dev/cluster=<name>`, plus `torresmo.dev/namespace` and
`torresmo.dev/pod` where they apply. `delete cluster` removes by label.

### 4.2 DNS: Docker's embedded resolver and network aliases

Docker (and Podman with netavark/aardvark-dns) answers DNS for user-defined
networks at `127.0.0.11`, using container names and **network aliases**. A
container only resolves aliases of the networks it is attached to. This gives
namespace scoping for free:

| Network | Aliases of a pod selected by Service `redis` in `cache` |
|---|---|
| `torresmo-dev` | `redis.cache`, `redis.cache.svc`, `redis.cache.svc.torresmo.local` |
| `torresmo-dev--cache` | `redis` |

- A pod in `cache` is on `torresmo-dev--cache`, so `redis` resolves.
- A pod in `default` is not, so `redis` does not resolve, but `redis.cache` does.
- Several pods with the same alias get DNS round-robin, like a headless Service.
- Each pod also gets `<pod>.<ns>` on the environment network.

Aliases are set when a pod is created (from the Services that select it), and
when a Service is applied later, its pods are reconnected with the new aliases
(`network disconnect` + `network connect --ip <same IP> --alias ...`). The
container keeps running and keeps its IP.

**Why not one network and `--dns-search <ns>`:** Docker writes `ndots:0` to
`resolv.conf`, and musl (Alpine) never applies search domains with it, so short
names fail on Alpine images. Adding `--dns-option ndots:1` fixes it (verified),
but depends on resolver behaviour per libc/language. Per-namespace networks do
not depend on the resolver at all. The single-network variant stays as the
fallback if network count becomes a problem (see 6).

### 4.3 Services and ports

- `port == targetPort` (the common case): no extra component. Clients reach
  `redis.cache:6379` directly on the pod IPs.
- `port != targetPort`: a small relay container per Service port
  (`alpine/socat`, the image already used by `proxy`), which owns the Service
  aliases and forwards to the pods' target port. This adds remapping, which is
  unsupported today.
- `ClusterIP` is reported as the pod IP (single replica) or the relay IP.
  `NodePort`/`LoadBalancer` behave like `ClusterIP`, documented as such.

Because each pod has its own IP, replicas never conflict on ports, and the
scheduler goes away.

### 4.4 Access from the host (`proxy`, `proxy --auto`)

Unchanged from the user's point of view. The existing forwarder (socat relay
bound to `127.0.0.1`) joins the environment network and targets
`<svc>.<ns>:<port>`, so it follows pod restarts and replicas through DNS
instead of tracking IPs. Pods do **not** publish ports by default.

### 4.5 Pods, exec, logs, status

All calls go straight to the runtime: `exec`, `logs`, `attach` and status are
`ContainerExec`/`ContainerLogs`/`ContainerInspect` on the pod container. Pod
status is read from container state and labels; restart count comes from
`RestartCount`, which is always 0 today. The `createPodInNode`, inner-name,
`/etc/hosts` sync and node-listing code is removed.

### 4.6 Nodes

The `nodes` field of `torresmo-env.yaml` and `--nodes` flags are still
accepted in v0.9 and ignored with a warning ("nodes are not used since v0.9").
`get nodes` shows one virtual node, `local`, so scripts don't break. Both are
removed before v1.0.

Profiles (`light`, `standard`, `heavy`) limited the CPU and memory of each
node, shared by its pods; they now limit each pod.

### 4.7 Volumes and data

Pod volumes become **named volumes** (`torresmo-<cluster>_<ns>_<pod>_<name>`,
labelled), removed with the cluster. This also enables the next roadmap items:
`init` hooks that mount scripts, and data fixtures/reset between test runs
(volume snapshot/restore with `docker run --volumes-from`).

### 4.8 Workflows (`act`)

`workflow run --cluster dev` passes `--network torresmo-dev` to `act`, so job
containers resolve `redis.cache`. Short names don't resolve in jobs (they are
not in a namespace); this is documented. Containers that a job creates itself
through the Docker socket (Testcontainers, `docker run`) land on the host
default network unless they join `torresmo-dev` explicitly; also documented.

### 4.9 Subnets

Docker Desktop's default address pools allow only a few dozen networks, and this
design uses `1 + namespaces` networks per cluster. Torresmo already picks a free
/16 from `10.244–10.254` per cluster (the cluster's pod CIDR). It is carved
explicitly:

- the lower half (`10.X.0.0/17`) for the environment network;
- one `/24` per namespace network from the upper half (up to 128 namespaces).

If no /24 is free, or a custom pod CIDR is smaller than a /23, the namespace
network gets its subnet from the runtime. Pod IPs that matter (services,
forwards) live on the environment network, so only that network needs a
fixed range.

## 5. Validation done (Docker Desktop, 24/12)

| Assumption | Result |
|---|---|
| Aliases with dots (`redis.cache`, `...svc.torresmo.local`) resolve | ✅ |
| Short alias only on the namespace network: resolves in `cache`, not in `default` (musl) | ✅ |
| Same alias on two containers gives round-robin | ✅ (2 addresses) |
| `--dns-search` + default `ndots:0` on Alpine | ❌, short name fails (glibc works). Hence 4.2 |
| `--dns-search` + `ndots:1` on Alpine | ✅ (fallback option) |
| Add aliases to a running container via disconnect/connect keeping `--ip` | ✅, process kept running, same IP |
| Host → container through `127.0.0.1` published port | ✅ |

Still to validate in the prototype: Podman 4/5 (aardvark-dns), Linux Docker
Engine, rootless Docker, and clients that cache DNS (JVM) across a reconnect.

## 6. Risks

| Risk | Mitigation |
|---|---|
| Alias change via reconnect drops that pod's connections on the namespace/env network for a moment | Only happens when a Service is applied after its pods; `up`/`apply -f` order Services first |
| Clients caching DNS (JVM) | Same as today; pod restarts keep the name, IP may change. Document |
| Network count / subnet exhaustion | Explicit subnets (4.9); fallback to the single-network + `ndots:1` variant |
| Podman DNS differences | Prototype covers Podman before merge; Podman marked experimental until it passes e2e |
| Breaking change for existing clusters | See 7 |

## 7. Migration

- v0.9 refuses to operate on a cluster created with DinD nodes (label
  `torresmo.dev/dind`) and tells the user to run
  `torresmo snapshot create`, `delete cluster`, `create cluster`,
  `snapshot restore` (snapshots are configuration-only, so they move across).
- No DinD mode is kept: keeping both paths would keep all the code this design
  removes.

## 8. What is removed

Node image and its build, the scheduler, `/etc/hosts` DNS sync, the inner
container naming, the `docker exec <node> docker ...` paths for create, delete,
exec, logs and status, and the node-address branch of the forwarder. Rough
estimate: 800–1,000 lines of Go, most of it in `internal/orchestrator`,
`internal/network/dns.go` and `internal/cluster`.

## 9. Implementation plan (one PR each)

1. **Runtime:** network aliases, `--ip`, connect/disconnect, named volumes, and
   subnet allocation in `ContainerRuntime` (Docker and Podman) + real-daemon tests.
2. **Pods direct:** create/delete/exec/logs/status on host containers, per-namespace
   networks, pod and Service aliases. Mock runtime updated.
3. **Services:** alias sync on Service apply/delete, socat relay for
   `port` ≠ `targetPort`.
4. **Forwarder/proxy** over the environment network by Service name.
5. **Nodes removal:** scheduler, node image, `nodes` warning, virtual `local`
   node, DinD-cluster detection message.
6. **Workflows:** `act --network` with `--cluster`.
7. **e2e suite on real Docker in CI:** DNS scoping (musl and glibc images,
   distroless), replicas on the same port, port remap, proxy, pipeline with
   cluster, snapshot, `delete` with no leftovers.
8. **Docs and site:** architecture, migration notes, positioning.

## 10. Decisions

1. Network naming: `torresmo-<cluster>` and `torresmo-<cluster>--<ns>`.
2. `nodes` is ignored with a warning in v0.9 and removed before v1.0.
3. Pods do not publish ports on the host; access is only through `proxy`
   (current behaviour).
4. The whole plan ships in v0.9. v1.0 is released only after all of it is
   implemented and validated by the e2e suite.
