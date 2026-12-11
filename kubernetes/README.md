# FeOS sandboxes on Kubernetes

`kubernetes/` is FeOS's control plane for Kubernetes: `feos-controller-manager`
runs FeOS's microVMs as agent sandboxes of a cluster. A sandbox is a
Kubernetes object, made under the cluster's RBAC and used at the sandbox
API over REST and MCP. It pauses, hibernates into an object store and
comes back on a call, reaches what it declares and nothing of the
cluster's network, and never sees its credentials. The workers run FeOS's
own `feos-node`, unchanged; the control plane's state is the cluster's
objects.

## Documentation

The pages in [docs/architecture/](docs/architecture/index.html), which
`feos-admin` serves at `/docs/`:

| Page | For |
|---|---|
| [Start](docs/architecture/index.html) | what it is, a quickstart, the two APIs |
| [Using sandboxes](docs/architecture/guide.html) | integrating: roles, creating, calling over REST and MCP, idle times, errors |
| [Network and credentials](docs/architecture/network.html) | egress, HTTP credentials, ports |
| [Service mesh](docs/architecture/mesh.html) | a sandbox's identity, Istio |
| [Kubernetes API](docs/architecture/api.html) | the kinds field by field, admission, roles |
| [OpenAPI](docs/architecture/sandbox-api/index.html) | the sandbox API's REST routes, from [sandbox-api.openapi.json](docs/architecture/sandbox-api.openapi.json), OpenAPI 3.1 made from its code |
| [MCP](docs/architecture/mcp.html) | a sandbox as an MCP server |
| [Architecture](docs/architecture/architecture.html) | how it works inside |
| [Operations](docs/architecture/operations.html) | requirements, install, settings, observing, upgrades, drains, troubleshooting |

Why it is built this way:
[ADR 0070](../docs/adr/0070-sandboxes-on-kubernetes-without-ferun.md),
[ADR 0071](../docs/adr/0071-a-sandbox-has-an-identity-and-a-mesh-admits-it.md)
(identity and mesh) and
[ADR 0072](../docs/adr/0072-a-sandboxs-output-goes-to-a-sink-the-installation-runs.md)
(a sandbox's output). FeChat (`fechat/`) talks to FeRun only, as yet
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
docs/architecture/           the documentation pages, with the sandbox API's OpenAPI page (sandbox-api/)
hack/                        call.sh (one call at the sandbox API), e2e.sh (a check on a cluster),
                             startupbench/ (times sandbox starts step by step),
                             loadgen/ (the controller under load: a bench of local processes,
                             series of cmd/loadgen, their tables),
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

    kubectl apply -k kubernetes/deploy/crds
    kubectl apply -k <an overlay of kubernetes/deploy/feos-system>

The base names no installation and no image tag; an overlay sets the
version, the pool, the cluster's ranges, the object store and what else
the installation has. What a cluster and its workers must give, every
setting, and what to check afterwards:
[Operations](docs/architecture/operations.html). `hack/e2e.sh [namespace]`
checks an installation end to end, and
`hack/startupbench/run.sh <out-dir> [ready|eager] [runs]` times how long
sandboxes take to start, step by step; its `compare.py` sets two such
series side by side.
