# FeOS sandboxes on Kubernetes

`kubernetes/` is FeOS's second control plane beside FeRun: Kubernetes
controllers that run FeOS's pods as agent sandboxes of a Kubernetes
cluster. A sandbox is an object of its namespace, made under the cluster's
RBAC and used at the control plane's sandbox API with FeOS's tools, over
REST and MCP. It pauses, hibernates into an object store and comes back on
a call, reaches what it declares and nothing of the cluster's network, and
never sees its credentials. The workers run FeOS's own `feos-node`, unchanged;
the control plane's state is the cluster's objects. Why and how:
[ADR 0070](../docs/adr/0070-sandboxes-on-kubernetes-without-ferun.md), and
for a sandbox's identity in a service mesh
[ADR 0071](../docs/adr/0071-a-sandbox-has-an-identity-and-a-mesh-admits-it.md);
the architecture pages are [docs/architecture/](docs/architecture/index.html)
(served by feos-admin at `/docs/`), with the
[API reference](docs/architecture/api.html): the kinds field by field, the
sandbox API's routes and tools, MCP, errors; the sandbox API's contract is
[sandbox-api.openapi.json](docs/architecture/sandbox-api.openapi.json), OpenAPI
3.1 made from its code (`make -C kubernetes openapi`); where a sandbox's output goes is
[Records and logs](docs/architecture/records.html#output), how a mesh admits
sandboxes [Network and mesh](docs/architecture/network.html#istio).
FeChat (`fechat/`) talks to FeRun only, as yet
([BACKLOG](../docs/adr/BACKLOG.md#adr-0070)).

The API group is `sandbox.feos.neonephos.org`, version `v1alpha1`:

| Kind | Scope | What |
|---|---|---|
| `Sandbox` | namespace | one microVM with one container, and its state |
| `HTTPCredential` | namespace | an API paired with the Secret that admits to it |
| `SandboxNode` | cluster | a worker's record, the control plane's own |
| `ImageBake` | cluster | an image's bake in the object store, the control plane's own |

## Layout

The Go module `github.com/gardenlinux/feos/kubernetes` replaces
`github.com/gardenlinux/feos/go` by `../go`: it builds against the node of
the same commit, and reaches FeRun only through its published packages,
`go/nodelink`, `go/pki`, `go/podid`, `go/baseline` and `go/gen`.

```
api/v1alpha1/                the API types; CRDs and deepcopy are generated from them
cmd/
  feos-controller-manager/   the controllers, the sandbox API (REST, MCP), the nodes' port, the entrance
  feos-admin/                the admin UI's backend; serves admin/ and, at /docs/, docs/architecture/
  kubectl-sandbox/           the kubectl plugin: exec, mcp and port-forward at the sandbox API
  mesh-demo/                 a service of a mesh that calls sandboxes and is called by them
  mesh-probe/                a test tool for a mesh's handshakes
internal/                    their packages: sandbox, sandboxapi, fleet, nodes, ca, peers, sweep, ...
admin/                       the admin UI (React, Vite), built into internal/admin/ui/dist
deploy/crds/                 the CRDs
deploy/feos-system/          the base: controller, roles, admission policies, feos-node
docs/architecture/           the architecture pages, the API reference and the API explorer (sandbox-api/)
hack/                        call.sh (one call at the sandbox API), e2e.sh (a check on a cluster),
                             startupbench/ (times sandbox starts step by step),
                             openapi/ (writes the sandbox API's OpenAPI document),
                             apidocs/ (writes api.html's field tables from the CRDs)
```

## Build and test

You need the Go of `go.mod`'s `toolchain` line, and Node.js and npm for
the admin UI; `make` installs controller-gen and ko into `bin/`.

    make -C kubernetes build        # go build of every package
    make -C kubernetes lint         # gofmt check, go vet
    make -C kubernetes test         # go test -race ./...
    make -C kubernetes ui           # the admin UI into internal/admin/ui/dist (npm ci, build)
    make -C kubernetes ui-test      # the admin UI's tests (vitest)
    make -C kubernetes crds         # deploy/crds and deepcopy from api/v1alpha1 (controller-gen)
    make -C kubernetes apidocs      # api.html's field tables from deploy/crds
    make -C kubernetes openapi      # docs/architecture/sandbox-api.openapi.json from the sandbox API's routes
    make -C kubernetes images       # the UI, then the images with ko, not pushed
    make -C kubernetes push-images  # pushed to ghcr.io/gardenlinux/feos, tagged with the
                                    # commit's sha7; from a clean tree only

CI pushes the images of every commit on master that changes `kubernetes/`,
`go/` or `proto/`, once its tests pass.

From the top, `make kubernetes-lint kubernetes-test`; CI runs
`.github/workflows/kubernetes.yaml`. The tests need no cluster: they use
the fake clients of client-go and controller-runtime. Without `make ui`,
`feos-admin` builds and answers that the UI is not built. A change of the
node's protocol or of a published package is tested against both control
planes: `make go-lint go-test kubernetes-lint kubernetes-test`.

## Images

`ghcr.io/gardenlinux/feos/feos-controller-manager`, `…/feos-admin` and
`…/mesh-demo`, static (`CGO_ENABLED=0`), tagged with the FeOS commit's
sha7 as `ghcr.io/gardenlinux/feos/feos-node` is. `feos-admin` runs on a
person's machine or in the cluster; a person signs in with a context of a
kubeconfig and sees what RBAC gives them. `kubectl-sandbox` is no image:
`go install ./cmd/kubectl-sandbox`, in `kubernetes/`, puts it where
kubectl finds it (`kubectl sandbox exec <sandbox> -- <command>`).

## Install

The cluster must be Kubernetes 1.31 or later, whose CRD validation rules
have CEL's CIDR library, and serve `ValidatingAdmissionPolicy` in
`admissionregistration.k8s.io/v1`.

    kubectl apply -k kubernetes/deploy/crds
    kubectl apply -k <an overlay of kubernetes/deploy/feos-system>

The base names no installation and no image tag. An installation's
overlay sets, by kustomize patches:

- **The version**: one tag, the FeOS commit, for `feos-node` and
  `feos-controller-manager` (the kustomization's `images` field), and the
  pull Secret `ghcr-pull` in `feos-system`, which the base names.
- **The pool**: workers labelled `sandbox.feos.neonephos.org/pool=default`
  and tainted, so that nothing else runs there; `feos-node` tolerates
  every taint. Another label goes into the controller's `--pool-selector`
  and the DaemonSet's `nodeSelector` together.
- **The cluster's ranges**: its pod, service and node ranges as
  `DENY_PREFIXES` in the ConfigMap `feos-node`. The base denies the
  private ranges, and the Sandbox CRD refuses egress blocks in them.
  `feosd` runs on the host's network and reaches the control plane at the
  Service `feos-nodes` by the cluster's DNS (`CONTROL_PLANE`); a cluster
  whose domain is not `cluster.local` changes that name.
- **The object store** sandboxes hibernate into: `S3_BUCKET`,
  `AWS_REGION` and, for a store other than AWS's, `AWS_ENDPOINT_URL` in the
  ConfigMap `feos-node`, with credentials from a role the platform gives
  the service account `feos-node`, or `AWS_ACCESS_KEY_ID` and
  `AWS_SECRET_ACCESS_KEY`. An empty bucket: no tiering.
- **The workers' size**: `feosd`'s requests, which the scheduler keeps
  free for sandboxes, and `DISKD_ARGS`, with the chunk cache's
  `--budget-bytes` for the workers' local disks. The control plane books
  sandboxes' memory against a share of what each node reports.
- **Served ports**: `--port-domain`, with `--port-scheme=http` where they
  are served inside the cluster as plain HTTP, and a route of the
  cluster's gateway to the Service `feos-served`.
- **A mesh** (ADR 0071): `--identity-key-type=p256`, `--peer-roots`
  (`<namespace>/<configmap>/<key>`) and `--entrance-domain`; the entrance
  is the Service `feos-entrance`.
- **A sink** for the sandboxes' own output (ADR 0072): a program of the
  installation's that serves the node's sink ingest and hands the lines
  to the cluster's logging, `--sink-endpoint=<host>:<port>` where the
  nodes reach it, and `--sink-service-account=<namespace>/<name>`, the
  service account whose pods get its certificate at the sandbox API
  (`docs/architecture/sink.md`, "On Kubernetes" at the top of the
  repository).

The other flags, the trust domain, the idle times of sandboxes that state
none and the sweep among them, have defaults; `--help` lists them.

In a namespace for sandboxes, its owner binds the ClusterRoles of
`deploy/feos-system/roles.yaml` (`sandbox-editor` makes sandboxes,
`sandbox-user` works in them, `sandbox-credential-admin` writes HTTP
credentials) and gives the control plane leave to read its Secrets:

    kubectl -n <namespace> create rolebinding feos-sandboxes-secrets \
      --clusterrole=feos-sandboxes-secret-reader \
      --serviceaccount=feos-system:feos-controller-manager

`hack/e2e.sh [namespace]` then checks a sandbox end to end, and
`hack/startupbench/run.sh <out-dir> [ready|eager] [runs]` times how long
sandboxes take to start, step by step (mean, median, sd, p99); its
`compare.py` sets two such series side by side.

## Workers

- x86_64 with KVM: bare metal, or nested virtualization; TUN and
  nftables, for the sandboxes' network.
- The ublk driver, `ublk_drv`, for the disk daemon's userspace block
  devices. `feos-node`'s init container `prepare` loads it from the host's
  `/lib/modules`; where it cannot, the installation loads it first, by an
  init container of its own.
- A local disk for `/var/lib/feos`, the chunk cache and the node's state.
- One machine type and one operating system image per pool, so that a
  sandbox comes back with its memory on any of its workers; two workers
  at least.
- `feos-node` runs privileged on the host's network: `feos-system` must
  admit privileged pods.
