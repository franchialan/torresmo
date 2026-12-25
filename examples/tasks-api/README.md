# tasks-api: a local test environment with Torresmo

A small Go API that uses four real dependencies, and a script that gives you all of them locally in one command, runs the API and its integration tests against them, and cleans everything up afterwards. It also shows the API running inside the environment (with its logs in the Torresmo dashboard), the same tests as a GitHub Actions workflow run locally with `act`, and as a Torresmo pipeline.

| Dependency | Torresmo addon | Used for |
|---|---|---|
| Postgres 16 | `postgres` | storing tasks |
| Redis 7 | `redis` | read cache (`X-Cache: HIT` / `MISS`) |
| S3 (LocalStack) | `localstack` | task attachments |
| Vault | `vault` | the API token, read at start-up |

## Requirements

- Docker (Docker Desktop, Colima, OrbStack or the Docker Engine), running
- [Torresmo](https://github.com/franchialan/torresmo) **0.9 or newer**. `./torresmo.sh check` offers to install or upgrade it with Homebrew.
- Go (the version in [`go.mod`](go.mod))
- Free local ports 5432, 6379, 4566 and 8200, where the services are exposed

## Quick start

```bash
cd examples/tasks-api
./torresmo.sh all      # check, up, test, down: under 30 seconds once the images are pulled
```

Or step by step:

```bash
./torresmo.sh check    # Docker, Torresmo, Go and free ports
./torresmo.sh up       # start and initialize the environment
./torresmo.sh test     # integration tests against the environment
./torresmo.sh run      # the API on http://127.0.0.1:8080; Ctrl+C to stop
./torresmo.sh down     # remove the environment
```

`up` can be run again: an existing environment is reused. `test` and `run` can be repeated as often as you want while it is up.

| Command | What it shows |
|---|---|
| `./torresmo.sh deploy` | the API **inside the environment**: [build](Dockerfile), [deploy](k8s/tasks-api.yaml), logs in the dashboard |
| `./torresmo.sh dashboard [--web]` | pods, services, events and logs of the environment |
| `./torresmo.sh workflow` | [`.github/workflows/ci.yml`](.github/workflows/ci.yml) run locally with `act`, against the environment |
| `./torresmo.sh pipeline` | the same tests as a [`Torresmofile`](Torresmofile) pipeline |
| `./torresmo.sh undeploy` | removes the deployed API |

With the API running (`./torresmo.sh run`), from another terminal:

```bash
TOKEN=local-dev-token
curl -s 127.0.0.1:8080/healthz
curl -s -X POST 127.0.0.1:8080/tasks -H "Authorization: Bearer $TOKEN" -d '{"title":"try torresmo"}'
curl -si 127.0.0.1:8080/tasks/1 | grep -E 'X-Cache|title'      # MISS, then HIT
curl -s -X PATCH 127.0.0.1:8080/tasks/1 -H "Authorization: Bearer $TOKEN" -d '{"done":true}'
curl -s -X PUT 127.0.0.1:8080/tasks/1/attachment -H "Authorization: Bearer $TOKEN" --data-binary @README.md
curl -s 127.0.0.1:8080/tasks/1/attachment | head -3
```

If port 8080 is taken, `run` picks the next free port and prints it; `APP_PORT=9000 ./torresmo.sh run` chooses one.

## What the script does with Torresmo

| Step | Torresmo |
|---|---|
| Start the services | `torresmo up -f torresmo-env.yaml` creates the environment `tasks-api` with the four addons ([`torresmo-env.yaml`](torresmo-env.yaml)); Postgres gets extra server `args` |
| Wait until they are ready | `torresmo up` waits until every service accepts connections at its name |
| Initialize | the `init` steps of `torresmo-env.yaml` run inside the services: `awslocal` creates the S3 bucket, `vault kv put` writes the token (the API creates its own table). They run when `up` installs the addon, not again when it reuses the environment |
| Reach them from your machine | `torresmo proxy --auto --env` forwards each service to `127.0.0.1` and prints `POSTGRES_HOST`, `POSTGRES_PORT`, …; the script turns them into the variables the API reads ([`config.go`](config.go)) |
| Clean up | `torresmo delete cluster tasks-api`; the script then checks that no container, network or volume is left |

Inside the environment the services are also reachable by name, e.g. `postgres.default:5432`; that is how a containerized app or a `torresmo pipeline` step would reach them.

## Inside the environment: `deploy` and the dashboard

`./torresmo.sh run` runs the API on your machine. `./torresmo.sh deploy` runs it **as pods inside the environment**, the way it would run in a cluster:

1. builds the image `tasks-api:dev` ([`Dockerfile`](Dockerfile)). Pods use local images directly, so no registry is needed;
2. applies [`k8s/tasks-api.yaml`](k8s/tasks-api.yaml): a Deployment with 2 replicas, configured with **service names** (`postgres.default:5432`, `redis.default:6379`, …), and a Service mapping port 8090 to the pods' 8080;
3. waits for both replicas, then checks `/healthz` through `torresmo proxy`.

Run it again after changing the code: it rebuilds the image and replaces the pods.

The runtime image is distroless (no shell); service names still resolve, through the container runtime's DNS.

```bash
./torresmo.sh deploy
./torresmo.sh dashboard          # terminal UI: pods, services, events, logs
./torresmo.sh dashboard --web    # the same in the browser, on http://localhost:9876
torresmo logs --cluster tasks-api -f <pod>     # follow one replica's logs
torresmo proxy --auto --cluster tasks-api      # then: curl 127.0.0.1:8090/healthz
./torresmo.sh undeploy
```

## CI locally: GitHub Actions with `act`, and a Torresmo pipeline

Both run the unit tests, then the integration tests against the running environment, reaching the services by name. Start the environment first (`./torresmo.sh up`).

**GitHub Actions** ([`.github/workflows/ci.yml`](.github/workflows/ci.yml)):

```bash
./torresmo.sh workflow    # torresmo workflow run ci.yml --cluster tasks-api
```

- With `--cluster`, the job containers join the environment's network; that is how the `integration` job reaches `postgres.default`.
- It uses [act](https://github.com/nektos/act): installed locally (`brew install act`), or run by Torresmo in a container. The first run pulls the job image (about 1.6 GB) and the `setup-go` action downloads Go, so expect a few minutes; later runs are faster.
- GitHub itself only runs workflows from the repository root, so this file only runs through `act`.

**Torresmo pipeline** ([`Torresmofile`](Torresmofile)):

```bash
./torresmo.sh pipeline    # torresmo pipeline run --cluster tasks-api
```

Each target runs in a fresh `golang` container. The `integration` target lists the four addons, which are already installed by `up`, and runs on the environment's network.

## Settings

| Variable | Default | |
|---|---|---|
| `TORRESMO` | `torresmo` | Torresmo binary |
| `APP_PORT` | 8080, or the next free one | port of the API for `run` |
| `TORRESMO_INSTALL` | | `1` installs or upgrades Torresmo with Homebrew without asking |
| `KEEP` | | `1`: `all` keeps the environment at the end |
| `VERBOSE` | | `1`: verbose test output |
| `READY_TIMEOUT` | `180` | seconds `deploy` waits for the API's pods |

The API itself reads `DATABASE_URL`, `REDIS_ADDR`, `AWS_ENDPOINT_URL`, `S3_BUCKET`, `VAULT_ADDR`, `VAULT_TOKEN`, `VAULT_SECRET_PATH` and `LISTEN_ADDR` ([`config.go`](config.go)), so it runs the same way against any other environment.

## Tests

- `go test ./...`: unit tests, no dependencies needed.
- `./torresmo.sh test` (`go test -tags=integration ./...` with the environment exposed): health of every dependency, the token from Vault, caching and invalidation in Redis, persistence in Postgres, attachments in S3.

## Troubleshooting

| Symptom | What to do |
|---|---|
| `ports … are in use` | something else listens there, often a local Postgres or a `docker compose` stack; stop it, or run `docker ps` to find it |
| a service is not ready after the timeout | `torresmo logs --cluster tasks-api postgres-0` (or `redis-0`, `localstack-0`, `vault-0`) |
| `the environment is not running` | `./torresmo.sh up` |
| `deploy`: a pod stopped | the script prints its logs; often the environment was not initialized (`./torresmo.sh up`) |
| `workflow`: `authentication required` while fetching actions | an invalid `GITHUB_TOKEN` in your shell: `unset GITHUB_TOKEN`, or pass a valid one (see [workflows](../../docs/workflows.md)) |
| start from scratch | `./torresmo.sh down && ./torresmo.sh up` |
| remove the image built by `deploy` | `docker rmi tasks-api:dev` |

`torresmo up` also makes `tasks-api` the active Torresmo context; switch back with `torresmo context set <cluster>`.
