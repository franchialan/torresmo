# tasks-api: a local test environment with Torresmo

A small Go API that uses four real dependencies, and a script that gives you all of them locally in one command, runs the API and its integration tests against them, and cleans everything up afterwards.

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
| Start the services | `torresmo up -f torresmo-env.yaml` creates the environment `tasks-api` with the four addons ([`torresmo-env.yaml`](torresmo-env.yaml)) |
| Wait until they are ready | `torresmo exec` runs `pg_isready`, `redis-cli ping`, `awslocal` and `vault status` inside each service |
| Initialize | `torresmo exec` creates the S3 bucket and writes the token to Vault (the API creates its own table) |
| Reach them from your machine | `torresmo proxy --auto --env` forwards each service to `127.0.0.1` and prints `POSTGRES_HOST`, `POSTGRES_PORT`, …; the script turns them into the variables the API reads ([`config.go`](config.go)) |
| Clean up | `torresmo delete cluster tasks-api`; the script then checks that no container, network or volume is left |

Inside the environment the services are also reachable by name, e.g. `postgres.default:5432`; that is how a containerized app or a `torresmo pipeline` step would reach them.

## Settings

| Variable | Default | |
|---|---|---|
| `TORRESMO` | `torresmo` | Torresmo binary |
| `TASKS_API_TOKEN` | `local-dev-token` | API token written to Vault by `up` |
| `APP_PORT` | 8080, or the next free one | port of the API for `run` |
| `TORRESMO_INSTALL` | | `1` installs or upgrades Torresmo with Homebrew without asking |
| `KEEP` | | `1`: `all` keeps the environment at the end |
| `VERBOSE` | | `1`: verbose test output |
| `READY_TIMEOUT` | `180` | seconds to wait for each service |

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
| start from scratch | `./torresmo.sh down && ./torresmo.sh up` |

`torresmo up` also makes `tasks-api` the active Torresmo context; switch back with `torresmo context set <cluster>`.
