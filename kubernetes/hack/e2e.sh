#!/bin/bash
# An end-to-end check on a cluster with the integration: a namespace with
# an agent's service account, a sandbox made with its full spec, calls at
# the sandbox API over REST and MCP, and the sandbox paused, hibernated and
# restored. Needs kubectl (KUBECONFIG), curl and python3.
#
#   hack/e2e.sh [namespace]
set -euo pipefail
ns=${1:-e2e}
k() { kubectl "$@"; }
say() { printf '\n== %s\n' "$*"; }

say "namespace $ns, service account agent, roles"
k create namespace "$ns" --dry-run=client -o yaml | k apply -f - >/dev/null
k -n "$ns" create serviceaccount agent --dry-run=client -o yaml | k apply -f - >/dev/null
for role in sandbox-editor sandbox-user; do
  k -n "$ns" create rolebinding "agent-$role" --clusterrole="$role" --serviceaccount="$ns:agent" \
    --dry-run=client -o yaml | k apply -f - >/dev/null
done
name=$(k -n "$ns" create -o jsonpath='{.metadata.name}' -f - <<YAML
apiVersion: sandbox.feos.neonephos.org/v1alpha1
kind: Sandbox
metadata: {generateName: review-, namespace: $ns}
spec:
  image: python:3.13-slim
  resources: {cpu: 2, memory: 2Gi}
  workdir: /workspace
  idle: {pauseAfter: 1m, hibernateAfter: 2m, expireAfter: 24h}
YAML
)
say "sandbox $name"

token=$(k -n "$ns" create token agent --audience sandbox.feos.neonephos.org --duration 2h)
# A directory of its own: runs side by side do not share files.
tmp=$(mktemp -d)
k -n feos-system get configmap feos-sandboxes-ca -o jsonpath='{.data.ca\.crt}' > "$tmp/ca.crt"
port=$((20000 + RANDOM % 10000))
# kubectl itself, not the function k: $! must be the port forward, or the
# trap kills a subshell and leaves kubectl running.
kubectl -n feos-system port-forward svc/feos-sandbox-api $port:443 >"$tmp/port-forward.log" 2>&1 &
pf=$!
# On a failure the port forward's log says whether it was the cause.
trap 'rc=$?; kill $pf 2>/dev/null; [ $rc -eq 0 ] || sed "s/^/port-forward: /" "$tmp/port-forward.log" >&2; rm -rf "$tmp"' EXIT
sleep 3
sbx="https://feos-sandbox-api.feos-system.svc:$port/v1/namespaces/$ns/sandboxes/$name"
c() { curl -sS --resolve feos-sandbox-api.feos-system.svc:$port:127.0.0.1 --cacert "$tmp/ca.crt" \
  -H "Authorization: Bearer $token" "$@"; echo; }

say "first call, at once: it waits for the sandbox"
time c -X POST "$sbx/exec" -d '{"command":"python -V; uname -r; pwd; cat /proc/cpuinfo | grep -m1 \"model name\""}'
k -n "$ns" get sandboxes.sandbox.feos.neonephos.org "$name" -o wide

say "files"
c -X PUT "$sbx/files/workspace/hello.py" --data-binary 'print("hello from the sandbox")'
c "$sbx/files/workspace/hello.py"
c -X POST "$sbx/exec" -d '{"command":"python hello.py"}'

say "MCP: initialize, tools/list, tools/call"
m() { c -X POST "$sbx/mcp" -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' -d "$1"; }
m '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"e2e","version":"0"}}}' | head -c 400; echo
m '{"jsonrpc":"2.0","id":2,"method":"tools/list"}' | python3 -c 'import sys,json
for l in sys.stdin:
  if l.startswith("data:"): print([t["name"] for t in json.loads(l[5:])["result"]["tools"]])'
m '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read","arguments":{"path":"hello.py"}}}' | grep '^data:' | head -c 400; echo

say "a caller without the right"
other=$(k -n "$ns" create serviceaccount stranger --dry-run=client -o yaml | k apply -f - >/dev/null; k -n "$ns" create token stranger --audience sandbox.feos.neonephos.org)
curl -sS -o /dev/null -w '%{http_code}\n' --resolve feos-sandbox-api.feos-system.svc:$port:127.0.0.1 --cacert "$tmp/ca.crt" \
  -H "Authorization: Bearer $other" -X POST "$sbx/exec" -d '{"command":"id"}'

say "idle: paused after 1m, hibernated after 2m"
for i in $(seq 1 30); do
  p=$(k -n "$ns" get sandboxes.sandbox.feos.neonephos.org "$name" -o jsonpath='{.status.phase}'); echo "$(date +%T) $p"
  [ "$p" = Hibernated ] && break; sleep 10
done
say "a call restores it, with its processes and files"
time c -X POST "$sbx/exec" -d '{"command":"cat hello.py; echo; cat /proc/uptime"}'
k -n "$ns" get sandboxes.sandbox.feos.neonephos.org "$name" -o yaml | sed -n '/^status:/,$p'
