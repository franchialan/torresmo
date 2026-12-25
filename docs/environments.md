# Environments

An **environment** is what your app needs to run its tests: databases, caches, queues, cloud emulators, and your own services, on one machine. Torresmo builds it from one file, `torresmo-env.yaml`, with `torresmo up`, and removes it with `torresmo delete cluster`, leaving nothing behind.

- [The environment file](#the-environment-file)
- [What `torresmo up` does](#what-torresmo-up-does)
- [Init steps](#init-steps)
- [Server arguments](#server-arguments)
- [How it runs](#how-it-runs)
- [Service names](#service-names)
- [Reaching services from your machine](#reaching-services-from-your-machine)
- [Limits](#limits)
- [Clusters created before v0.9](#clusters-created-before-v09)

For a complete project using all of this, see the [tasks-api example](../examples/tasks-api).

## The environment file

```yaml
apiVersion: torresmo.io/v1
kind: Environment
metadata:
  name: shop                      # the cluster's name
spec:
  cluster:
    profile: standard             # light | standard | heavy: CPU and memory limit of each pod
    networking:
      podCIDR: 10.250.0.0/16      # optional; by default a free /16 from 10.244–10.254
  addons:
    - name: postgres
      config: {user: shop, password: shop, database: shop}
      args: ["-c", "max_connections=300"]
      init:
        - run: psql -U shop -d shop -v ON_ERROR_STOP=1
          stdin: ./db/schema.sql
    - name: redis
    - name: localstack
      config: {services: "s3,sqs"}
      init:
        - run: awslocal s3 mb s3://shop-uploads
        - run: sh
          stdin: ./scripts/localstack-setup.sh
    - name: vault
      init:
        - run: vault kv put secret/shop api_key=local-dev
  manifests:                      # Kubernetes-style YAML applied last (files or directories)
    - ./k8s/
```

| Field | |
|---|---|
| `metadata.name` | The cluster's name: the name used by `--cluster`, the context, and in container and network names. |
| `spec.cluster.profile` | CPU and memory limit of **each pod**: `light` 0.5 CPU / 512 MiB, `standard` 1 CPU / 1 GiB (default), `heavy` 2 CPU / 2 GiB. See `torresmo profile list`. |
| `spec.cluster.networking.podCIDR` | The cluster's address block. Leave it out unless it clashes with your network. |
| `spec.cluster.nodes` | Ignored since v0.9, with a warning. Pods no longer run inside nodes. |
| `spec.addons[]` | `name`, `version`, `namespace` (default `default`), `config` (see [Addons](addons.md)), [`args`](#server-arguments), [`init`](#init-steps). |
| `spec.manifests[]` | Files or directories of `Pod`, `Deployment`, `Service` and `Namespace` manifests, relative to the environment file. |

`torresmo share export -o torresmo-env.yaml` writes a file like this from a running cluster: addons with their version, config and args. Init steps are not recorded anywhere but in the file you write, so keep that file in your repository and share it.

## What `torresmo up` does

```bash
torresmo up                      # reads ./torresmo-env.yaml
torresmo up -f path/to/env.yaml
```

1. **Creates the cluster**, or **reuses it** if it exists. On reuse, nothing is recreated: only missing addons are installed. A different profile is reported, not applied: delete and recreate the cluster to change it.
2. **Installs the addons** that are not installed yet.
3. **Waits until every addon is ready**: every port of its service accepts connections at its name (`postgres.default:5432`), checked from inside the environment, for up to 90 seconds. For Postgres the port only opens once its own initialization is over.
4. **Runs the init steps** of the addons installed in step 2, in file order. All addons are ready by then, so a step may use another addon.
5. **Applies the manifests.** Applying them again is safe: unchanged resources are left alone (see [`torresmo apply`](cli-reference.md#torresmo-apply)).

`up` sets the cluster as the active context. Running it again is safe and fast: nothing is reinstalled, and init steps do not run again.

## Init steps

```yaml
init:
  - run: awslocal s3 mb s3://shop-uploads
  - run: psql -U shop -d shop -v ON_ERROR_STOP=1
    stdin: ./db/schema.sql
```

- **`run`** is run with `sh -c` **inside the addon's pod**, with the pod's environment. The tools of the image are there: `psql` in Postgres, `redis-cli` in Redis, `awslocal` in LocalStack, `vault` (with `VAULT_ADDR` and `VAULT_TOKEN` set) in Vault. Nothing has to be installed on your machine.
- **`stdin`** (optional) is a file on your machine, relative to the environment file, sent to the command's standard input. Existing scripts work as they are: `run: sh` with `stdin: ./setup.sh`, or `run: psql …` with `stdin: ./init.sql`.
- Steps run **once**, when `up` installs the addon. To run them again, remove the addon (`torresmo addon remove`) or delete the cluster, then run `up`.
- A step that fails (non-zero exit) stops `up` with an error showing the step and its output:

  ```
  ✗ init step 2 of "postgres" (psql -U shop -d shop -v ON_ERROR_STOP=1) exited with code 3:
      ERROR:  role "app" already exists
  ```

- The addon's image needs a shell (`sh`).

## Server arguments

```yaml
- name: postgres
  args: ["-c", "max_connections=300", "-c", "log_statement=all"]
- name: redis
  args: ["--appendonly", "yes"]
```

`args` are added to the server's command line. Postgres (`postgres …`) and Redis (`redis-server …`) accept them; other addons refuse them (`addon "vault" does not accept args`). They are recorded with the addon, so snapshots and `share export` keep them.

## How it runs

Torresmo runs everything as **plain containers on your Docker or Podman**:

- **A pod is one container**, named `torresmo-<cluster>_<namespace>_<pod>`. It uses the first container of a pod spec. `docker ps` shows them.
- **Images come from your runtime.** An image you built locally (`docker build -t my-api:dev .`) can be used in a manifest directly, and private registries work with your usual `docker login`.
- **Nothing is privileged**, and nothing runs inside another container.
- **Each cluster has its own networks**:

  | Network | Who joins it | Names on it |
  |---|---|---|
  | `torresmo-<cluster>` | every pod | qualified names: `redis.cache`, `redis.cache.svc.torresmo.local`, `<pod>.<namespace>` |
  | `torresmo-<cluster>--<namespace>` | the pods of one namespace | short names: `redis`, `<pod>` |

  A container only resolves the names of the networks it is on, so short names resolve only within their namespace. The cluster's address block is split between these networks: the environment network gets the lower half, each namespace a `/24` of the upper half (up to 128 namespaces per cluster).
- **Profiles limit each pod** (CPU and memory), see `torresmo profile list`.
- `torresmo get nodes` shows a single node, `local`, and `get clusters` shows `1/1`: they are kept so scripts keep working.
- **Deleting** a cluster removes its containers, networks and volumes. Deleting a pod gives its process 3 seconds to exit before it is killed.

## Service names

A Service makes its pods reachable by name, through the container runtime's DNS. Nothing is written into the containers, so the names also work in images without a shell (distroless, scratch).

| From | Name |
|---|---|
| a pod in the same namespace | `redis`, `redis.cache`, `redis.cache.svc`, `redis.cache.svc.torresmo.local` |
| a pod in another namespace | `redis.cache`, `redis.cache.svc`, `redis.cache.svc.torresmo.local` |
| a pipeline target with `addons` or `needs_cluster` | `redis.cache` (and the short name for the `default` namespace) |
| a workflow job with `torresmo workflow run --cluster` | `redis.cache` |
| your machine | not directly: see [below](#reaching-services-from-your-machine) |

Pods also resolve by name: `<pod>` in their namespace, `<pod>.<namespace>` from anywhere in the cluster.

- **Several replicas** behind a Service share its name; DNS returns all of them, and clients spread connections over them. Replicas can listen on the same port, since each pod has its own IP.
- **`port` different from `targetPort`** (e.g. `80` → `8080`): Torresmo starts a small relay, `torresmo-<cluster>_<namespace>_<service>.svc`, that answers on the service's ports and forwards to the pods. TCP only: UDP ports of such a service are not served, and a warning event says so. When the remap goes away, so does the relay.
- **`CLUSTER-IP`** in `torresmo get services` is the address behind the name: the backing pod, or the relay of a remapped service. Clients should use the name.
- **`type: NodePort` and `LoadBalancer`** are accepted and behave like `ClusterIP`.

## Reaching services from your machine

Ports are not published on your machine. Use `torresmo proxy`:

```bash
torresmo proxy --auto                 # every service, on localhost at its own port
torresmo proxy --auto --env           # the same, printing POSTGRES_HOST=127.0.0.1, POSTGRES_PORT=5432, ...
torresmo proxy postgres-0 15432:5432  # one pod port, on a local port of your choice
```

Forwards listen on `127.0.0.1` only. They target the service's or pod's **name**, so a service forward spreads connections over its replicas and keeps working when a pod is recreated with another IP. Ctrl+C stops them and removes their containers.

## Limits

- **No Kubernetes API.** Manifests use Kubernetes' format, but there is no API server: `kubectl`, client libraries, controllers, ConfigMaps or Secrets do not exist. If your app talks to the Kubernetes API, use kind or k3d for that part.
- Supported kinds: `Pod`, `Deployment`, `Service`, `Namespace`. Only a pod's first container runs, and pod volumes are not supported.
- Deployments replace all their pods at once when their template changes; there is no rolling update.
- Containers that a workflow job or a test starts itself through the Docker socket (Testcontainers, `docker run`) are not on the cluster's networks unless they join `torresmo-<cluster>` explicitly.

## Clusters created before v0.9

Before v0.9, pods ran inside privileged Docker-in-Docker "node" containers. Those clusters are refused with:

```
cluster "dev" was created by Torresmo before v0.9, whose pods ran inside cluster nodes; recreate it:
  torresmo snapshot create --cluster dev --name dev-pre-0.9   # its configuration: addons, deployments, services
  torresmo delete cluster dev
  torresmo snapshot restore dev-pre-0.9                           # creates the cluster again
Container data (e.g. database contents) is not kept
```

Follow the three steps, or just delete the cluster and run `torresmo up` again. Files with `nodes:` and the `--nodes` flag keep working; node counts are ignored with a warning.
