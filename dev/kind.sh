#!/usr/bin/env bash
# The kind loop (docs/development.md). The make targets dev/doctor, dev/up, dev/down, dev/reload and dev/logs run it
# with the settings below; run it through them.
#
#   MODE           fake (default), real-agent or real: where the code host and the agent come from
#   KIND_VERSION, KUBECTL_VERSION, HELM_VERSION   pinned in the Makefile; dev/doctor wants at least that minor
#   DEV_PORT, FAKEGH_PORT                          local ports the API and fakegh are forwarded to
#   DEV_APP_KEY                                    the development GitHub App key fakegh trusts
set -euo pipefail

cluster=factory-dev
ctx=kind-$cluster
state=build/dev/kind
mode=${MODE:-fake}
dev_port=${DEV_PORT:-8080}
fakegh_port=${FAKEGH_PORT:-8081}
app_key=${DEV_APP_KEY:-build/dev/github-app.pem}
make=${MAKE:-make}

usage() {
	cat <<EOF
Usage: dev/kind.sh doctor|up|down|reload|logs   (run it as make dev/<command>)

  doctor  check Docker, kind, kubectl, helm, memory and ports, and print the fix for each failure
  up      create the kind cluster $cluster if needed, build and load the images, install the chart; safe to repeat
  down    delete the cluster and its port-forwards
  reload  rebuild and load the images, restart the server
  logs    follow the server and the newest worker Job

MODE=$mode (fake, real-agent or real); docs/development.md describes each.
EOF
}

k() { kubectl --context "$ctx" "$@"; }

# at_least VERSION WANT: VERSION's major.minor is WANT's or newer.
at_least() {
	local want
	want=$(cut -d. -f1-2 <<<"$2")
	[[ "$(printf '%s\n%s\n' "$want" "$1" | sort -V | head -1)" == "$want" ]]
}

forwarding() { [[ -f $state/forward-$1.pid ]] && kill -0 "$(cat "$state/forward-$1.pid")" 2>/dev/null; }

worker_image() {
	case $mode in
	fake) echo factory-worker-dev:fake ;;
	real-agent) echo factory-worker-dev:real-agent ;;
	real) echo factory-worker:dev ;;
	esac
}

doctor() {
	local problems=0
	ok() { printf '  ok    %s\n' "$1"; }
	fail() {
		printf '  FAIL  %s\n        fix: %s\n' "$1" "$2"
		problems=$((problems + 1))
	}
	tool() { # name, version, pinned, install hint
		if [[ -z $2 ]]; then
			fail "$1 is not installed" "install $1 $3 or newer: $4"
		elif ! at_least "$2" "$3"; then
			fail "$1 is $2, want $(cut -d. -f1-2 <<<"$3") or newer" "upgrade $1 to $3: $4"
		else
			ok "$1 $2"
		fi
	}
	echo "Checking what make dev/up needs (MODE=$mode):"
	case $mode in fake | real-agent | real) ok "MODE=$mode" ;; *) fail "MODE=$mode is not a mode" "use MODE=fake, MODE=real-agent or MODE=real" ;; esac
	if ! command -v docker >/dev/null; then
		fail "docker is not installed" "install Docker Desktop (https://docs.docker.com/get-docker/) or Docker Engine"
	elif ! docker info >/dev/null 2>&1; then
		fail "Docker is not running" "start Docker Desktop, or the docker daemon (sudo systemctl start docker)"
	else
		local mem
		mem=$(docker info --format '{{.MemTotal}}')
		if ((mem < 4 * 1024 * 1024 * 1024)); then
			fail "Docker has $((mem / 1024 / 1024)) MiB of memory, want 4 GiB" "give Docker more memory: Docker Desktop > Settings > Resources > Memory"
		else
			ok "Docker is running with $((mem / 1024 / 1024 / 1024)) GiB of memory"
		fi
	fi
	tool kind "$(kind version 2>/dev/null | awk '{print $2}' | tr -d v)" "$KIND_VERSION" \
		"brew install kind, or go install sigs.k8s.io/kind@v$KIND_VERSION (https://kind.sigs.k8s.io/docs/user/quick-start/#installation)"
	tool kubectl "$(kubectl version --client 2>/dev/null | awk '/Client Version/ {print $3}' | tr -d v)" "$KUBECTL_VERSION" \
		"brew install kubectl (https://kubernetes.io/docs/tasks/tools/)"
	tool helm "$(helm version --short 2>/dev/null | cut -d+ -f1 | tr -d v)" "$HELM_VERSION" \
		"brew install helm (https://helm.sh/docs/intro/install/)"
	if command -v openssl >/dev/null; then ok "openssl"; else fail "openssl is not installed" "brew install openssl, or apt-get install openssl"; fi
	local name port var
	for name in factory fakegh; do
		if [[ $name == factory ]]; then port=$dev_port var=DEV_PORT; else port=$fakegh_port var=FAKEGH_PORT; fi
		if forwarding "$name"; then
			ok "port $port forwards to $name (make dev/up)"
		elif (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
			fail "port $port is in use" "stop what listens there (lsof -i :$port), or pick another with $var=<port>"
		else
			ok "port $port is free"
		fi
	done
	if [[ $mode != fake ]]; then
		if [[ -n ${ANTHROPIC_API_KEY:-} ]]; then ok "ANTHROPIC_API_KEY is set"; else fail "ANTHROPIC_API_KEY is not set" "export ANTHROPIC_API_KEY=<a model API key> (MODE=$mode runs Claude Code)"; fi
	fi
	if [[ $mode == real ]]; then
		if [[ -n ${GITHUB_APP_ID:-} ]]; then ok "GITHUB_APP_ID is set"; else fail "GITHUB_APP_ID is not set" "export GITHUB_APP_ID=<your test App's ID> (docs/development.md, real mode)"; fi
		if [[ -r ${GITHUB_APP_KEY_FILE:-} ]]; then ok "GITHUB_APP_KEY_FILE is readable"; else fail "GITHUB_APP_KEY_FILE is not a readable file" "export GITHUB_APP_KEY_FILE=<path to the App's .pem private key>"; fi
	fi
	if ((problems > 0)); then
		echo "$problems problem(s). Fix them, then run make dev/doctor again."
		return 1
	fi
	echo "Ready for make dev/up."
}

need_cluster() {
	if ! kind get clusters 2>/dev/null | grep -qx "$cluster"; then
		echo "There is no kind cluster $cluster. Run make dev/up first."
		exit 1
	fi
}

stop_forwards() {
	local f
	for f in "$state"/forward-*.pid; do
		[[ -f $f ]] || continue
		kill "$(cat "$f")" 2>/dev/null || true
		rm -f "$f"
	done
}

# forward NAME SERVICE LOCAL REMOTE starts a port-forward that outlives make, and waits for it to answer.
forward() {
	nohup kubectl --context "$ctx" -n factory port-forward "svc/$2" "$3:$4" >"$state/forward-$1.log" 2>&1 &
	echo $! >"$state/forward-$1.pid"
	for _ in $(seq 30); do
		if (exec 3<>"/dev/tcp/127.0.0.1/$3") 2>/dev/null; then return 0; fi
		sleep 1
	done
	echo "The port-forward to $2 did not come up; see $state/forward-$1.log."
	exit 1
}

build_images() {
	# The server and worker builds share nothing, so they run at once.
	"$make" build/image IMAGE=factory:dev &
	local server=$!
	"$make" build/image/worker WORKER_IMAGE=factory-worker:dev
	wait "$server"
	if [[ $mode != real ]]; then
		docker build -f Dockerfile.dev --target "worker-$mode" --build-arg WORKER_IMAGE=factory-worker:dev -t "$(worker_image)" .
		docker build -f Dockerfile.dev --target fakegh -t factory-fakegh:dev .
	fi
}

load_images() {
	local images=(factory:dev "$(worker_image)")
	[[ $mode == real ]] || images+=(factory-fakegh:dev)
	kind load docker-image --name "$cluster" "${images[@]}"
}

# secret NAMESPACE NAME ARGS... creates or updates a Secret.
secret() {
	k -n "$1" create secret generic "$2" "${@:3}" --dry-run=client -o yaml | k apply -f - >/dev/null
}

# generated FILE prints the value in FILE, generating it on first use.
generated() {
	[[ -s $1 ]] || openssl rand -hex 24 >"$1"
	cat "$1"
}

secrets() {
	local token pg key
	token=$(generated "$state/api-token")
	pg=$(generated "$state/postgres-password")
	secret factory factory-api-token --from-literal=token="$token"
	secret factory factory-postgres --from-literal=password="$pg"
	secret factory factory-database \
		--from-literal=url="postgres://factory:$pg@factory-postgres.factory.svc.cluster.local:5432/factory?sslmode=disable"
	key=$app_key
	[[ $mode != real ]] || key=$GITHUB_APP_KEY_FILE
	secret factory factory-github-app --from-file=private-key.pem="$key"
	# The Job always references the model key; fake mode has none to give.
	secret factory-workers factory-model-api-key --from-file=api-key=<(printf %s "${ANTHROPIC_API_KEY:-fake-mode-has-no-model-key}")
}

install() {
	local image args
	image=$(worker_image)
	args=(upgrade --install factory deploy/chart --kube-context "$ctx" -n factory -f deploy/chart/values-dev.yaml
		--set "workers.image.repository=${image%:*}" --set "workers.image.tag=${image##*:}" --wait --timeout 5m)
	[[ $mode != real ]] || args+=(--set-string "github.appId=$GITHUB_APP_ID" --set github.apiUrl=)
	helm "${args[@]}"
}

restart_server() {
	k -n factory rollout restart deployment/factory
	k -n factory rollout status deployment/factory --timeout 5m
}

up() {
	mkdir -p "$state"
	stop_forwards
	doctor || {
		echo "make dev/up stopped before changing anything."
		exit 1
	}
	if ! kind get clusters 2>/dev/null | grep -qx "$cluster"; then
		kind create cluster --config dev/kind.yaml --wait 2m
	fi
	# The control plane also runs the server, Postgres and fakegh; the worker node is for Jobs only.
	k taint nodes "$cluster-control-plane" node-role.kubernetes.io/control-plane:NoSchedule- >/dev/null 2>&1 || true
	build_images
	load_images
	k apply -f dev/cluster.yaml
	secrets
	if [[ $mode == real ]]; then
		k delete -f dev/fakegh.yaml --ignore-not-found
	else
		k apply -f dev/fakegh.yaml
		k -n factory rollout status deployment/fakegh --timeout 2m
	fi
	local installed=false
	helm status factory --kube-context "$ctx" -n factory >/dev/null 2>&1 && installed=true
	install
	# A second run loaded new images under the same tags; only a new pod runs them.
	[[ $installed == false ]] || restart_server
	forward factory factory "$dev_port" 80
	[[ $mode == real ]] || forward fakegh fakegh "$fakegh_port" 8080
	local repo='dev/hello'
	[[ $mode != real ]] || repo='<owner>/<your test repository>'
	cat <<EOF

The factory is up in kind cluster $cluster (MODE=$mode).
  API and web UI: http://127.0.0.1:$dev_port
  API token:      $(cat "$state/api-token")   (in $state/api-token)
$([[ $mode == real ]] || echo "  fakegh:         http://127.0.0.1:$fakegh_port, repository dev/hello; the same token reads it")

Enqueue an item:
  export FACTORY_API_TOKEN=\$(cat $state/api-token)
  curl -sS -X POST http://127.0.0.1:$dev_port/api/v1/work -H "Authorization: Bearer \$FACTORY_API_TOKEN" \\
    -H 'Content-Type: application/json' -d '{"source": "dev", "external_id": "hello-1", "title": "add hello.txt", "repos": ["$repo"]}'
Then: make dev/logs to follow it, make dev/reload after a change, make dev/down to delete everything.
EOF
}

down() {
	stop_forwards
	if kind get clusters 2>/dev/null | grep -qx "$cluster"; then
		kind delete cluster --name "$cluster"
	else
		echo "There is no kind cluster $cluster."
	fi
	rm -rf "$state"
}

reload() {
	need_cluster
	stop_forwards
	build_images
	load_images
	restart_server
	forward factory factory "$dev_port" 80
	[[ $mode == real ]] || forward fakegh fakegh "$fakegh_port" 8080
	echo "Reloaded. The server and new worker Jobs run the images just built."
}

logs() {
	need_cluster
	trap 'kill $(jobs -p) 2>/dev/null' EXIT
	k -n factory logs -f deployment/factory --prefix &
	local job
	job=$(k -n factory-workers get jobs --sort-by=.metadata.creationTimestamp -o name | tail -1)
	if [[ -n $job ]]; then
		k -n factory-workers logs -f "$job" --all-containers --prefix &
	else
		echo "No worker Job yet; following the server only. Run make dev/logs again once an item is being worked."
	fi
	wait
}

case ${1:-} in
doctor | up | down | reload | logs) "$1" ;;
-h | --help | help | "")
	usage
	[[ -n ${1:-} ]] || exit 2
	;;
*)
	echo "dev/kind.sh: unknown command $1"
	usage
	exit 2
	;;
esac
