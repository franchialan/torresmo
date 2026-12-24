#!/usr/bin/env bash
# torresmo.sh: local test environment for tasks-api, built with Torresmo.
#
#   ./torresmo.sh check   check the prerequisites (Docker, Torresmo, Go, free ports)
#   ./torresmo.sh up      start Postgres, Redis, LocalStack and Vault, and initialize them
#   ./torresmo.sh run     run the API on http://127.0.0.1:8080 against the environment
#   ./torresmo.sh test    run the integration tests against the environment
#   ./torresmo.sh down    remove the environment, leaving nothing behind
#   ./torresmo.sh all     check, up, test and down (KEEP=1 keeps the environment)
#
#   ./torresmo.sh deploy     build the image and run the API inside the environment
#   ./torresmo.sh undeploy   remove the API from the environment
#   ./torresmo.sh dashboard  open the Torresmo dashboard (--web for the browser)
#   ./torresmo.sh workflow   run .github/workflows/ci.yml locally with act
#   ./torresmo.sh pipeline   run the Torresmofile pipeline (unit, then integration)
#
# Settings (environment variables):
#   TORRESMO          torresmo binary (default: torresmo)
#   TASKS_API_TOKEN   API token stored in Vault (default: local-dev-token)
#   APP_PORT          port of the API for `run` (default: 8080, or the next free one)
#   TORRESMO_INSTALL  1 = install or upgrade Torresmo with Homebrew without asking
#   KEEP              1 = `all` keeps the environment at the end
#   VERBOSE           1 = verbose test output
set -euo pipefail

cd "$(dirname "$0")"

TORRESMO=${TORRESMO:-torresmo}
TOKEN=${TASKS_API_TOKEN:-local-dev-token}
ENV_FILE=torresmo-env.yaml
CLUSTER=$(awk '/^metadata:/ {m = 1} m && /name:/ {print $2; exit}' "$ENV_FILE")
MIN_TORRESMO=0.9.0
BUCKET=tasks-attachments
SECRET_PATH=secret/tasks-api
PORTS=(5432 6379 4566 8200) # Postgres, Redis, LocalStack, Vault on localhost
READY_TIMEOUT=${READY_TIMEOUT:-180}

if [[ -t 1 ]]; then
	BOLD=$'\e[1m' GREEN=$'\e[32m' YELLOW=$'\e[33m' RED=$'\e[31m' RESET=$'\e[0m'
else
	BOLD='' GREEN='' YELLOW='' RED='' RESET=''
fi
step() { printf '\n%s==> %s%s\n' "$BOLD" "$*" "$RESET"; }
ok() { printf '  %s✓%s %s\n' "$GREEN" "$RESET" "$*"; }
warn() { printf '  %s!%s %s\n' "$YELLOW" "$RESET" "$*"; }
fail() {
	printf '  %s✗ %s%s\n' "$RED" "$*" "$RESET" >&2
	exit 1
}

# version_ge A B: true when version A >= B (numeric x.y.z).
version_ge() {
	[[ "$(printf '%s\n%s\n' "$2" "$1" | sort -t. -k1,1n -k2,2n -k3,3n | head -1)" == "$2" ]]
}

confirm() {
	[[ "${TORRESMO_INSTALL:-}" == 1 ]] && return 0
	[[ -t 0 ]] || return 1
	read -r -p "  $1 [y/N] " answer
	[[ "$answer" == [yY]* ]]
}

port_in_use() {
	if command -v lsof >/dev/null; then
		lsof -nP -iTCP:"$1" -sTCP:LISTEN >/dev/null 2>&1
	else
		(exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null
	fi
}

cluster_exists() {
	grep -qx "$CLUSTER" <<<"$("$TORRESMO" get clusters 2>/dev/null | awk 'NR > 1 {print $1}')"
}

# --- check -------------------------------------------------------------------

check_torresmo() {
	if ! command -v "$TORRESMO" >/dev/null; then
		command -v brew >/dev/null || fail "Torresmo is not installed. See https://github.com/franchialan/torresmo#installation"
		confirm "Torresmo is not installed. Install it with Homebrew?" || fail "Torresmo is required: brew install franchialan/torresmo/torresmo"
		brew install franchialan/torresmo/torresmo
	fi
	local version
	version=$("$TORRESMO" version | awk 'NR == 1 {print $3}')
	if [[ "$version" == *-dev* ]]; then
		warn "Torresmo $version is a development build; assuming it is at least $MIN_TORRESMO"
		return
	fi
	if ! version_ge "$version" "$MIN_TORRESMO"; then
		if command -v brew >/dev/null && confirm "Torresmo $version is older than $MIN_TORRESMO. Upgrade it with Homebrew?"; then
			brew update && brew upgrade torresmo
			version=$("$TORRESMO" version | awk 'NR == 1 {print $3}')
			version_ge "$version" "$MIN_TORRESMO" || fail "Torresmo is still $version after the upgrade"
		else
			fail "Torresmo $version is too old: this example needs $MIN_TORRESMO or newer (brew upgrade torresmo)"
		fi
	fi
	ok "Torresmo $version"
}

check() {
	step "Checking prerequisites"
	command -v docker >/dev/null || fail "Docker is not installed"
	docker info >/dev/null 2>&1 || fail "Docker is not running (start Docker Desktop, Colima or the Docker daemon)"
	ok "Docker $(docker version --format '{{.Server.Version}}' 2>/dev/null)"

	check_torresmo

	command -v go >/dev/null || fail "Go is not installed (https://go.dev/dl)"
	local have need
	have=$(go env GOVERSION | sed 's/^go//; s/[^0-9.].*//')
	need=$(awk '/^go / {print $2}' go.mod)
	version_ge "$have" "$need" || fail "Go $have is too old: go.mod needs $need"
	ok "Go $have"

	# The ports are opened by `torresmo proxy`; when the environment is up and
	# a proxy is running, they belong to it.
	# A string, not an array: macOS ships bash 3.2, where an empty array
	# trips `set -u`.
	local busy='' p
	for p in "${PORTS[@]}"; do
		if port_in_use "$p"; then busy="$busy $p"; fi
	done
	busy=${busy# }
	if [[ -n "$busy" ]]; then
		if [[ -n "$(docker ps -q --filter label=torresmo.dev/forwarder=true --filter "label=torresmo.dev/cluster=$CLUSTER")" ]]; then
			warn "ports $busy are in use by a Torresmo proxy of this environment (another ./torresmo.sh run or test?)"
		else
			for p in $busy; do
				warn "port $p: $(lsof -nP -iTCP:"$p" -sTCP:LISTEN 2>/dev/null | awk 'NR == 2 {print $1 " (pid " $2 ")"}')"
			done
			fail "ports $busy are in use; stop what listens there (e.g. a local Postgres or docker compose)"
		fi
	else
		ok "ports ${PORTS[*]} are free"
	fi
}

# --- up ----------------------------------------------------------------------

# in_pod POD CMD...: run a command in a pod of the environment, quietly.
in_pod() {
	local pod=$1
	shift
	"$TORRESMO" exec --cluster "$CLUSTER" "$pod" -- "$@" >/dev/null 2>&1
}

wait_for() {
	local what=$1 pod=$2
	shift 2
	local deadline=$((SECONDS + READY_TIMEOUT))
	until in_pod "$pod" "$@"; do
		((SECONDS < deadline)) || fail "$what was not ready after ${READY_TIMEOUT}s (torresmo logs --cluster $CLUSTER $pod)"
		sleep 2
	done
	ok "$what is ready"
}

up() {
	step "Starting the environment \"$CLUSTER\""
	if cluster_exists; then
		ok "environment already exists; reusing it (./torresmo.sh down to start over)"
	else
		"$TORRESMO" up -f "$ENV_FILE"
	fi

	step "Waiting for the services"
	wait_for Postgres postgres-0 pg_isready -U tasks -d tasks
	wait_for Redis redis-0 redis-cli ping
	wait_for LocalStack localstack-0 awslocal s3api list-buckets
	wait_for Vault vault-0 vault status

	step "Initializing"
	in_pod localstack-0 sh -c "awslocal s3api head-bucket --bucket $BUCKET || awslocal s3 mb s3://$BUCKET" ||
		fail "could not create the S3 bucket $BUCKET"
	ok "S3 bucket $BUCKET"
	in_pod vault-0 vault kv put "$SECRET_PATH" "api_token=$TOKEN" || fail "could not write $SECRET_PATH to Vault"
	ok "Vault secret $SECRET_PATH (api_token)"
	ok "the tables are created by the API itself on start-up"
}

# --- run / test ----------------------------------------------------------------

PROXY_PID='' CHILD_PID='' WORK_DIR=''

stop_proxy() {
	if [[ -n "$PROXY_PID" ]] && kill -0 "$PROXY_PID" 2>/dev/null; then
		kill -INT "$PROXY_PID" 2>/dev/null || true
		wait "$PROXY_PID" 2>/dev/null || true
	fi
	PROXY_PID=''
}

cleanup() {
	if [[ -n "$CHILD_PID" ]] && kill -0 "$CHILD_PID" 2>/dev/null; then
		kill -TERM "$CHILD_PID" 2>/dev/null || true
		wait "$CHILD_PID" 2>/dev/null || true
	fi
	stop_proxy
	if [[ -n "$WORK_DIR" ]]; then rm -rf "$WORK_DIR"; fi
}

# Ctrl+C and SIGTERM end the script at once and clean up. Children run in the
# background and are awaited (run_child), because bash defers traps while a
# foreground child runs.
install_traps() {
	trap cleanup EXIT
	trap 'exit 130' INT
	trap 'exit 143' TERM
}

run_child() {
	"$@" &
	CHILD_PID=$!
	local status=0
	wait "$CHILD_PID" || status=$?
	CHILD_PID=''
	return "$status"
}

# start_proxy exposes the services on localhost and exports the variables the
# API reads (see config.go), from the KEY=value lines of `proxy --env`. It
# waits for the four dependencies, or for $1 services.
start_proxy() {
	local want=${1:-${#PORTS[@]}}
	cluster_exists || fail "the environment is not running: ./torresmo.sh up"
	install_traps
	WORK_DIR=$(mktemp -d)
	local out=$WORK_DIR/proxy.env errs=$WORK_DIR/proxy.err
	step "Exposing the services on localhost"
	"$TORRESMO" proxy --auto --env --cluster "$CLUSTER" >"$out" 2>"$errs" &
	PROXY_PID=$!

	local deadline=$((SECONDS + 60))
	until [[ $(grep -c '_PORT=' "$out") -ge $want ]]; do
		if ! kill -0 "$PROXY_PID" 2>/dev/null; then
			cat "$errs" >&2
			fail "torresmo proxy exited"
		fi
		((SECONDS < deadline)) || fail "torresmo proxy did not expose every service: $(tr '\n' ' ' <"$errs")"
		sleep 1
	done

	set -a
	# shellcheck disable=SC1090
	. "$out"
	set +a
	export DATABASE_URL="postgres://tasks:tasks@${POSTGRES_HOST}:${POSTGRES_PORT}/tasks?sslmode=disable"
	export REDIS_ADDR="${REDIS_HOST}:${REDIS_PORT}"
	export AWS_ENDPOINT_URL="http://${LOCALSTACK_HOST}:${LOCALSTACK_PORT}"
	export AWS_REGION=us-east-1 AWS_ACCESS_KEY_ID=test AWS_SECRET_ACCESS_KEY=test
	export S3_BUCKET=$BUCKET
	export VAULT_ADDR="http://${VAULT_HOST}:${VAULT_PORT}" VAULT_TOKEN=root
	export VAULT_SECRET_PATH="secret/data/${SECRET_PATH#secret/}"
	ok "Postgres $POSTGRES_HOST:$POSTGRES_PORT, Redis $REDIS_ADDR, LocalStack $AWS_ENDPOINT_URL, Vault $VAULT_ADDR"
}

# app_port prints the port for the API: APP_PORT when set (it must be free),
# else 8080 or the next free port.
app_port() {
	local p
	if [[ -n "${APP_PORT:-}" ]]; then
		if port_in_use "$APP_PORT"; then fail "APP_PORT $APP_PORT is in use"; fi
		echo "$APP_PORT"
		return
	fi
	for p in $(seq 8080 8099); do
		if ! port_in_use "$p"; then
			echo "$p"
			return
		fi
	done
	fail "no free port between 8080 and 8099; set APP_PORT"
}

run() {
	local port
	port=$(app_port)
	if [[ "$port" != 8080 && -z "${APP_PORT:-}" ]]; then warn "port 8080 is in use; the API uses $port"; fi
	start_proxy
	export LISTEN_ADDR=127.0.0.1:$port
	local url=http://127.0.0.1:$port
	step "Running tasks-api on $url (Ctrl+C to stop)"
	go build -o "$WORK_DIR/tasks-api" .
	cat <<TRY
  Try it from another terminal:
    curl -s $url/healthz
    curl -s -X POST $url/tasks -H 'Authorization: Bearer $TOKEN' -d '{"title":"try torresmo"}'
    curl -si $url/tasks/1 | grep -E 'X-Cache|title'
    curl -s -X PUT $url/tasks/1/attachment -H 'Authorization: Bearer $TOKEN' --data-binary @README.md
    curl -s $url/tasks/1/attachment | head -3
TRY
	run_child "$WORK_DIR/tasks-api"
}

test_() {
	start_proxy
	step "Running the integration tests"
	local args=(-tags=integration -count=1)
	if [[ "${VERBOSE:-}" == 1 ]]; then args+=(-v); fi
	run_child go test "${args[@]}" ./...
}

# --- inside the environment ----------------------------------------------------

APP=tasks-api
IMAGE=tasks-api:dev

# pod_phases prints "<pod> <status>" for the API's pods.
pod_phases() {
	"$TORRESMO" get pods --cluster "$CLUSTER" 2>/dev/null | awk -v app="$APP-" 'index($2, app) == 1 {print $2, $4}'
}

deploy() {
	cluster_exists || fail "the environment is not running: ./torresmo.sh up"
	step "Building the image $IMAGE"
	docker build --quiet -t "$IMAGE" . >/dev/null || fail "docker build failed (run: docker build -t $IMAGE .)"
	ok "built $IMAGE; pods use the local image, no registry needed"

	step "Deploying $APP"
	# The tag does not change between builds, so the deployment is recreated
	# to start pods from the new image. (A manifest with a new image or env
	# would be rolled out by `torresmo apply` alone.)
	"$TORRESMO" delete deployment "$APP" --cluster "$CLUSTER" >/dev/null 2>&1 || true
	"$TORRESMO" apply --cluster "$CLUSTER" -f k8s/tasks-api.yaml >/dev/null || fail "torresmo apply failed"

	local deadline=$((SECONDS + READY_TIMEOUT)) phases running
	while :; do
		phases=$(pod_phases)
		running=$(grep -c ' Running$' <<<"$phases" || true)
		if grep -qE ' (Failed|Succeeded)$' <<<"$phases"; then
			local pod
			pod=$(awk '$2 != "Running" {print $1; exit}' <<<"$phases")
			"$TORRESMO" logs --cluster "$CLUSTER" "$pod" --tail 20 >&2 || true
			fail "pod $pod stopped (logs above)"
		fi
		if ((running >= 2)) && all_listening "$phases"; then break; fi
		((SECONDS < deadline)) || fail "the pods did not start within ${READY_TIMEOUT}s: $(tr '\n' ' ' <<<"$phases")"
		sleep 2
	done
	ok "2 replicas running: $(awk '{print $1}' <<<"$phases" | tr '\n' ' ')"

	start_proxy 5
	local port=${TASKS_API_PORT:-}
	[[ -n "$port" ]] || fail "the proxy did not expose $APP"
	if curl -fsS --max-time 5 "http://127.0.0.1:$port/healthz" >/dev/null; then
		ok "http://127.0.0.1:$port/healthz answered from inside the environment"
	else
		fail "the deployed API did not answer on http://127.0.0.1:$port/healthz"
	fi
	stop_proxy

	step "Done"
	cat <<NEXT
  Look at it:   ./torresmo.sh dashboard          (pods, services, events, logs; --web for the browser)
  Logs:         torresmo logs --cluster $CLUSTER -f $(awk 'NR == 1 {print $1}' <<<"$phases")
  Reach it:     torresmo proxy --auto --cluster $CLUSTER   then   curl 127.0.0.1:$port/healthz
NEXT
}

# all_listening reports whether every pod's log shows the server listening.
all_listening() {
	local pod _
	while read -r pod _; do
		grep -q "listening on" <<<"$("$TORRESMO" logs --cluster "$CLUSTER" "$pod" 2>/dev/null)" || return 1
	done <<<"$1"
}

undeploy() {
	step "Removing $APP from the environment"
	local what
	for what in deployment service; do
		if "$TORRESMO" delete "$what" "$APP" --cluster "$CLUSTER" >/dev/null 2>&1; then ok "$what $APP removed"; else ok "no $what $APP"; fi
	done
}

dashboard() {
	cluster_exists || fail "the environment is not running: ./torresmo.sh up"
	exec "$TORRESMO" dashboard --cluster "$CLUSTER" "$@"
}

# --- CI locally ------------------------------------------------------------------

workflow() {
	cluster_exists || fail "the environment is not running: ./torresmo.sh up"
	command -v act >/dev/null || warn "act is not installed; Torresmo runs it in a container (faster: brew install act)"
	step "Running .github/workflows/ci.yml with act; jobs join the environment's network"
	"$TORRESMO" workflow run ci.yml --cluster "$CLUSTER"
}

pipeline() {
	cluster_exists || fail "the environment is not running: ./torresmo.sh up"
	step "Running the Torresmofile pipeline against the environment"
	"$TORRESMO" pipeline run --cluster "$CLUSTER"
}

# --- down --------------------------------------------------------------------

down() {
	step "Removing the environment \"$CLUSTER\""
	if cluster_exists; then
		"$TORRESMO" delete cluster "$CLUSTER"
	else
		ok "environment does not exist"
	fi
	local label="label=torresmo.dev/cluster=$CLUSTER" left
	left=$(($(docker ps -aq --filter "$label" | wc -l) + $(docker network ls -q --filter "$label" | wc -l) + $(docker volume ls -q --filter "$label" | wc -l)))
	((left == 0)) || fail "$left container(s), network(s) or volume(s) were left behind (docker ps -a --filter $label)"
	ok "no containers, networks or volumes left"
}

all() {
	check
	up
	local status=0
	(test_) || status=$? # a subshell: its traps and proxy end with it
	if [[ "${KEEP:-}" == 1 ]]; then
		step "Keeping the environment (KEEP=1); remove it with ./torresmo.sh down"
	else
		down
	fi
	if ((status == 0)); then
		step "${GREEN}All done${RESET}"
	fi
	return "$status"
}

usage() { sed -n '2,23p' "$0" | sed 's/^# \{0,1\}//'; }

case "${1:-}" in
check) check ;;
up) up ;;
run) run ;;
test) test_ ;;
down) down ;;
all) all ;;
deploy) deploy ;;
undeploy) undeploy ;;
dashboard)
	shift
	dashboard "$@"
	;;
workflow) workflow ;;
pipeline) pipeline ;;
-h | --help | help | '') usage ;;
*)
	usage
	exit 2
	;;
esac
