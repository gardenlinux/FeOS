#!/bin/bash
# The load test's bench on one machine, without a cluster or docker: a
# real kube-apiserver and etcd (envtest's binaries) and a registry in
# memory (bench/), feos-controller-manager as a local process with
# --join=token, and NODES fake nodes (go/cmd/ferun-testnode), one process
# each, joined with the tokens of the controller's Secret.
#
#   hack/loadgen/bench.sh build    the programs of this worktree into $LOADTEST_DIR/bin
#   hack/loadgen/bench.sh up       the API server, etcd and the registry, the CRDs, the
#                                  namespaces, the controller's Pod and the Node objects;
#                                  a bench that runs is kept
#   hack/loadgen/bench.sh start    the controller and the fake nodes on an empty namespace:
#                                  stops them, removes every sandbox, starts them, waits
#                                  until every node is connected
#   hack/loadgen/bench.sh stop     the controller and the fake nodes
#   hack/loadgen/bench.sh down     all of it
#   hack/loadgen/bench.sh status
#
# Environment: LOADTEST_DIR (default /tmp/feos-loadtest: programs, etcd's
# data, logs; put it on tmpfs), KUBEBUILDER_ASSETS (envtest's etcd,
# kube-apiserver and kubectl; default: fetched by setup-envtest, k8s
# 1.33.0), NODES (10), NODE_MEMORY (2000GiB: 600 sandboxes of 2 GiB at the
# controller's 60 %), PENDING_DELAY (393ms), DELETE_DELAY (10s, a delete
# of a running pod), CREATE_DELAY (0: how long a CreatePod takes, as on a
# loaded node), FAIL_BRINGUPS (0: the share of bring-ups that fail), CTRL_ARGS (more flags of the controller), PORT_BASE
# (21000: API server +443, etcd +379/+380, registry +500, the
# controller's nodes' port +743, metrics +80, health +81, sandbox API
# +843, served ports +90, entrance +844). Go builds use GOCACHE as set.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
dir=${LOADTEST_DIR:-/tmp/feos-loadtest}
bin=$dir/bin
bench=$dir/bench
rundir=$dir/run
nodes=${NODES:-10}
base=${PORT_BASE:-21000}
api_port=$((base + 443)) etcd_port=$((base + 379)) reg_port=$((base + 500))
node_port=$((base + 743)) metrics_port=$((base + 80)) health_port=$((base + 81))
export KUBECONFIG=$bench/kubeconfig
mkdir -p "$bin" "$rundir"

assets() {
  if [ -z "${KUBEBUILDER_ASSETS:-}" ]; then
    KUBEBUILDER_ASSETS=$(cd "$root/kubernetes" && go run sigs.k8s.io/controller-runtime/tools/setup-envtest@v0.25.3 \
      use -p path --bin-dir "$dir/envtest" 1.33.0)
  fi
  export KUBEBUILDER_ASSETS
}

kc() { "$KUBEBUILDER_ASSETS/kubectl" "$@"; }

alive() { [ -f "$rundir/$1.pid" ] && kill -0 "$(cat "$rundir/$1.pid")" 2>/dev/null; }

# halt stops a process of the bench: SIGTERM, SIGKILL after 30 s.
halt() {
  local name=$1 pid
  alive "$name" || { rm -f "$rundir/$name.pid"; return 0; }
  pid=$(cat "$rundir/$name.pid")
  kill -TERM "$pid" 2>/dev/null || true
  for _ in $(seq 1 60); do kill -0 "$pid" 2>/dev/null || break; sleep 0.5; done
  kill -KILL "$pid" 2>/dev/null || true
  rm -f "$rundir/$name.pid"
}

# launch starts a process of the bench in a session of its own, so that
# it outlives this script.
launch() {
  local name=$1 log=$2
  shift 2
  setsid nohup "$@" >"$log" 2>&1 </dev/null &
  echo $! >"$rundir/$name.pid"
}

build() {
  (cd "$root/kubernetes" && CGO_ENABLED=0 go build -o "$bin/" ./cmd/feos-controller-manager ./cmd/loadgen ./hack/loadgen/bench)
  (cd "$root/go" && CGO_ENABLED=0 go build -o "$bin/" ./cmd/ferun-testnode)
}

node_name() { printf 'bench-node-%02d\n' "$1"; }

up() {
  assets
  if alive bench && [ -f "$bench/ready" ]; then
    echo "bench: running (API server 127.0.0.1:$api_port)"
  else
    halt bench
    rm -rf "$bench" "$dir/nodes"
    mkdir -p "$bench"
    launch bench "$bench/bench.out" "$bin/bench" -dir "$bench" -assets "$KUBEBUILDER_ASSETS" \
      -apiserver-port "$api_port" -etcd-port "$etcd_port" -registry "127.0.0.1:$reg_port"
    for _ in $(seq 1 120); do [ -f "$bench/ready" ] && break; alive bench || break; sleep 0.5; done
    [ -f "$bench/ready" ] || { cat "$bench/bench.out" >&2; echo "bench: did not come up" >&2; exit 1; }
    cat "$bench/bench.out"
  fi
  kc apply -k "$root/kubernetes/deploy/crds" >/dev/null
  kc wait --for=condition=Established crd --all --timeout=60s >/dev/null
  # The controller expects to be a pod: it marks its Pod when it leads,
  # and lists the replicas' Pods for the addresses it gives the nodes.
  # Nothing runs it; its address is set by hand.
  kc apply -f - >/dev/null <<YAML
apiVersion: v1
kind: Namespace
metadata: {name: feos-system}
---
apiVersion: v1
kind: Namespace
metadata: {name: loadtest}
---
apiVersion: v1
kind: Pod
metadata:
  name: feos-controller-manager-bench
  namespace: feos-system
  labels: {app: feos-controller-manager}
spec:
  nodeName: bench-control
  containers: [{name: manager, image: none}]
YAML
  kc -n feos-system patch pod feos-controller-manager-bench --subresource=status --type=merge \
    -p '{"status":{"phase":"Running","podIP":"127.0.0.1","podIPs":[{"ip":"127.0.0.1"}],"conditions":[{"type":"Ready","status":"True"}]}}' >/dev/null
  for i in $(seq 0 $((nodes - 1))); do
    printf 'apiVersion: v1\nkind: Node\nmetadata:\n  name: %s\n  labels: {sandbox.feos.neonephos.org/pool: default}\n---\n' "$(node_name "$i")"
  done | kc apply -f - >/dev/null
  echo "bench: $nodes nodes, image $(cat "$bench/image")"
}

stop() {
  for i in $(seq 0 $((nodes - 1))); do halt "$(node_name "$i")" & done
  wait
  halt controller
}

start() {
  assets
  alive bench || { echo "bench: not up (bench.sh up)" >&2; exit 1; }
  stop
  "$bin/loadgen" clean -ns loadtest
  # The controller, as the base deploys it, with --join=token, its ports
  # on localhost and no idle time of its own: each sandbox states its own.
  launch controller "$rundir/controller.log" env POD_NAME=feos-controller-manager-bench POD_NAMESPACE=feos-system \
    POD_IP=127.0.0.1 "$bin/feos-controller-manager" --trust-domain=sandboxes.feos.internal \
    --pool-selector=sandbox.feos.neonephos.org/pool=default --join=token --sweep=off \
    --node-listen="127.0.0.1:$node_port" --metrics-listen="127.0.0.1:$metrics_port" \
    --health-listen="127.0.0.1:$health_port" --sandbox-api-listen="127.0.0.1:$((base + 843))" \
    --served-listen="127.0.0.1:$((base + 90))" --entrance-listen="127.0.0.1:$((base + 844))" \
    --cluster-domain=cluster.local --default-pause-after=0 --default-hibernate-after=0 ${CTRL_ARGS:-}
  local log=$rundir/controller.log
  for _ in $(seq 1 120); do grep -q '"msg":"leading' "$log" 2>/dev/null && break; alive controller || break; sleep 0.5; done
  grep -q '"msg":"leading' "$log" || { tail -20 "$log" >&2; echo "controller: does not lead" >&2; exit 1; }
  for i in $(seq 0 $((nodes - 1))); do
    local n state token
    n=$(node_name "$i")
    state=$dir/nodes/$n
    mkdir -p "$state"
    # A node keeps the identity of its join in its state directory, and
    # takes it again when given the token it joined with.
    if [ ! -s "$state/token" ]; then
      for _ in $(seq 1 60); do
        token=$(kc -n feos-system get secret feosd-join -o "jsonpath={.data.$n}" 2>/dev/null | base64 -d) || true
        [ -n "$token" ] && break
        sleep 1
      done
      [ -n "$token" ] || { echo "no join token for $n" >&2; exit 1; }
      echo "$token" >"$state/token"
    fi
    launch "$n" "$rundir/$n.log" "$bin/ferun-testnode" --name "$n" --join-token "$(cat "$state/token")" \
      --server-name feos-nodes.feos-system.svc --addr "127.0.0.1:$node_port" --trust-domain sandboxes.feos.internal \
      --state-dir "$state" --memory "${NODE_MEMORY:-2000GiB}" --pending-delay "${PENDING_DELAY:-393ms}" \
      --delete-running-delay "${DELETE_DELAY:-10s}" --create-delay "${CREATE_DELAY:-0}" --fail-bring-ups "${FAIL_BRINGUPS:-0}"
  done
  local connected=0
  for _ in $(seq 1 240); do
    connected=$(grep '"msg":"node connected","component":"nodelink"' "$log" | grep -o '"node":"[^"]*"' | sort -u | wc -l)
    [ "$connected" -ge "$nodes" ] && break
    sleep 0.5
  done
  [ "$connected" -ge "$nodes" ] || { echo "only $connected of $nodes nodes connected" >&2; exit 1; }
  # Placement needs each node's report of its memory.
  for _ in $(seq 1 60); do
    [ "$(kc get sandboxnodes -o jsonpath='{range .items[*]}{.status.memoryBytes}{"\n"}{end}' | grep -c '^[1-9]')" -ge "$nodes" ] && break
    sleep 1
  done
  echo "controller and $nodes nodes up"
}

status() {
  for p in bench controller $(for i in $(seq 0 $((nodes - 1))); do node_name "$i"; done); do
    if alive "$p"; then echo "$p: running, pid $(cat "$rundir/$p.pid")"; else echo "$p: stopped"; fi
  done
}

down() {
  stop
  halt bench
}

case ${1:-} in
build | up | start | stop | down | status) "$1" ;;
*) sed -n '2,30p' "$0" >&2; exit 2 ;;
esac
