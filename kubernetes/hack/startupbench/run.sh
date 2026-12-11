#!/bin/bash
# Times sandbox starts on a cluster with FeOS: one series of startupbench
# (cmd/startupbench) in a pod on a FeOS node, then the controller's and
# feosd's logs and the sandboxes' events of that time, and analyze.py's
# statistics of it all. Needs kubectl (KUBECONFIG), go and python3.
#
#   hack/startupbench/run.sh <out-dir> [ready|eager] [runs]
#
#   ready  the first exec goes out once the client sees Ready (default)
#   eager  it goes out right after the create, as an agent does
#   runs   measured sandboxes, one after another (default 30), plus one
#          warm-up that is not counted
#
# Environment: NODE (the node to measure on; default the first one with a
# feos-node pod), IMAGE (default docker.io/library/python:3.13-slim),
# NS (the sandboxes' namespace, default startup-bench), FEOS_NS (the
# installation's namespace, default feos-system).
#
# The namespace and its runner pod stay for the next series; remove them
# with: kubectl delete namespace startup-bench
set -euo pipefail
out=${1:?usage: run.sh <out-dir> [ready|eager] [runs]}
mode=${2:-ready}
runs=${3:-30}
ns=${NS:-startup-bench}
feos_ns=${FEOS_NS:-feos-system}
image=${IMAGE:-docker.io/library/python:3.13-slim}
here=$(cd "$(dirname "$0")" && pwd)
case $mode in ready | eager) ;; *) echo "mode is ready or eager, not $mode" >&2; exit 2 ;; esac

# feosd's pod on the node: its log has the node's side of each start.
nodes=$(kubectl -n "$feos_ns" get pods -o jsonpath='{range .items[*]}{.metadata.name} {.spec.nodeName}{"\n"}{end}' |
  awk '$1 ~ /^feos-node-/')
node=${NODE:-$(awk 'NR == 1 {print $2}' <<<"$nodes")}
feosd=$(awk -v n="$node" '$2 == n {print $1; exit}' <<<"$nodes")
[ -n "$node" ] && [ -n "$feosd" ] || { echo "no feos-node pod on ${node:-any node}" >&2; exit 1; }
echo "node $node, feosd $feosd, mode $mode, $runs runs, image $image"

# The runner: a pod on that node, so that its clock is feosd's, with a
# token for the door and the door's CA.
kubectl apply -f - >/dev/null <<YAML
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
  verbs: [delete]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: runner-delete, namespace: $ns}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: runner-delete}
subjects: [{kind: ServiceAccount, name: runner, namespace: $ns}]
YAML
if [ "$(kubectl -n "$ns" get pod runner -o jsonpath='{.spec.nodeName}' 2>/dev/null)" != "$node" ]; then
  kubectl -n "$ns" delete pod runner --ignore-not-found --wait=true >/dev/null
  kubectl apply -f - >/dev/null <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: runner
  namespace: $ns
  annotations: {sidecar.istio.io/inject: "false"}
spec:
  serviceAccountName: runner
  nodeSelector: {kubernetes.io/hostname: $node}
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  containers:
  - name: r
    image: public.ecr.aws/docker/library/alpine:3.22
    command: [sleep, infinity]
    resources:
      requests: {cpu: 500m, memory: 256Mi}
      limits: {memory: 1Gi}
    volumeMounts:
    - {name: door-token, mountPath: /var/run/secrets/door}
    - {name: door-ca, mountPath: /etc/door-ca}
  volumes:
  - name: door-token
    projected:
      sources:
      - serviceAccountToken: {audience: sandbox.feos.neonephos.org, expirationSeconds: 7200, path: token}
  - name: door-ca
    configMap: {name: feos-sandboxes-ca}
YAML
fi
kubectl -n "$ns" wait pod/runner --for=condition=Ready --timeout=180s >/dev/null

bin=$(mktemp -d)
trap 'rm -rf "$bin"' EXIT
(cd "$here/../.." && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$bin/startupbench" ./cmd/startupbench)
kubectl -n "$ns" cp "$bin/startupbench" runner:/startupbench -c r
kubectl -n "$ns" exec runner -c r -- chmod +x /startupbench

mkdir -p "$out"
since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
echo "$since" >"$out/started"
kubectl -n "$ns" exec runner -c r -- /startupbench -n "$runs" -warmup 1 -mode "$mode" -prefix "${mode:0:1}" \
  -ns "$ns" -image "$image" -door "https://feos-sandbox-api.$feos_ns.svc" >"$out/runs.jsonl" 2> >(tee "$out/progress.err" >&2)

# The last run's deletion and events settle; then the logs of that time.
sleep 20
: >"$out/ctrl.log"
for p in $(kubectl -n "$feos_ns" get pods -o name | grep controller-manager); do
  kubectl -n "$feos_ns" logs "$p" --since-time="$since" >>"$out/ctrl.log"
done
kubectl -n "$feos_ns" logs "$feosd" -c feosd --since-time="$since" --timestamps >"$out/feosd.log"
kubectl -n "$ns" get events -o json >"$out/events.json"

python3 "$here/analyze.py" "$out" "$out/summary.json" | tee "$out/summary.txt"
