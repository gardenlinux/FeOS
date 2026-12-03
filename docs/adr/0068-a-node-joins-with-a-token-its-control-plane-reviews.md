# ADR 0068: A node joins with a token its control plane issued, or with one the control plane reviews

**Status:** Accepted · **Date:** 2026-12-03

A node joins with a token. Until now the token was always one the
control plane had issued for that node, with the pin of the control
plane's root in it. `feosd` now takes a second kind: a bearer token of
somebody else's making, which the control plane has reviewed, such as
the service account token of the pod `feosd` runs in. The node is given
the control plane's root in a file, pins it, and sends the token as it
is. The join's request does not change, a refusal does not spend such a
token, and `feosd` still knows nothing of where the token comes from.

## Context

- A node joins once (ADR 0015): it reads a join token from a file,
  `feos-join-<secret>.<pin>`, dials the control plane, accepts a chain
  that holds the root with that pin, and sends the secret with a signing
  request. The token is the control plane's own, issued for one node's
  name and good for one join. A token that was refused is spent, and the
  node waits for another.
- On Kubernetes (ADR 0020) nobody hands a new worker a token, so a
  controller does: `feos-k8s` asks FeRun for a token per node and puts
  it into a Secret that the node's pod reads. It is a component with a
  credential of FeRun's and the right to write a Secret that every node
  mounts, there for the join alone.
- A control plane that runs in the cluster whose workers are its nodes
  has another way to know a node: the cluster. A pod's projected service
  account token, reviewed by the cluster for an audience of the control
  plane's, says which service account the pod runs as and which node it
  is bound to. Nothing has to be handed out; the kubelet writes the
  token and renews it.
- Such a token is not `feos-join-<secret>.<pin>`: `feosd` refuses it
  before it dials. It carries no pin, and it changes in its file every
  hour or so without having been used.

## Decision

- **`--join-root-file PATH`.** With it, the file of `--join-token-file`
  holds a bearer token that the control plane reviews, and `PATH` holds
  the control plane's root as PEM. The pin is the SHA-256 of that root's
  SubjectPublicKeyInfo, as a join token's pin is, and the join's
  handshake is the one of before: a chain that does not hold the root
  ends it, and the token is not sent.
- **The token goes out as it is**, trimmed, in the field of the join's
  request that carried the secret. The protocol does not change. What a
  control plane takes for a token is its own matter: `ferund` issues its
  tokens as before and reviews none.
- **Both files are read at every attempt.** The token is renewed under
  the node, and the root's file may arrive after the node started.
- **A refusal does not spend a reviewed token.** What the reviewer says
  of it may change, when the control plane learns of the node a moment
  after the node asked, so the node asks again with the same token,
  backing off as after any failed join. A node whose identity the
  control plane refuses sets it aside, as before, and joins again at
  once with the token it has. An issued token is spent by a refusal, as
  before.
- **`feosd` knows nothing of Kubernetes.** It reads two files. That the
  token is a service account's, for which audience, and that the review
  must name the node's own service account and the node the pod is
  bound to, is the control plane's to check.
- **The `feos-node` pod** takes both files from its environment:
  `JOIN_TOKEN_FILE`, in place of the per-node key of the join Secret,
  and `JOIN_ROOT_FILE`.

## Alternatives considered

- **The pod makes a join token of the two**: an init container that
  appends the root's pin to the service account token. `feosd` would
  stay as it was, but the token's form, a prefix and a secret of fixed
  length, would have to give way all the same, and the token would be
  read once where it is renewed hourly.
- **A field in the request that says what kind the token is.** The
  control plane can tell without one: its own tokens begin with
  `feos-join-`.
- **`feosd` asks the cluster for its token.** It would know Kubernetes,
  and hold a credential to ask with, which is the token it already has.
- **`feos-k8s` everywhere**, as FeRun does it: a controller with the
  right to write the Secret all nodes read, for a fact the cluster
  attests on its own.

## Consequences

- A control plane on the cluster of its nodes needs no component that
  hands out join tokens. A replaced worker joins when its pod starts,
  and a node that lost its key joins again the same way: the token says
  what it is now.
- Whoever can get a token of the nodes' service account, for the
  control plane's audience and bound to a pod on a node, joins as that
  node. The control plane that reviews must check all three, and the
  cluster must not let workloads run as that service account.
- The root's file is believed as the node's configuration is. In a
  cluster it is a ConfigMap, and whoever may change it there may point a
  new node at another control plane; a node that has joined keeps the
  bundle it joined with.
- FeRun on Kubernetes could join its nodes this way and do without the
  tokens of `feos-k8s`, which would then only drain (BACKLOG).

## History

- 2026-12-03: accepted with the code: `feosd --join-root-file`, the
  fleet client's two ways to read a token, the pod's `JOIN_TOKEN_FILE`
  and `JOIN_ROOT_FILE`.
