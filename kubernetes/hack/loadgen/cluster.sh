#!/bin/bash
# Runs loadgen against a real cluster with FeOS and one sandbox worker
# (the load test's Test 2, docs/misc/2026-12-12-one-node.md): loadgen in
# a runner pod off the worker, the probes through the sandbox API, the
# leader's metrics; then the controller's and feosd's logs of the run, the
# namespace's events and the worker's host samples, and the tables of
# analyze.py and node.py. Needs kubectl (KUBECONFIG), go and python3.
#
#   hack/loadgen/cluster.sh setup                    the namespace, the runner and the host sampler
#   hack/loadgen/cluster.sh run <out-dir> <label> [loadgen flags...]
#   hack/loadgen/cluster.sh down                     the namespace and its pods (no sandbox may be left)
#
# run writes <out-dir>/<label>/: loadgen's rows, progress.log, ctrl.log
# (both replicas), feosd.log, events.json, node.jsonl (the host's samples
# of the run's time), and summary.txt. The flags go to loadgen after
# -out, -series, -ns, -metrics and -door, which this sets; -image defaults
# to IMAGE.
#
# Environment: NS (load-node), FEOS_NS (feos-system), NODE (the worker,
# a Kubernetes node name; default the node of the first feos-node pod),
# RUNNER_NODE (where the runner runs; default a node without a feos-node
# pod), IMAGE (docker.io/library/python:3.13-slim), TAINT (a NoSchedule
# taint key=value the worker carries and the host sampler tolerates;
# default none).
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
ns=${NS:-load-node}
feos_ns=${FEOS_NS:-feos-system}
image=${IMAGE:-docker.io/library/python:3.13-slim}
cmd=${1:?usage: cluster.sh setup | run <out-dir> <label> [flags] | down}
shift

nodes() {
  kubectl -n "$feos_ns" get pods -o jsonpath='{range .items[*]}{.metadata.name} {.spec.nodeName}{"\n"}{end}' | awk '$1 ~ /^feos-node-/'
}
node=${NODE:-$(nodes | awk 'NR == 1 {print $2}')}
feosd=$(nodes | awk -v n="$node" '$2 == n {print $1; exit}')

setup() {
  [ -n "$feosd" ] || { echo "no feos-node pod on ${node:-any node}" >&2; exit 1; }
  local runner_node=${RUNNER_NODE:-$(kubectl get nodes -o name | sed 's|node/||' | grep -vxF -f <(nodes | awk '{print $2}') | head -1)}
  local tol=
  if [ -n "${TAINT:-}" ]; then
    tol="tolerations: [{key: ${TAINT%%=*}, operator: Equal, value: \"${TAINT#*=}\", effect: NoSchedule}]"
  fi
  kubectl apply -f - <<YAML
apiVersion: v1
kind: Namespace
metadata: {name: $ns}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: runner, namespace: $ns}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: runner-edit, namespace: $ns}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: sandbox-editor}
subjects: [{kind: ServiceAccount, name: runner, namespace: $ns}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: runner-use, namespace: $ns}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: sandbox-user}
subjects: [{kind: ServiceAccount, name: runner, namespace: $ns}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: runner-delete, namespace: $ns}
rules:
- apiGroups: [sandbox.feos.neonephos.org]
  resources: [sandboxes]
  verbs: [delete, list, watch, get, create]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: runner-delete, namespace: $ns}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: runner-delete}
subjects: [{kind: ServiceAccount, name: runner, namespace: $ns}]
---
apiVersion: v1
kind: Pod
metadata:
  name: runner
  namespace: $ns
  annotations: {sidecar.istio.io/inject: "false"}
spec:
  serviceAccountName: runner
  nodeSelector: {kubernetes.io/hostname: $runner_node}
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  containers:
  - name: r
    image: public.ecr.aws/docker/library/alpine:3.22
    command: [sleep, infinity]
    resources:
      requests: {cpu: 500m, memory: 256Mi}
      limits: {memory: 2Gi}
    volumeMounts:
    - {name: door-token, mountPath: /var/run/secrets/door}
    - {name: door-ca, mountPath: /etc/door-ca}
  volumes:
  - name: door-token
    projected:
      sources:
      - serviceAccountToken: {audience: sandbox.feos.neonephos.org, expirationSeconds: 21600, path: token}
  - name: door-ca
    configMap: {name: feos-sandboxes-ca}
---
apiVersion: v1
kind: Pod
metadata:
  name: nodestat
  namespace: $ns
  annotations: {sidecar.istio.io/inject: "false"}
spec:
  nodeSelector: {kubernetes.io/hostname: $node}
  $tol
  hostPID: true
  hostNetwork: true
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  containers:
  - name: s
    image: public.ecr.aws/docker/library/alpine:3.22
    command: [sleep, infinity]
    securityContext: {privileged: true}
    resources:
      requests: {cpu: 100m, memory: 64Mi}
      limits: {memory: 512Mi}
YAML
  kubectl -n "$ns" wait pod/runner pod/nodestat --for=condition=Ready --timeout=180s
  local bin
  bin=$(mktemp -d)
  (cd "$here/../.." && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$bin/loadgen" ./cmd/loadgen)
  kubectl -n "$ns" cp "$bin/loadgen" runner:/loadgen -c r
  kubectl -n "$ns" cp "$bin/loadgen" nodestat:/loadgen -c s
  rm -rf "$bin"
  # The host's samples, one a second for as long as the sampler lives.
  # The pattern anchored: unanchored it finds this very sh, whose command
  # line holds it. setsid: the sampler outlives the exec's session.
  kubectl -n "$ns" exec nodestat -c s -- sh -c 'pgrep -f "^/loadgen node" >/dev/null || nohup setsid /loadgen node -interval 1s >/tmp/node.jsonl 2>/tmp/node.err </dev/null &'
}

run() {
  local out=${1:?usage: cluster.sh run <out-dir> <label> [flags]} label=${2:?usage: cluster.sh run <out-dir> <label> [flags]}
  shift 2
  local d=$out/$label
  [ ! -e "$d" ] || { echo "$d exists" >&2; exit 1; }
  mkdir -p "$d"
  local leader
  leader=$(kubectl -n "$feos_ns" get pod -l sandbox.feos.neonephos.org/leader=true -o jsonpath='{.items[0].metadata.name} {.items[0].status.podIP}')
  echo "$leader" >"$d/leader"
  local since
  since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  echo "$since" >"$d/started"
  printf '%s\n' "$@" >"$d/args"
  local has_image=
  for a in "$@"; do [ "$a" = -image ] && has_image=1; done
  local img=()
  [ -n "$has_image" ] || img=(-image "$image")
  kubectl -n "$ns" exec runner -c r -- rm -rf "/out/$label"
  # The logs, followed from the start, so that a rotation of feosd's log
  # under load loses nothing.
  local followers=()
  kubectl -n "$feos_ns" logs -f "$feosd" -c feosd --since-time="$since" --timestamps >"$d/feosd.log" 2>/dev/null &
  followers+=($!)
  local i=0
  for p in $(kubectl -n "$feos_ns" get pods -o name | grep controller-manager); do
    kubectl -n "$feos_ns" logs -f "$p" --since-time="$since" >"$d/ctrl.$i.log" 2>/dev/null &
    followers+=($!)
    i=$((i + 1))
  done
  kubectl -n "$ns" exec runner -c r -- /loadgen -out "/out/$label" -series "$label" -ns "$ns" -prefix "$(echo "$label" | tr 'A-Z.' 'a-z-' | cut -c1-12)" \
    -metrics "http://${leader#* }:8080/metrics" -door "https://feos-sandbox-api.$feos_ns.svc" "${img[@]}" "$@" 2> >(tee "$d/progress.log" >&2)
  for f in sandboxes.csv metrics.jsonl meta.json; do
    kubectl -n "$ns" cp "runner:/out/$label/$f" "$d/$f" -c r >/dev/null
  done
  sleep 5
  kill "${followers[@]}" 2>/dev/null || true
  wait "${followers[@]}" 2>/dev/null || true
  cat "$d"/ctrl.*.log >"$d/ctrl.log" && rm -f "$d"/ctrl.*.log
  ln -sf ctrl.log "$d/controller.log"
  kubectl -n "$ns" get events -o json >"$d/events.json"
  local t0 t1
  t0=$(date -d "$since" +%s)000000000
  t1=$(date +%s)000000000
  kubectl -n "$ns" exec nodestat -c s -- cat /tmp/node.jsonl |
    python3 -c "import sys, json
for l in sys.stdin:
    try:
        t = json.loads(l)['t']
    except Exception:
        continue
    if $t0 <= t <= $t1:
        sys.stdout.write(l)" >"$d/node.jsonl"
  { python3 "$here/analyze.py" "$d"; python3 "$here/node.py" "$d"; } | tee "$d/summary.txt"
}

case $cmd in
setup) setup ;;
run) run "$@" ;;
down) kubectl delete namespace "$ns" --wait=true ;;
*) echo "cluster.sh setup | run <out-dir> <label> [flags] | down" >&2; exit 2 ;;
esac
