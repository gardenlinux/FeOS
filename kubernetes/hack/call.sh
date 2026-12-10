#!/bin/bash
# Calls a sandbox at the sandbox API through a port-forward, as a service
# account of its namespace:
#
#   hack/call.sh <namespace> <sandbox> <service account> <path> [curl args...]
#   hack/call.sh e2e demo agent exec -d '{"command":"id"}'
set -euo pipefail
ns=$1 name=$2 sa=$3 path=$4; shift 4
port=$((20000 + RANDOM % 10000))
kubectl -n feos-system get configmap feos-sandboxes-ca -o jsonpath='{.data.ca\.crt}' > /tmp/call-ca.crt
token=$(kubectl -n "$ns" create token "$sa" --audience sandbox.feos.neonephos.org --duration 1h)
kubectl -n feos-system port-forward svc/feos-sandbox-api "$port:443" >/dev/null 2>&1 &
pf=$!; trap 'kill $pf 2>/dev/null' EXIT
for _ in $(seq 1 50); do (echo > /dev/tcp/127.0.0.1/$port) 2>/dev/null && break; sleep 0.1; done
curl -sS --resolve "feos-sandbox-api.feos-system.svc:$port:127.0.0.1" --cacert /tmp/call-ca.crt \
  -H "Authorization: Bearer $token" "https://feos-sandbox-api.feos-system.svc:$port/v1/namespaces/$ns/sandboxes/$name/$path" "$@"
echo
