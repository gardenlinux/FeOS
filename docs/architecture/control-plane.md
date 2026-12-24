The Control Plane
=================

What FeRun's control plane is and how it works: `ferund`, in `go/`, and
its management UI, in `web/`. The decisions behind it:
[ADR 0015](../adr/0015-control-plane.md) (the control plane, its
replication, and how nodes connect),
[ADR 0014](../adr/0014-identity-and-credentials.md) (identity and
credentials), [ADR 0013](../adr/0013-traffic-records.md) (traffic records),
[ADR 0017](../adr/0017-pod-mesh.md) (the pods' mesh),
[ADR 0018](../adr/0018-environments-and-deployments.md) (environments and
deployments), [ADR 0021](../adr/0021-ingress.md) (the ingress),
[ADR 0023](../adr/0023-calls-outlive-their-caller.md) (calls that outlive
their caller), [ADR 0009](../adr/0009-node-os-and-packages.md) (packages),
[ADR 0031](../adr/0031-people-in-ferun.md) (people in FeRun),
[ADR 0056](../adr/0056-an-integration-works-in-the-projects-that-grant-it.md)
(integrations), [ADR 0057](../adr/0057-the-spec-is-one-format-for-every-caller.md)
(the published module and YAML),
[ADR 0058](../adr/0058-a-spec-says-what-its-code-expects-of-a-secret.md)
(a spec's secret expectations),
[ADR 0059](../adr/0059-a-project-is-on-an-account.md) (accounts),
[ADR 0060](../adr/0060-a-protected-environment-is-changed-by-a-grant-on-itself.md)
(protected environments) and
[ADR 0061](../adr/0061-what-ferun-called-a-tenant-is-a-project.md) <!-- KEEP-TENANT: ADR 0061's file name -->
(the word project).
The node's side of the wire is in [node.md](node.md#the-control-plane);
`ferun-ingress`, the program that serves public environments' hosts, and
ferund's side of it are in [ingress.md](ingress.md).

ferund is the successor of the sandbox system's control plane. Its REST
API, MCP and port front door keep that system's paths, bodies, status codes
and texts, which FeCode's backend and the UI were built against; what is
new is underneath: PostgreSQL instead of SQLite, replicas instead of one
process, and nodes that connect over mTLS instead of a broker.

Parts that are decided but not built are marked as such.

## Instances

`ferund` runs as identical instances over one PostgreSQL database: three
in production, one on a single machine. An instance holds no state of its
own beyond caches, its connections to nodes and the leases it holds; any
instance serves any request. Each has two listeners:

| Listener | Default | Serves | In front of it |
|---|---|---|---|
| the front doors, `--listen` | `:8100` | the REST API, MCP at `/mcp`, the ports at `/fwd/`, sign-in at `/auth/`, the management UI, `/healthz`, `/readyz` | an HTTPS balancer, without sticky sessions; or TLS of its own with `--tls-cert` and `--tls-key` |
| the nodes' port, `--node-listen` | `:7443` | node connections, uplinks and joins, and the connections of `ferun-ingress`; TLS 1.3 always | a TCP passthrough, or the instances' own addresses |

`ferund` has these subcommands (`new-issuer` too, [The CA ceremony](#the-ca-ceremony)):

    ferund [serve] [flags]          run an instance (the default)
    ferund init-ca --root-dir R --dir D --dns-domain X [--dns-domain Y ...]
                   [--trust-domain T] [--control-plane-domain C]
    ferund join-token --database-url URL [--ca-dir D] [--trust-domain T]
                      [--kind node|ingress] [--ttl 1h] [--node NAME]
    ferund service-token --database-url URL --kind sink --name NAME
    ferund migrate --database-url URL
    ferund convert-bindings --database-url URL --secret-key-file F
                            [--deny-prefix P] [--apply]

Every flag has an environment variable `FERUN_<NAME>`, the flag's name in
upper snake case (`--database-url`: `FERUN_DATABASE_URL`); a flag on the
command line wins over its variable, and an empty variable counts as
unset. ferund, ferun-sink, ferun-ingress and ferun-auth refuse to start
while a `FERUN_` variable of a name from before ADR 0061 is set, and
name each with its new name, `…PROJECT…` (`config/oldnames`): an
unknown variable is otherwise ignored, and a landscape that kept an old
name would fall back to the default without a word. Durations are written in Go's syntax (`90s`, `10m`, `12h`), byte
sizes as integers with an optional `KiB`, `MiB` or `GiB` suffix.
`ferund <command> --help` lists the flags with their variables and
defaults. `serve` migrates the database at its start; `migrate` does only
that. `join-token` issues a node's token, or with `--kind ingress` one
for an instance of `ferun-ingress`; `--node` pins it to a name of that
kind ([The ingress](#the-ingress)). `service-token` issues the long-lived
token of an instance of `ferun-sink` ([The sink](#the-sink)).
`convert-bindings` is the one-off step 2 of ADR 0055: it turns the
bindings stated in the environments' specs into HTTP secrets ([HTTP
secrets of an environment](#http-secrets-of-an-environment), The
conversion).

### serve's flags

| Flag | Default | What it is |
|---|---|---|
| `--database-url` | required | the PostgreSQL DSN |
| `--listen` | `:8100` | the front doors |
| `--tls-cert`, `--tls-key` | none | TLS on `--listen`; without, plain HTTP behind the balancer. Loaded at the start, which fails on a missing or bad file, and read again every minute: a pair renewed on disk is served from the next handshake on, and one that does not load keeps the pair before |
| `--node-listen` | `:7443` | the nodes' port |
| `--node-advertise-address` | none | `host:port` at which nodes reach this instance's nodes' port; listed to nodes. Empty: the instance is not listed, and nodes reach it only by the name they were configured with (one machine) |
| `--instance-id` | `<hostname>-<8 random hex>` | the instance's ID; the default is new at every start. A fixed one (a StatefulSet's pod name) must be unique among the running instances: a start under an ID whose row was written within 15 s waits until the row is older, and is refused if it is written meanwhile ([Leader and instances](#leader-and-instances)) |
| `--trust-domain` | `feos.local` | the SPIFFE trust domain |
| `--ca-dir` | `/etc/ferun/ca` | the issuer: `issuer.crt`, `issuer.key`, `issuer.json`, `bundle.crt`; never `root.key` |
| `--node-server-names` | the control-plane domain | the DNS names of the instance's certificate on the nodes' port, each under the control-plane domain |
| `--secret-key-file` | none | 32 bytes (raw, hex or base64) that seal the bindings and the environments' secrets at rest, and the key that signs visits; without it no environment admits visitors ([Visitors](#visitors)) |
| `--bindings` | off | serve the Kubernetes, SSH and HTTP bindings; only with `--secret-key-file` |
| `--acme-directory` | none | the ACME directory, an https URL (`https://acme-v02.api.letsencrypt.org/directory`), from which the domains' certificates are obtained ([Certificates of domains](#certificates-of-domains)); its terms of service are agreed to. Empty: none is obtained, and domains stay `issuing`. Needs `--secret-key-file`, which seals the keys |
| `--acme-email` | none | the contact of the platform's ACME account, an email address; changing it updates the account |
| `--acme-profile` | `shortlived` | the certificate profile the orders ask for (ACME profiles), one the directory lists: Let's Encrypt's `shortlived` is six days (160 hours), `classic` 90 days; empty: the CA's default. A profile the directory does not list fails every order |
| `--acme-zone` | empty | the platform's ACME zone ([ADR 0045](../adr/0045-hosts-domains-and-certificates.md)), such as `acme.fecore.dev`: a zone of its own, delegated by NS records, with a short negative TTL. A wildcard domain `*.<name>` delegates `_acme-challenge.<name>` with a CNAME to `<token>.<zone>`, where ferund writes its DNS-01 records ([Certificates of domains](#certificates-of-domains)). Empty: no wildcard can be claimed. Needs `--acme-directory`; the zone is reserved |
| `--acme-zone-provider` | `route53` | the ACME zone's DNS provider: `route53`, with the process's credentials, `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` or an EKS Pod Identity, which need `route53:ChangeResourceRecordSets` on the zone alone |
| `--acme-zone-route53-id` | none | the ACME zone's hosted zone ID in Route 53 (`Z…`); required with `route53` |
| `--deny-prefix` | a built-in set | a destination that preflights, bindings and the image resolver may not reach, repeatable; a set given replaces the built-in one, and `default` stands for it (`default,100.144.0.0/13` adds a network) |
| `--admin-users` | none | `user:password,...` for the admin API: Basic, beside or instead of OIDC |
| `--public-url` | none | the front door's external URL, e.g. `https://run.fecode.dev`; required with `--oidc-issuer` |
| `--oidc-issuer` | none | the OIDC issuer of human sign-in, exactly as its discovery document states it, and the one issuer whose access tokens sign integrations in ([Integrations](#integrations)); without it no integration signs in and the integrations' admin routes answer 503 `integrations_unavailable` |
| `--oidc-client-id` | `ferun` | |
| `--oidc-client-secret-file` | none | the client's secret; required with `--oidc-issuer` |
| `--oidc-scopes` | `openid profile email` | space-separated, with `openid` |
| `--oidc-admin-group` | `admins` | a person is an admin when the `groups` claim holds it |
| `--api-audience` | `--public-url` | the audience an integration's access token must hold in `aud`, compared as an exact string (ADR 0056); production `https://run.fecore.dev` ([Integrations](#integrations)) |
| `--visitor-auth-url` | none | ferun-auth's URL (ADR 0054): where a visitor of a provider of kind ferun or oidc signs in; empty: no ferun-auth, and only providers of kind project. An absolute `https` URL without path, query or fragment (`http` only for a loopback host), whose host is neither `--public-url`'s nor under the apps zone or the project zone; a trailing `/` is trimmed ([Visitors](#visitors)) |
| `--session-ttl` | `12h` | the absolute lifetime of a UI session |
| `--project-creation` | `people` | whether the account `default` is open ([Accounts](#accounts)): `people`, every signed-in person who is not disabled may put projects on it with `POST /api/v1/projects`; `operators`, only the people with a row of `default` and the operators. A member of another account makes projects on that one either way |
| `--projects-per-person` | `3` | the most projects one person may make that are not being deleted; `0`: no bound; operators are never bound |
| `--project-default-sandboxes`, `--project-default-environments`, `--project-default-running-jobs`, `--project-default-vcpus`, `--project-default-memory-mib` | `5`, `5`, `3`, `8`, `16384` | the limits of a project a person makes ([Quotas](#quotas)); negative: none |
| `--bootstrap-token` | none | becomes a token of the project `operator` while no project exists |
| `--mcp-allowed-origins` | none | the Origins `/mcp` accepts; empty refuses every request with an Origin |
| `--pod-network` | empty | the pods' network ([The pods' mesh](#the-pods-mesh)): empty, routed, every node with a prefix of its network's; `mesh`, a ULA /64 drawn at the first start and kept in the database; or such a /64, `fdXX:XXXX:XXXX::/64` (a /48 stands for its /64 of subnet 0) |
| `--apps-zone` | empty | the DNS zone of public environments' default hosts, `<label>.<zone>`, which `ferun-ingress` serves ([The ingress](#the-ingress)); empty: no hosts, and no environment can be made public |
| `--project-zone` | empty | the DNS zone of the default hosts of the projects people make (ADR 0031), such as `apps.run.example.com`, which `ferun-ingress` serves with a wildcard of its own; needs `--apps-zone`, and neither may be or lie under the other; empty: every project's hosts are under `--apps-zone` ([Public environments](#public-environments)) |
| `--edge-name` | empty | the name projects' domains point at with a CNAME, such as `edge.fecode.dev`, which the operator publishes with the balancer's addresses ([Domains](#domains)); empty: domains are off |
| `--edge-address` | none | an edge address beside what `--edge-name` resolves to, which a domain's A and AAAA records may name; repeatable |
| `--domain-challenge-label` | `_ferun-challenge` | the label of a claim's TXT record, `<label>.<name>`; a lowercase DNS label that may hold `_` |
| `--domain-grace` | `72h` | how long a record of a verified domain may answer wrong before the domain is deactivated |
| `--domain-unverified-max` | 50 | the most claims a project may hold that are not verified |
| `--domain-reserved` | none | a zone no domain may be or be under (the platform's own domain, where `run`, `id` and `edge` are), beside the apps zone, the project zone and `--edge-name`; repeatable |
| `--dns-resolver` | the system's resolvers (`/etc/resolv.conf`) | the DNS resolver, `host:port`, the domains' checks ask |
| `--default-image` | `ghcr.io/maltej/debian-ai:latest` | the image of a sandbox created without one |
| `--registry-egress` | none | per registry host, the further names its pulls talk to, `host=name,name;host=name` (`oci.example=*.objects.example` for a registry that redirects its blobs to object storage): a pod whose egress restricts names may resolve and reach them with its image's registry ([Security groups](#security-groups)) |
| `--image-bakes` | true | a create names the baked layers of its image and lets its node bake it ([Images](#images), ADR 0025); false: neither |
| `--default-vcpus`, `--default-memory-mib` | 2, 512 | the size of a sandbox created without one |
| `--placement` | `binpack` | or `spread` |
| `--disk-budget` | `4GiB` | placement's disk gate per pod: the free disk a node must have beside a pod's own disk, and what it keeps out of the disks of their own size it books ([Placement](#placement)) |
| `--idle-pause` | `10s` | a running sandbox idle this long is paused; 0 disables |
| `--hibernate-after` | 0 | a sandbox paused this long is hibernated; 0 disables |
| `--sandbox-expires-after-idle` | `30d` | the idle time of a sandbox whose create names none: `<n>d`, `<n>h` or `never` ([Expiry](#expiry), ADR 0065) |
| `--object-store-sweep` | `off` | `dry-run` reports what the sweep would delete, `on` deletes it ([The object store's sweep](#the-object-stores-sweep)) |
| `--object-store-sweep-every` | `24h` | how often each object store is swept, at least an hour |
| `--node-ttl` | `15s` | the age of a node's telemetry before it is down |
| `--lost-grace` | `10m` | how long a node is down before its sandboxes count as lost |
| `--node-wait` | `5s` | how long a call waits for a node's connection |
| `--rollout-grace` | `30s` | how long a call waits for a node that announced its restart |
| `--drain-timeout` | `2m` | how long a draining node waits for the execs still running in its sandboxes; then they are cancelled and the sandboxes move |
| `--pending-repair-after` | `10m` | a pod pending this long without an op is repaired |
| `--unreachable-repair-after` | `2m` | a running pod whose guest stays unreachable this long is repaired |
| `--node-cert-ttl`, `--pod-cert-ttl` | `168h`, `1h` | the certificates' lifetimes; a node's is renewed at half of it, so that a node switched off for up to half of it needs nothing, a pod's at three quarters |
| `--node-max-streams` | 1024 | the HTTP/2 stream limit nodes advertise on a node connection; the stream budgets derive from it |
| `--conn-drain-timeout` | `20m` | a draining node connection is closed after this at the latest |
| `--hibernate-timeout` | `1h` | how long ferund waits for a hibernation, plus a pause's deadline and 16 s per GiB of memory; on a feosd that reports its hibernations, the node's goes on after it |
| `--shutdown-grace` | `11m` | how long a stopping instance waits for its requests, its tool calls and its ops |
| `--activity-retention`, `--traffic-retention` | `720h`, `168h` | how long activity and traffic records are kept |
| `--sink-endpoint` | none | `host:port` of the sink's ingest ([The sink](#the-sink)), named in every telemetry answer to the nodes, which ship their pods' logs there; a name (a headless Service's) is resolved every 10 s and each node is given one of its addresses, the same while it is there, since a node neither resolves the cluster's names nor reaches its ClusterIPs; empty: nothing is shipped |
| `--sink-url` | none | the sink's HTTP API inside the cluster, e.g. `http://ferun-sink:8080`, which the logs calls read first and the access log alone; empty: the logs calls read the nodes only, and `…/access-logs` answers 503 `no_log_store` |
| `--log-level` | `info` | |

Fixed timings, not flags (`internal/config`): an instance's heartbeat every
5 s, live for 15 s; the leader lease 15 s, renewed every 5 s; a sandbox's
preparation before a tool call at most 7 min 5 s (REST advertises
`preparationWaitMs: 425000`); telemetry every 5 s; one node's inventory
reconcile at most every 30 s; holds leased for 30 s and renewed every
10 s; a keyed tool call's lease 30 s, renewed every 10 s; its record kept
1 h; a keyed `bash` at most 600 s ([Calls that outlive their
caller](#calls-that-outlive-their-caller)); join tokens valid 1 h when no
lifetime is given; the instance's certificate on the nodes' port 24 h;
an ingress's older certificates valid 10 minutes after it presented a
newer one, its holds leased for 30 s, its Sync stream's heartbeat every
10 s ([The ingress](#the-ingress)).

## Packages

`go/` is the module `github.com/gardenlinux/feos/go`. The generated code
of `proto/` is in `go/gen/feos/<api>/v1` (`make go-gen`), the rest in
`go/internal/`:

| Package | What it is |
|---|---|
| `config` | the flags and their variables, the fixed timings |
| `db` | the connection pool, transactions with retries, the embedded schema and its migration, notifications |
| `store` | typed queries over the schema, one file per domain |
| `model` | value types and errors that several packages share |
| `activity` | ferund's rows of the activity log, written in batches; the partitions of the log |
| `pki` | the CA: issuer, certificates, signing requests, SPIFFE IDs, join tokens and pins, HPKE |
| `mesh` | the pods' mesh: the ULA, a node's /96, endpoints, the peers' deltas |
| `nodelink` | the nodes' port: TLS, ALPN, the node connections and their budgets, the uplink, join and refusal servers |
| `fleet` | `feos.fleet.v1`: joins, renewals, telemetry, events, pods' credentials, the mesh, the nodes' liveness; the mesh's peers to the nodes |
| `leader` | the leader lease and the leader's loops, the instance's heartbeat |
| `sandbox` | the sandbox engine: states, ops, placement, sync, reconcile, tombstones, policies, images |
| `tools` | the agent's tools in a sandbox, their REST routes, and the calls that outlive their caller |
| `mcpsrv` | the MCP door |
| `ports` | the port door |
| `watch` | file watches across instances |
| `bindings` | Kubernetes, SSH and HTTP bindings, the pods' interception CAs, the HTTP preflight; `bindings/httpcheck` the HTTP bindings' rules, shared with the spec ([HTTP bindings](#http-bindings)) |
| `seal` | AES-256-GCM sealing under `--secret-key-file`'s key: the bindings' credentials, the environments' secrets |
| `env`, `env/spec`, `env/addons`, `env/ctl`, `env/envdeps` | the environments ([Environments](#environments)) |
| `ingress/service`, `ingress/table` | ferund's side of the ingress: the API `ferun-ingress` calls, its identity, the table it serves from ([The ingress](#the-ingress)) |
| `domains` | projects' domains: claims, bindings, their checks, their states and incidents ([Domains](#domains)) |
| `acme` | the ACME client: the platform's account, the orders of the domains' certificates over HTTP-01 through the ingress's table, a wildcard's over DNS-01 in the ACME zone ([Certificates of domains](#certificates-of-domains)) |
| `route53`, `awsauth` | the ACME zone's first DNS provider: Route 53's ChangeResourceRecordSets, signed with SigV4 by `awsauth` from static keys or an EKS Pod Identity |
| `ingress/wire`, `routing` | shared with `ferun-ingress`: the ingress's protocol; path and host matching, which the route door uses too |
| `visits` | the projects' access providers, the challenges they answer, the visits, their codes and tokens on the ingress's connection, the provider's call ([Visitors](#visitors)) |
| `visit`, `egress` | shared with `ferun-ingress` and `ferun-auth`, the standard library alone: the visits' formats (the sealed challenge, the token, the code, the cookies' and headers' names, the JWKS); the rule for connections to addresses others name |
| `oidc`, `oidc/oidctest` | the OpenID Connect relying party of human sign-in and of `ferun-auth`; a test issuer |
| `api`, `auth`, `apierr` | the REST router, its auth classes and errors, human sign-in, integrations' sign-in; `auth` holds a request's principal and the one rule of its effective roles ([Who acts in a project](#who-acts-in-a-project)) |
| `ui` | the embedded build of `web/` |
| `server` | one instance, built from its configuration, and its stop |
| `testnode` | a Go implementation of feosd's side of the wire, for tests and development |
| `e2e` | end-to-end tests: several instances and test nodes on one database |

**The published module** ([ADR
0057](../adr/0057-the-spec-is-one-format-for-every-caller.md)) is
`go/ferun`, the module `github.com/gardenlinux/feos/go/ferun` with its
own `go.mod`: what a caller of FeRun's API compiles against instead of
keeping a copy of the format, and what ferund uses itself, so that there
is one definition. `go/go.mod` requires it at
`v0.0.0-00010101000000-000000000000` and replaces it with `./ferun`; the
Dockerfiles copy its `go.mod` and `go.sum` before `go mod download`, and
`make go-vet`, `go-test-unit` and `go-test` run in it too, its tests
with `-race` and without a database. It depends on the standard library
and `go.yaml.in/yaml/v3` alone, and on nothing of `go/internal`:

| Package | What it is |
|---|---|
| `ferun/spec` | a spec's types with their JSON forms, `Parse` (the strict reader), `YAMLToJSON` and `ParseYAML` ([The deployment spec](#the-deployment-spec)), `MergePatch` (RFC 7396), `Portable` (a spec carried to another environment: its secret pins keep what the code expects and lose version and upstream), the finding and the diff's entries |
| `ferun/api` | the answer and request types of the project class (environments, plans, deployments, secrets, domains, the catalog, the quota, `/auth/me`, members, integrations, protection), the refusal body `ErrorBody` and its codes, the headers `FeRun-Project` and `FeRun-Person`, the roles with `AtLeast` and `Lower` |
| `ferun/client` | an HTTP client of the project class over them, one method per route, and the sink's reads; `InProject` and `ForPerson` set the two headers per call, a refusal is `*Error` with FeRun's body; it neither retries nor caches, and decodes answers leniently |

Judging a spec is not published: validation, normalisation, reach, the
diff, the bounds and the defaults stay ferund's (`env/spec`, whose
`published.go` aliases the module's names), and a caller asks the plan.
Its exported names are FeRun's API, under the add-only rule of
`go/ferun/doc.go`: a field keeps its name, type and meaning; fields are
added; one leaves only through a release in which it is still read. A
caller built against an older module refuses a field of a spec FeRun
gained since as unknown, so FeRun is released first. Callers pin a
pseudo-version of a pushed commit; the module has no tag.

`cmd/ferund` is the daemon; `cmd/ferun-testnode` runs a test node
([below](#the-test-node)); `cmd/ferun-ingress` is the ingress, with its
packages under `internal/ingress` ([ingress.md](ingress.md)); `cmd/ferun-auth`
is the access provider of the kinds `ferun` and `oidc`, with its package
`internal/ferunauth` ([Visitors](#visitors)).

## The database

The state is in PostgreSQL, 17 or newer: the schema declares identity
columns on partitioned tables, and `migrate` refuses an older server with
"ferund needs PostgreSQL 17 or newer". A database with replicas must
replicate synchronously ([Operations](#operations)).

- **Sessions.** Every connection of the pool runs with `lock_timeout`
  5 s, `statement_timeout` 30 s and the time zone UTC. Connections dial
  with TCP keepalive (after 5 s idle, every 5 s, 3 probes) and
  `TCP_USER_TIMEOUT` 15 s, and ask the server for the same
  (`tcp_keepalives_*`, `tcp_user_timeout`), and for
  `idle_in_transaction_session_timeout` 60 s: a connection to a server
  that vanished without a reset fails within about 20 s and the pool and
  the listener connect again, to the new primary behind the same name;
  the server ends the session of an instance that vanished,
  mid-transaction too, and frees its locks (a stranded share lock on the
  lease row would keep every instance from leading). The server's
  WARNING notices are logged, at most one per 10 s: among them a commit
  whose wait for its synchronous standby was cancelled
  (`statement_timeout`), done on the primary but perhaps not replicated.
- **Transactions** run at READ COMMITTED with explicit row locks.
  Each statement sees its own snapshot, so a check that must see what
  another transaction committed while this one waited for a lock is a
  separate, later statement. A transaction that fails with a
  serialization failure, a deadlock or a lock timeout runs again, up to
  five times with jittered backoff. Nothing slow, no call to a node, runs
  inside a transaction.
- **Time.** Every lease, TTL, grace and deadline is decided on the
  database's clock (`now()`), never on a node's or an instance's.
- **Migrations** are embedded (`internal/db/migrations/`: `0001_init.sql`,
  the schema; `0002_auth.sql`, sign-in;
  `0003_policy_backoff_and_placements.sql`, the policies' backoff
  ([Policies](#policies)) and an empty `placements`;
  `0004_traffic_node_foreign.sql`, the partial index of a node's foreign
  traffic records ([Nodes](#nodes)); `0005_mesh.sql`, the pods' mesh;
  `0006_environments.sql`, the environments' tables and five columns of
  `sandboxes` ([Environments](#environments)); `0007_names.sql`, the
  incident `names_unserved` ([Names](#names)); `0008_pod_ids.sql`, the
  sandbox IDs' columns from `uuid` to `text` and the drop of `placements`
  ([Sandbox IDs](#sandbox-ids)); `0009_tool_calls.sql`, the table
  `tool_calls` of the keyed tool calls ([Calls that outlive their
  caller](#calls-that-outlive-their-caller)); `0010_ingress.sql`, the
  ingress's tables and its columns of `pod_network`, `join_tokens`,
  `nodes`, `env_instances` and `environments` ([The
  ingress](#the-ingress)); `0012_domains.sql`, the domains and their
  incident conditions ([Domains](#domains)); `0015_domain_certs.sql`,
  the domains' certificates and ACME's tables ([Certificates of
  domains](#certificates-of-domains)); `0016_access_logs.sql`, the
  ingress's access log of before the sink, which `0020_drop_access_logs.sql`
  drops with its partitions ([The sink](#the-sink));
  `0017_tenant_jobs.sql`, the projects' jobs <!-- KEEP-TENANT: an applied migration's file name -->
  and `sandboxes.project_job`
  ([Projects' jobs](#projects-jobs)); `0019_sink.sql`, `sandboxes.log_labels`,
  `jobs.log_retention_days` and `service_tokens` ([The sink](#the-sink));
  `0034_visitors.sql`, `access_providers`, `visits`, `visit_answers`,
  `environments.access` and `access_provider` and the service token kind
  `auth` ([Visitors](#visitors)); `0041_projects.sql`, the word project
  in every table, column, index, constraint and activity kind (ADR
  0061); `0042_integrations.sql`, `integrations`, their grants, the
  tokens they mint and `environments.protected` ([Integrations](#integrations),
  [Protected environments](#protected-environments));
  `0043_accounts.sql`, `accounts`, `account_members`,
  `project_accounts` and account invitations, every project on
  `default` since it was made ([Accounts](#accounts))) and
  applied under an advisory lock, recorded in `schema_migrations`. The
  same locked section creates the cluster's MCP session key, reconciles
  `--pod-network` with the database's ([The pods'
  mesh](#the-pods-mesh)) and, with `--bootstrap-token`, creates the project
  `operator` and its token, when no project exists.
- **Notifications.** One connection per instance listens on the channels
  below and fans them out in the process. A writer sends its notification
  in the transaction that made the change, so it arrives at commit. After
  the listener reconnected, every subscriber gets an empty payload: "you
  may have missed something, read again". Waiting for another instance's
  write (`db.WaitFor`) always subscribes first, then reads, then waits for
  a notification or 500 ms, and reads again.

| Channel | Payload | Sent when |
|---|---|---|
| `ferun_sandbox` | a sandbox ID, or `*` for more than 256 | a sandbox's state, op, node, incarnation or checkpoint changed, or it was created or deleted |
| `ferun_node` | a node name | its certificates were revoked or superseded, it was removed, its identity forked, its restart was announced, its draining changed |
| `ferun_reconcile` | a node name | an instance not connected to the node asks one that is to reconcile it |
| `ferun_leader` | a hint | the leader's loops have work: the hint wakes those whose name contains it (`mesh-peers`, `env-reconcile`, `env-groups`, `env-names`, `env-delete`), every loop when none does or the hint is empty or `*` |
| `ferun_watch` | a watch ID | a watch's paths, owner or result changed |
| `ferun_cancel` | JSON | an exec, an MCP call or a keyed call (ADR 0023) is to be cancelled on whichever instance runs it |
| `ferun_call` | a tool call's ID (`tool_calls.id`), or `*` for more than 256 | a keyed call left running: done, interrupted, not run |
| `ferun_ingress` | `env:<uuid>`, `ingress:<name>`, `mesh`, `challenges`, or `*` | what the ingress's table shows changed: an environment's publicity, access (who it admits, its provider and the provider's changes), label, deployments, deletion (its project's too), service instances or their admitted ports, a domain's binding, state or certificate (the environment it is or was bound to); an ingress instance's row or certificates; the mesh's peers; the ACME challenges (`challenges`); a node's admitted version of `ferun-ingress`, or more than 256 environments (`*`) |

The tables: `instances`, `leases`, `cluster_secrets`; `projects`,
`project_tokens`; `people`, `grants`, `invitations` ([People and
grants](#people-and-grants)); `integrations` ([Integrations](#integrations));
`accounts`, `account_members`, `project_accounts` ([Accounts](#accounts)); `nodes`, `node_telemetry` (the hot row, about a hundred
updates a second at 512 nodes, never locked by placement), `node_certs`
(every node certificate issued), `join_tokens` (of kind `node` or
`ingress`), `node_starts`, `event_gaps`; `pod_network` (the mesh's ULA,
its peers' version and the version of the group `ferun-ingress`, one
row while the cluster is meshed); `ingresses` (the instances of
`ferun-ingress`, never deleted), `ingress_certs` (every ingress
certificate issued), `host_labels` (every default host label ever given,
and its project); `sandboxes`, `sandbox_tokens`, `sandbox_holds`,
`pod_tombstones`, `bookings`; `tool_calls` (the keyed tool calls, [Calls
that outlive their caller](#calls-that-outlive-their-caller));
`image_bakes` (the baked layers of images, [Images](#images)),
`sandbox_image_credentials` (a sandbox's sealed image credentials);
`activity` and `traffic_records`, partitioned by day; `issued_certs`
(pods' certificates); `watches`;
`kube_bindings`, `ssh_bindings`, `http_bindings`, `pod_intercept_cas`,
`http_egress`, `http_egress_records` ([HTTP bindings](#http-bindings));
`auth_logins`, `ui_sessions`;
`environments`, `env_deployments`, `env_tags`, `env_secrets`,
`env_instances`, `env_job_runs`, `env_attached`, `env_volumes`,
`env_incidents`, `env_route_tokens` ([Environments](#environments));
`domains` ([Domains](#domains)); `domain_certs`, `acme_accounts`,
`acme_challenges` (the domains' certificates, [Certificates of
domains](#certificates-of-domains)); `jobs` (the projects' jobs,
[Projects' jobs](#projects-jobs)); `service_tokens` (the sink's and
`ferun-auth`'s tokens, [The sink](#the-sink)); `access_providers`,
`visits`, `visit_answers` ([Visitors](#visitors)); `cluster_secrets`
holds the visits' keys, `visit-token` (sealed) and `visit-challenge`.
Tokens are stored as SHA-256 hashes only, and shown once, at their
creation. The rows ferund makes for a principal carry it in `made_by`
(ADR 0031): `person:<people.id>`, `token:<project token hash>`,
`basic:<user>`, `integration:<integrations.id>`, or
`integration:<integrations.id>/person:<people.id>` for an integration
that names a person and for a person who acts through its app with their
own access token (ADR 0056), beside the free `author` a client sends; that is
`env_deployments` (answered as `madeBy`), `env_secrets`, `env_tags`,
`env_route_tokens`, `domains`, `sandboxes`, `sandbox_tokens`, `jobs`,
`project_tokens`, `grants`, `invitations`, `integrations`, `accounts`,
`account_members` and `project_accounts` (`moved_by`); `''` is ferund's
own or a row of a version before `0027`.
`placements`, which held the placement decisions and was written and read
by nothing since `0003` emptied it, was dropped by `0008`. A placement's
audit is its activity row.

## Leader and instances

- **Instances.** Every instance writes its row in `instances` every 5 s.
  An instance is live while its row is younger than 15 s and not marked
  stopping. The leader deletes rows not seen for an hour.
- **The start** claims the instance's ID before anything serves, in one
  transaction: its row is written anew (started now, not stopping), and
  the ops the ID still owns are released as in a stop's step 4, since no
  process runs them: they are an earlier run's that ended without its
  stop, crashed or killed. Their sandboxes say "op <op> of instance <id>
  was released: the instance started again". The keyed tool calls the ID
  still runs end in the same transaction, interrupted when they reached
  the guest and not run otherwise ([Calls that outlive their
  caller](#calls-that-outlive-their-caller)). A row younger than 15 s,
  stopping or not, is another process's under the same ID, or a run's
  that ended less than 15 s ago: the start tries again every second until
  the row is older, and is refused when the row is written meanwhile.
- **The lease.** One instance at a time leads, by the row `leader` of
  `leases`: a TTL of 15 s and an epoch that grows by one on every
  acquisition, also by the holder of an expired lease. The epoch is the
  fencing token. The leader renews every 5 s and steps down at once when a
  renew fails or finds the lease gone, or 13 s after it sent the last
  renew that succeeded, so that it never acts on a lease another instance
  may hold already. The leader's bulk transactions take a share lock on
  the lease row in their epoch first and touch at most 256 rows.
- **Loops.** While it leads, an instance runs the loops of every package,
  each on its interval and when `ferun_leader` wakes it, one run at a
  time; an error is logged and the loop runs again.

| Loop | Interval | Does |
|---|---|---|
| node expiry | 5 s | marks a node down whose telemetry is older than `--node-ttl`; only while the leader has led for `--node-ttl` and the database has not failed for as long |
| reconcile sweep | 60 s | reconciles every ready node the leader is connected to |
| join-token expiry, fleet retention | 60 s, 1 h | expired join tokens; old feosd starts, event gaps, node and pod certificates |
| mesh peers | 15 s | sends every node on the pods' mesh that the leader is connected to its peers, the ingress's instances among them ([The pods' mesh](#the-pods-mesh)) |
| down sweep | 5 s | sandboxes of down and removed nodes become `unknown` |
| lost grace | 30 s | `unknown` sandboxes of nodes down past `--lost-grace` become `hibernated`, `lost`, or `pending` when their pod was never seen |
| idle pause | 1 s | pauses running sandboxes idle for `--idle-pause` (a row's own `idle_after_s` when set; 0 never), unless a failed pause backs off or an attached service keeps the sandbox running (`env_attached.awake_until` while its process starts, `idle_after_s` once it runs; ADR 0018); only while the leader has led for 15 s and the database has not failed for as long (every instance renews its holds first); never a public environment's service instance while an ingress instance may be cut off (the [idle fence](ingress.md#the-idle-fence)) |
| hibernate-after | 5 s | hibernates sandboxes paused for `--hibernate-after`, unless a failed hibernation backs off |
| drain | 5 s | moves sandboxes off draining nodes |
| tombstones | 10 s | deletes pods that belong to no sandbox |
| stale ops | 10 s | takes over or releases the ops of dead or stopping instances; only under the same condition |
| unknown sweep | 15 s | syncs `unknown` sandboxes on connected nodes |
| repair | 30 s | repairs pods stuck pending or with an unreachable guest |
| pending re-description | 30 s | tells a sandbox waiting for capacity that there is some |
| process holds, expired holds | 60 s | releases holds of processes that ended, and expired leases; expired holds only under the same condition |
| project deletion | 60 s | finishes deleting projects |
| `sandbox-expiry` | 60 s | expires the sandboxes idle for longer than their `expires_after_idle_s` ([Expiry](#expiry)) |
| `object-store-sweep` | 10 min | sweeps each object store whose last sweep in this leadership is older than `--object-store-sweep-every`, through one of its ready nodes; not while `--object-store-sweep=off` ([The object store's sweep](#the-object-stores-sweep)) |
| `sandbox-http-bindings` | 15 s | sends the pods on connected nodes the clear part of their HTTP bindings that their node did not take ([HTTP bindings](#http-bindings)) |
| `sandbox-tls-bindings` | 30 s | sends every running pod with TLS bindings on a connected node its bindings of now, once a node in each leadership; a pod that runs again other than by a create (a resume, a restore, a start, a repair, an adoption) is sent them after its commit, so a workload ID that changed (ADR 0061) heals by itself |
| watch expiry | 60 s | deletes watches past their lease |
| `tool-calls-expiry` | 5 s | marks running keyed calls whose lease passed: interrupted if they reached the guest, not run otherwise; only while the leader has led for a call lease (30 s) and the database has not failed within it. Waiters mark the call they wait on themselves after two leases ([Calls that outlive their caller](#calls-that-outlive-their-caller)) |
| `tool-calls-retention` | 60 s | deletes keyed calls that ended more than an hour ago |
| stale instances | 60 s | deletes instance rows older than an hour |
| activity partitions | 1 h | keeps partitions for today and the next two days; drops those past retention |
| sign-in clean-up | 10 min | deletes stale sign-ins and expired UI sessions |
| `env-reconcile`, `env-probe`, `env-groups`, `env-volumes`, `env-delete`, `env-bindings` | 2 s, 1 s, 10 s, 30 s, 5 s, 30 s | the environments' controller ([Environments](#the-controller)) |
| `domains-check`, `domains-settle` | 5 s, 30 s | checks the domains that are due; settles the states that changed without a write of the domain's own; only while domains are on ([Domains](#domains)) |
| `acme-orders` | 30 s | deletes expired ACME challenges; with `--acme-directory`, orders the certificates of the domains that are due, one at a time, and opens `certificate_failing` for renewals that have failed for a day ([Certificates of domains](#certificates-of-domains)); `ferun_leader` `acme` wakes it |

An outage or a stall of the database lets the first holds expire 20 s
in (a hold's lease is 30 s, renewed every 10 s) and every hold after
30 s. A stall ends the leader's term 8 to 13 s in: 13 s (the lease's
15 s less the 2 s margin) after the send of the last renew that
succeeded, which went out 0 to 5 s before the stall. No term outlives a
stall that let a hold expire, so the next term begins after it, and its
15 s are a hold's renewal interval (10 s) and 5 s, by which every live
instance has renewed its holds and its heartbeat. An instance's row can
turn stale 10 s into a stall (written every 5 s, live for 15 s), and a
term, or its acquisition, can span a stall of up to 13 s: after a stall
of 10 to 13 s, stale ops may take over an op of an instance that still
runs, as it does for one cut off from the database; such a takeover is
safe, only redundant.

### Stopping

An instance stops on SIGTERM or SIGINT so that a rolling deploy cuts no
request, tool call or op:

1. Its row says stopping, `/readyz` fails, the leader resigns its lease.
   It begins no work of its own initiative any more, but still begins the
   ops that requests need: a request in the readiness window that needs a
   resume does not fail. From now on other instances may take its ops
   over. The ingress's side stops too: the nodes' port closes every new
   `ferun-ingress/1` connection before any check, the Sync streams end
   with `UNAVAILABLE` "instance stopping", and Wake and Hold answer
   `UNAVAILABLE`; the ingress's instances move to another instance
   ([The ingress](#the-ingress)).
2. It serves on for 5 s, so that balancers see `/readyz`, then stops
   accepting requests and waits for those in flight, until
   `--shutdown-grace`. From now on a keyed tool call reaches a guest only
   if its timeout and 30 s fit before that deadline (otherwise it ends
   not run, and its client sends it to another instance), a new keyed
   call is refused as not run unless its key names a call that ran or
   runs, and requests waiting on another instance's call are told to ask
   again ([Calls that outlive their
   caller](#calls-that-outlive-their-caller)). The watches' event streams
   end at once, and their clients reconnect elsewhere; upgraded port
   connections (WebSockets) are closed once no request is left.

   **2b.** It waits for the keyed calls whose callers left, until the
   same deadline; those still running then are cancelled and recorded:
   interrupted, with their output so far, when they reached the guest,
   not run otherwise.
3. The engine refuses new ops ("instance <id> is stopping") and waits for
   its own, until the same deadline.
4. The ops still in flight are released: their sandboxes become `unknown`
   and another instance resolves them.
5. Only then the node connections close, the nodes' port stops, the row is
   deleted and the pool closed.

The process therefore takes up to `--shutdown-grace` plus a little to
end; whatever stops it must wait at least that long plus 60 s, which
cover step 1 (10 s), the readiness delay (5 s), the cut calls' final
writes (15 s) and step 5 (2 × 10 s), with room for the ops' release
([Operations](#operations)).

## The nodes' port

One TLS 1.3 listener, routed strictly by ALPN:

| ALPN | Client certificate | Goes to |
|---|---|---|
| `feos-node/1` | the node's | a node connection: the node is the HTTP/2 server of its `feos.*` APIs, the instance the gRPC client |
| `h2` | the node's | the uplink server: `feos.fleet.v1` without Join |
| `h2` | the node's, definitively refused | the refusal server: every call `PERMISSION_DENIED` |
| `h2` | none | the join server: Join alone |
| `ferun-ingress/1` | an ingress instance's | the ingress server: `ferun.ingress.v1.IngressService` without Join ([ingress.md](ingress.md#the-connection)) |
| `ferun-ingress/1` | an ingress instance's, definitively refused | the ingress server as a refusal: every call `PERMISSION_DENIED` with the refusal's text |
| `ferun-ingress/1` | none | the ingress join server: Join alone |
| anything else, or none | | closed |

- **Accept.** Every TCP connection gets keepalive (15 s) and a
  `TCP_USER_TIMEOUT` of 20 s. At most 512 handshakes run at once, each with
  a 10 s deadline. An EOF before the ClientHello is a balancer's probe and
  is not logged; failures a remote party can cause are logged at most once
  a second per kind, with a count of the suppressed.
- **The server certificate.** Each instance issues its own from the
  issuer at its start: ECDSA P-256, 24 h, for `--node-server-names` and
  the URI `spiffe://<trust domain>/ferun`, issued again at three quarters
  of its life. The chain it shows ends with the root, so that a joining
  node can check it against its token's pin. Session tickets are off:
  every connection presents its current certificate.
- **The node's identity** is its certificate's one URI,
  `spiffe://<trust domain>/node/<name>`, never what it sends. The
  certificate is checked against the database at accept and on every
  re-check, never from a cache (at most 32 checks at once; a check waits
  at most 5 s for a slot): its serial must exist and not be revoked, the
  node neither removed nor forked. A certificate that passes at accept
  has its presentation recorded ([certificate lineage](#nodes)) in the
  same slot, so that a node that redials as fast as it can never has more
  database work under way at accept than the 32 slots. A definitive refusal
  (unknown serial, revoked, removed, forked) refuses the connection; any
  other error, such as a database failover, refuses a new connection but
  never closes one that is open: its re-check is retried with backoff. A
  connection is closed when its certificate expires.
- **Node connections.** The instance dials gRPC over the TLS connection
  it accepted, with keepalive pings every 10 s (5 s timeout) also without
  streams, no idle timeout and no service config, and registers it only
  once it is READY (within 10 s). A node may have several connections to
  one instance, after a renewal or a reconnect: the **current** one, the
  READY connection with the newest certificate, takes every new call;
  the others **drain**: their calls finish, and they are closed when idle
  or after `--conn-drain-timeout`, but never while an op's lifecycle call
  runs on them. A current connection that leaves READY (a GOAWAY, a dead
  transport) drains like the others.
- **Calls to a node.** `Conn` returns the current connection; without one
  it waits up to `--node-wait`, or up to the node's rollout deadline when
  it announced a restart, then fails with `UNAVAILABLE` "node <n> is not
  connected to instance <i>". The rollout deadline is the grace the
  database measures as left (`stopping_until - now()`) when the instance
  reloads it, counted from then on the instance's monotonic clock: an
  instance whose clock is off the database's waits as long as one whose
  clock is not. A lost connection is what tells an instance to fail calls
  for the node fast; it changes nothing in the database. A call into a
  pod's guest carries `feos-pod-id`.
- **A node that stops** sends GOAWAY on its node connections, lets the
  calls in flight end up to its bound, and ends the rest with
  `UNAVAILABLE` "the node stops: …" ([node.md](node.md#stopping)). A
  call, unary or a stream (an exec, a port forward, a watch), that had
  not reached the node (no stream opened on the connection,
  which a stats handler on the channel tells) and failed `UNAVAILABLE` on
  a connection that left READY goes to the node's next current
  connection, waiting as `Conn` does, up to the rollout deadline; before,
  a call that took the connection just before its GOAWAY failed with
  "the node's connection is gone". A call that had reached the node and
  whose connection ended without the node's status (an EOF, a reset)
  reads "node <n> stopped during the call: <error>" when the node had
  announced its stop, and "node <n>: the connection ended during the
  call: <error>" otherwise; the node's own status, as "the node stops",
  is as it sent it.
- **Stream budgets**, per connection, of `--node-max-streams` N: long
  streams (exec, watch, port forward, console, traffic records, host
  streams) at most N/2, unary tool calls at most N/4; beyond them a call
  fails at once with `RESOURCE_EXHAUSTED`. Lifecycle calls, `GetPod`,
  `ListPods`, `DeletePod` and the ops' pod event streams are not counted,
  and always find the last quarter free. Per sandbox and instance: 32
  forward streams (a request waits up to 30 s for one), 16 watch streams,
  64 exec streams.
- **The uplink server** takes at most 4 uplinks per node; it allows
  pings every 5 s without streams, 16 streams and 2 MiB messages per
  connection. An uplink whose certificate was superseded takes no new
  calls and is closed once idle.
- **The join and refusal servers** share one limit of 64 connections, each
  closed after 60 s. The refusal server tells a removed, revoked or forked
  node that it has to join again: "node <n> was removed; join it again",
  "certificate of node <n> was revoked (<reason>); join it again",
  "identity of node <n> forked; join it again with a token pinned to its
  name".
- **Re-checks.** `ferun_node` makes every instance re-check the node's
  connections and reload its rollout deadline; after the listener
  reconnected, every node's, spread over 5 s.
- **Ingress connections** (ALPN `ferun-ingress/1`, [The
  ingress](#the-ingress)) take the instance's identity from the
  certificate's one URI, `spiffe://<trust domain>/ingress/<name>`, and are
  checked against the database at accept and on every re-check, in the
  same 32 slots as the nodes' (`CheckIngress`): an unknown certificate, a
  removed ingress, a revoked or an expired certificate are definitive
  refusals, a superseded one is refused once its revocation time has
  passed and closed at that time before; any other error refuses a new
  connection only. At most 4 connections per ingress name; an ingress's
  join and refusal connections count against the join and refusal
  servers' limit of 64, and close after 60 s as theirs do. `ferun_ingress`
  `ingress:<name>` re-checks the name's connections on every instance.
  A stopping instance closes new ingress connections at once.

## The CA

The platform CA ([ADR 0014](../adr/0014-identity-and-credentials.md)) has
one root, kept offline, and one intermediate, the **issuer**, which every
instance holds in `--ca-dir`. The issuer is the only CA key on an
instance: it signs node, ingress and pod certificates and the instances'
own certificates on the nodes' port. With the database's credential and the
at-rest key of the bindings, it is one of the control plane's three
secrets.

- **`ferund init-ca`** makes both. The root: ECDSA P-256, 10 years, path
  length 1, written to `--root-dir` (`root.crt`, `root.key`). The issuer:
  ECDSA P-256, 5 years but not past the root, path length 0, written to
  `--dir` with `bundle.crt` (the root) and `issuer.json` (the
  control-plane domain, `ferun.<first --dns-domain>` by default, and the
  trust domain). Both carry the same critical name constraints: DNS names
  only under `--dns-domain`, no IP address. No URI constraint (ADR 0024):
  rustls-webpki, which `feosd` checks the control plane with, refuses
  every URI name beneath one. The two directories must differ, and no
  file is ever overwritten.
- **`ferund new-issuer`** makes a new issuer under the root in
  `--root-dir` (`root.crt`, `root.key`), with the same flags as
  `init-ca`, into a new `--dir`, and loads it before it returns. The
  root, the bundle and the join tokens' pin stay. It replaces an issuer
  that constrains URIs, as `init-ca` made them before ADR 0024, and an
  issuer near its end ([The CA ceremony](#the-ca-ceremony)).
- **At start**, `serve` verifies the issuer's chain to a root of the
  bundle, requires the trust domain of `issuer.json`, when it names one,
  to be `--trust-domain` (an issuer of before is bound by its URI
  constraint instead), the control-plane domain to lie within the
  issuer's DNS domains and every `--node-server-names` under it, and
  refuses to start when `root.key` is in `--ca-dir`. It warns when the
  issuer constrains URIs: nodes of this version refuse the nodes' port's
  certificate under such an issuer.
- **Separating pods from the control plane.** The name constraints keep
  every certificate inside the platform's domains and away from IP
  addresses, but the control-plane domain lies beneath the same platform
  domain, and no name constraint tells a pod's URI from the control
  plane's. The separation is therefore in software, on two lines: issuance
  (a pod never gets a wildcard, a name in the control-plane domain, the
  control plane's URI or an ID under `/ingress`; a node and an ingress
  instance get only their URIs; only the instances'
  server certificates carry `spiffe://<trust domain>/ferun`), and the node,
  which requires that URI on the control plane's certificate beside the
  DNS name it was configured with. A pod's certificate of the same issuer
  fails that check. A second, server-only intermediate would make the
  split a name constraint, at the price of a second CA key on every
  instance.
- **Issuance.** Serials of 128 random bits; `NotBefore` ten minutes back,
  since nodes may boot before their clock is set; never an IP address,
  never a URI outside the trust domain; a signing request's own names are
  ignored. Nodes: client auth, `spiffe://<td>/node/<name>`, Ed25519 or
  ECDSA P-256, `--node-cert-ttl`. Instances of `ferun-ingress`: client
  auth, `spiffe://<td>/ingress/<name>`, the name as CN, Ed25519 or ECDSA
  P-256, `--node-cert-ttl`. Pods: client and server auth, their
  workload's SPIFFE ID (ADR 0036)
  `spiffe://<td>/project/<project>/env/<environment ID>/<kind>/<name>`
  (`service`, `job` or `addon` with the object's name, `sandbox` or
  `project-job` with the pod's ID; a row outside an environment
  `spiffe://<td>/project/<project>/sandbox/<id>`), the subject
  `CN=<td>/<pod ID>,OU=<workload's set ID>` (`wl-…`, as the nodes' sets;
  a CN of at most 64 bytes, every value of letters, digits, `.`, `/` and
  `-` alone, none of which RFC 2253 escapes, so that a map anchored on
  the printed subject holds), no DNS names, `--pod-cert-ttl`; the key of
  the type the pod was made with (`PodSpec.identity_key_type`, ADR 0014),
  which for ferund's pods is always Ed25519: it states none.
  Each says when its holder renews it
  (`renew_after`): a node's and an ingress instance's at half its
  lifetime, so that one switched off at any time keeps at least half of
  it; a pod's at three quarters.
- **Who a workload is.** `GET /api/v1/environments/{env}/identities`
  (project class, read on the environment) answers
  `{"trustDomain", "issuer", "workloads": [{"kind", "name", "spiffeId",
  "ou", "pods": [{"pod", "subject", "serial", "issuedAt", "notAfter",
  "node"}]}]}`: every object of the latest
  deployment (services, jobs, addons, each by name, also without a pod:
  `"pods": []`), then every sandbox of the environment (by ID), then
  the workloads of pods an earlier deployment left; each with the
  SPIFFE ID its pods' certificates carry (`pki.WorkloadID`), an attached
  service with its sandbox's, whose pod it runs in, and the OU of its
  pods' subjects (the ID its set carries, on which postgres maps a
  role). A pod is its row's ID (an instance's as the status shows it),
  its subject (`pki.PodSubject` in RFC 2253, `CN=<td>/<pod>,OU=<set>`),
  the serial, `issued_at` and `not_after` of the newest `issued_certs`
  row of it and the node that was issued on (`""` and the pod's node
  before its first). `issuer` is the issuing CA's subject. No key and no
  certificate is answered: what a certificate names, not the
  certificate. An instance without an issuer answers `trustDomain`,
  `issuer` and every `spiffeId`, `ou` and `subject` `""`.
- **Join tokens.** A token is 32 random bytes. The node sends
  `feos-join-<secret>`; the operator gets `feos-join-<secret>.<pin>`, where
  the pin is the SHA-256 of the root that anchors the issuer (its
  SubjectPublicKeyInfo). The database keeps only the hash of what the node
  sends. A token has a kind, `node` or `ingress`, and joins only its kind;
  it may be pinned to a name of its kind. A token of kind `ingress` has a
  form of its own, `feos-ingress-join-<secret>.<pin>`, so that a node's
  Join refuses it by its form before any lookup, also in a `ferund` that
  knows no kinds (during a rollout, or after a rollback). The node checks, before it
  sends the token, that the server's chain holds the pinned root, names
  the configured DNS name and carries the control plane's URI, and takes
  the join's answer only if its trust bundle holds that root.
- **Sealed bindings.** A pod's bindings travel sealed to its run's HPKE
  key: DHKEM(X25519, HKDF-SHA256), HKDF-SHA256, ChaCha20-Poly1305, info
  `feos bindings v1`, the pod's ID and the bindings' version as associated
  data.

## Nodes

`fleet` serves `feos.fleet.v1`, the control plane's API for nodes. A node's
row is never deleted: removal is a status. Its statuses: `joined`, `ready`
(it reports), `down` (its telemetry aged past `--node-ttl`), `removed`.

- **Join.** The token's form, the name (a DNS label) and the signing
  request (at most 16 KiB) are checked first; at most 10 joins a second,
  20 in a burst, and 4 at once in the database, per instance; a token in
  an ingress's form is `INVALID_ARGUMENT` "this join token is for an
  ingress". Then, in one transaction: an unknown token is refused, an
  expired one too, and one of kind `ingress` ("this join token is for an
  ingress"). An
  unpinned token creates a new name only: a name that exists, whatever
  its status, gets `ALREADY_EXISTS` "node <name> exists; join it with a
  token pinned to its name". A pinned token is the operator's intent to
  join that name again, for a node that lost its key: it revokes every
  earlier certificate of the name (`rejoined`), clears a removal and a
  fork, and the old connections close on every instance. A used token is
  answered again only when the same key repeats it within 10 minutes and
  the certificate of its first answer is still the node's and not revoked,
  the node neither removed nor forked: the first answer was lost.
  Otherwise "join token already used".
- **Renewal.** `RenewCertificate` checks the presenting certificate in its
  transaction as at accept, issues for the request's key, which may be
  new, and records the predecessor. `GET
  /api/v1/admin/nodes/{node}/certs` shows the history.
- **Certificate lineage.** When a newer certificate of a node is first
  presented, every older one is revoked one superseded grace ahead,
  `--conn-drain-timeout` plus 10 minutes: the older connections take no
  new calls and drain, and are closed at that time at the latest. A node
  that renewed dials new connections with its new certificate at once. A
  superseded certificate presented in a new handshake after its grace
  means two holders use the node's identity: the node is marked forked,
  all its certificates are revoked, and it must join again with a pinned
  token. An old connection of the node's own, re-checked after the grace,
  is only closed. Almost every accept presents a certificate seen before
  and not newer than the current one: one read without a lock tells so,
  and nothing is written. A presentation that changes the lineage is
  recorded under the node's row lock, at most 4 at once per instance.
- **Instances for nodes.** Join and every telemetry answer list the
  instances with a `--node-advertise-address` whose row is younger than
  15 s, stopping ones included: a stopping instance stays listed until its
  last step, so nodes keep their connections while it finishes. A node
  keeps a node connection to each, and dials the name it was configured
  with only to join and while the list is empty.
- **Telemetry**, every 5 s, is the heartbeat: the receiving instance
  writes the database's time into `node_telemetry`, the figures beside it,
  and the node's static facts (CPU, memory and disk totals, versions, the
  object store and its ID, the pods' prefix) into its row when they
  change. Strings are sanitised, too-large numbers clamped. A `joined` or
  `down` node becomes `ready`. A new feosd start clears an announced
  restart and requests a reconcile.
- **Inventory hash.** The node reports a hash of its running and suspended
  pods; the registry's hash of the node uses the same formula over the
  sandboxes it holds there. A mismatch that persists for 10 s requests a
  reconcile, unless the last reconcile saw the same node hash already (a
  pod ferund does not own, made with `feosctl`, keeps the hashes apart
  for good).
- **Reconcile requests** (a new node connection, a persistent mismatch, a
  new start, a pod event for a sandbox the registry has on another node, a
  sync that cannot reach the node, the listener's reconnect) are claimed
  in the node's row at most every 30 s, by an instance connected to the
  node. An instance that is not sends `ferun_reconcile`.
- **Events.** `PublishEvents` takes batches of at most 512 events and
  1 MiB, numbered densely per feosd start. A malformed batch ends the
  stream with `INVALID_ARGUMENT`. Content is sanitised, never refused: an
  audit record's JSON that does not parse is kept as text, and an event
  this ferund does not know (from a newer feosd) is stored as an `unknown
  event` and acknowledged. In one transaction, under the lock of the
  start's row, events already stored are dropped, the rest stored; a
  number neither stored nor counted as dropped by the node is recorded as
  a gap. Only then the acknowledgement goes out; a storage failure ends
  the stream with `UNAVAILABLE` and acknowledges nothing. Pod events go to
  `activity`, audit records too (source `authn`), traffic records to
  `traffic_records`, node events (`started`, `stopping`) to `activity`; a
  `stopping` sets the node's rollout deadline, `--rollout-grace` ahead
  on the database clock, during which calls wait for it ([calls to a
  node](#the-nodes-port)). A record about a pod is attributed to its
  sandbox only when the pod is or was on that node; otherwise it is kept
  for the node's audit as foreign, and a partial index of the foreign
  records serves the node's activity a page at a time.
- **Pods' credentials.** `IssuePodCredentials` issues a pod's certificate
  when the sandbox is placed on the asking node and has a run there
  (creating, running, resuming), at most 5 per pod per minute
  (`RESOURCE_EXHAUSTED` beyond), and seals the sandbox's bindings to the
  run's HPKE key. A request repeated with the same key is answered again.
- **Liveness.** A node is marked down by the leader's node expiry, never
  on one missed report, and only while the leader is healthy: after an
  outage of the control plane or a database failover, nodes have a full
  TTL to report again. Keep `--node-ttl` at least three telemetry
  intervals plus a failover.

### The pods' mesh

Where the network routes no prefix to the nodes, their pods' IPv6 goes
over a WireGuard mesh between them
([ADR 0017](../adr/0017-pod-mesh.md)); the node's side is in
[node.md](node.md). The control plane gives every node its /96 and sends
every node the others as its peers.

- **The ULA.** `--pod-network mesh` draws a /64, `fd`, a Global ID of
  40 random bits and subnet ID 0, when the database has none, and keeps it
  in `pod_network`; `--pod-network fdXX:XXXX:XXXX::/64` keeps that one,
  and a /48 stands for its /64 of subnet 0. Migration `0011` moved a
  database meshed on a /48 to that /64, every node and ingress keeping
  its number, and counted the peers' and `ferun-ingress`'s versions up.
  Every later start keeps the database's: an instance whose
  `--pod-network` is empty while the database is meshed, or names another
  /64, does not
  start ("the database's cluster is meshed on …"). A cluster does not
  move between a routed network and a mesh, nor between meshes.
- **`JoinMesh`**, on the uplink, takes the node's name from its
  certificate, which must pass the checks of every uplink call; an unknown
  or removed node gets `PERMISSION_DENIED`. In a routed cluster the answer
  is empty, and a request without a key, from a node with a prefix of its
  own, gets the ULA alone. Otherwise the key must be 32 bytes and the
  endpoint an IP address and a port, an IPv6 address in brackets, neither
  unspecified, multicast, IPv4-mapped nor with a zone, and the key not a
  point of small order, all zeros among them (`INVALID_ARGUMENT`). A key
  is one peer's: a new key that another node or an ingress instance holds,
  removed ones aside, is `FAILED_PRECONDITION`, checked under
  `pod_network`'s row lock, which every writer of a new key takes after
  its own row's and before it checks, since feosd keeps one device peer
  per key and two peers with one key would take each other's prefix.
  Under the node's row lock, a node without a
  subnet ID gets the next of the sequence `mesh_subnets`, 1 to 2^32 - 1,
  which never hands one out twice (`RESOURCE_EXHAUSTED` once it ends), and
  its /96 is the ULA with the ID in bits 64 to 95; the same node gets the
  same one on every call, computed anew from the ULA, so that a row of a
  /48 gets its /96. The key and the endpoint are stored beside it,
  in `nodes`.
- **The peers' version.** Every change of who the peers are counts up
  `pod_network.peers_version` in its transaction and sends the hint
  `mesh-peers` on `ferun_leader`: a node's first subnet, a new key or
  endpoint, a peer's removal, and a pinned re-join, which takes the node
  off the mesh until it asks again, for a new /96. A removed node keeps
  its subnet ID, which is never given to another. Down nodes stay peers.
- **Distribution.** The leader's loop `mesh-peers` reads the peers and
  their version in one statement, every 15 s and when the hint or a
  node's first connection to the leader wakes it, and calls
  `feos.network.v1.MeshService` on the node connection of every connected
  node that is a peer and has not taken this version: `PutMeshPeers` with
  the others whole, after the node's connection came up and in a new term,
  or `UpdateMeshPeers`, the peers added, changed and removed since the
  version it took in this term; a delta refused with
  `FAILED_PRECONDITION` is followed by the peers whole. At most 16 calls
  run at once, each for at most 10 s, never in a transaction; a failure
  is logged and the node is tried again on the next run. A feosd that
  answers `UNIMPLEMENTED` is logged once and not asked again on its
  connection. What the leader sent lives in its memory only: a node's last
  connection to it gone, it is forgotten.
- **Ingress peers.** The instances of `ferun-ingress` are the first peers
  that are not nodes ([ADR 0021](../adr/0021-ingress.md)): each takes a
  /96 of the same sequence at its first Hello after its first join, keeps
  it across joins, and uses `<prefix>::1`. The peers are the nodes and
  the ingress instances that are not removed and have a subnet, a key and
  an endpoint, an instance under the name `ingress.<name>`, so that
  `feosd`, which takes peers of a node's length, needs nothing new. An instance's
  first subnet, a new key or endpoint, a re-join and a removal count the
  peers' version up. A change of the peers also sends `ferun_ingress`
  `mesh`, and the ingress gets the nodes in its table
  ([ingress.md](ingress.md#the-mesh)). An instance's WireGuard key is
  fixed from its first Hello after a join; a join again clears it and
  refuses it at the next Hello, so that every join brings a new key, and
  no other peer may hold it.
- **The admin API** shows a node's /96 and endpoint as `meshPrefix` and
  `meshEndpoint`, and an ingress instance's in `GET
  /api/v1/admin/ingresses`.

## Sandboxes

A sandbox is a row in `sandboxes`; its pod on a node has the sandbox's ID
as its pod ID. The row is the truth every instance acts on; nothing about
a sandbox lives in an instance.

### Sandbox IDs

A sandbox's ID, which is its pod's ([ADR 0019](../adr/0019-pod-ids.md)),
is 11 characters of lowercase Crockford base32, the first a letter
(`^[a-hjkmnp-tv-z][0-9a-hjkmnp-tv-z]{10}$`, `internal/podid`). ferund
mints every one from the cryptographic random source: a project's sandbox
at its create, an environment's instance at its insert. They are unique
over all projects, the primary key of `sandboxes`; an insert whose drawn
ID is taken draws another (`CreateMintedSandbox`). A client names none:
`POST /api/v1/sandboxes` refuses a `sandboxId` ([REST](#rest)) and
answers the new one. feosd names the pod's TAP device `pod-<ID>`, so two
pods with short IDs never share one.

A sandbox made before keeps its UUID until it is deleted: it may be
running, paused or hibernated, and its snapshot names its TAP device,
`pod-` and its first 8 hex digits. ferund stores both formats side by
side and serves both everywhere an ID goes: paths take either (a UUID in
either case, shown in lowercase), and only a UUID's pod can share a TAP
device's name with another UUID's, which the placement's TAP gate keeps
apart ([Placement](#placement)). Every column that holds a sandbox's or
a pod's ID (`sandboxes.id` and the `sandbox_id`, `pod_id` and `holder`
columns that name one) is `text COLLATE "C"`, with a check of the two
formats in their canonical form: they compare and sort byte by byte, as
feosd sorts its inventory. Other IDs (tokens, environments, volumes,
incarnations, ops, watches) stay UUIDs.

`0008_pod_ids.sql` changed those columns in one transaction, the logs
first: `activity` and `traffic_records` are rewritten with their indexes
(about a minute for 2 million rows of activity), while the sandboxes'
tables are locked only for the short rest. The change is not additive:
an instance of the previous version, which a rolling deploy runs beside
the new one, fails its writes of the logs during the rewrite, and
afterwards its queries that cast a sandbox ID to `uuid` and its reads of
a short ID, until the deploy has replaced it. feosd must accept short IDs
before ferund mints them (the rollout of ADR 0019).

### The pod and its incarnation

Every row has an **incarnation**, a UUID set when the row is inserted: a
row inserted again under an ID that was deleted would be a new
incarnation (ferund mints new IDs, so only a drawn ID of a deleted
sandbox could be).
The pod's spec is `{resources: {vcpus, memory_mib[, disk_gib]}, containers: [{name:
"main", image_ref, command: ["sleep", "infinity"]}], network: {}, labels:
{ferun.sandbox, ferun.project, ferun.incarnation}}`, the same on every
retry: feosd compares specs, labels included, so a create against a
leftover pod of an earlier incarnation fails instead of returning it. A
pod is **ours** when its incarnation label is the row's; ferund never
touches a pod without `ferun.sandbox`, and never adopts the state of a pod
that is not ours. A row with a pod template, an environment's instance, a
sandbox or a project's job's pod, builds its pod from the template instead
([Environments](#instances-are-sandbox-rows)).

### States

`clientState`, as FeCode reads it:

| State | Booked | Means |
|---|---|---|
| `pending` | no | no pod yet, a create failed before the pod existed, or its node went down before its pod was ever seen |
| `creating` | yes | a create, start, restore or repair runs, or the pod was seen pending |
| `running` | yes | the pod runs; a stop's too, while its containers drain after SIGTERM |
| `pausing` | yes | a suspend runs |
| `paused` | no | the pod is suspended on its node |
| `resuming` | yes | a resume runs |
| `hibernating` | as before | a hibernation runs |
| `hibernated` | no | in the object store; brought back with a restore, on any node of the same store |
| `stopped`, `failed` | no | the pod stopped or failed; the description says why |
| `unknown` | as before | the truth is not known: the node is down, or an op was released; a sync or the lost grace resolves it |
| `lost` | no | the pod that ran is gone and there is no checkpoint, or it went down with its node; until deleted, unless its node returns with the pod |

**Bookings follow resource use.** Every write of a state books the pod's
size on its node or frees it, as the table says. An op's admission books
through the gates; a pod that is found running where the gates would
refuse it is booked anyway, as overbooked, with an activity row: reality
wins over the books. Lock order everywhere: project, sandbox, at most one
node.

### Ops

Every lifecycle change is an op: begun in one transaction under the row's
lock, which writes the op, its owner, target and deadline and the
transitional state; run against the node outside any transaction; and
finished in another transaction that applies what the node did.

| Op | From | During | Calls | Deadline |
|---|---|---|---|---|
| create | pending | creating | CreatePod | 7 min 5 s |
| start | stopped, failed | creating | StartPod | 7 min 5 s |
| resume | paused; hibernating, in the place of a hibernate that a resume abandons | resuming | ResumePod | 7 min 5 s + 8 s/GiB |
| restore | hibernated | creating | RestorePod of the checkpoint | 7 min 5 s + 8 s/GiB |
| pause | running | pausing | SuspendPod | 3 min 40 s + 5 s/GiB |
| hibernate | paused; stopped, failed and running when draining | hibernating | HibernatePod | a pause's + `--hibernate-timeout` + 16 s/GiB |
| repair | creating without an op, running with an unreachable guest; running, for an instance whose container exited (`Restart`, [Environments](#probes-exits-and-restarts)) | creating | StopPod and StartPod; for a pod stuck in its restore, DeletePod and RestorePod, never for a pod with volumes | 7 min 5 s + 8 s/GiB, and an image service's instance's stop grace (660 s), which its StopPod may wait |
| stop | running, for an environment's instance that goes (`StopPod`, [Environments](#a-reconcile-step)) | running | StopPod | a pause's + 2 min, and the pod's stop grace (660 s for an image service's instance) |

GiB is the sandbox's memory, rounded up. **A caller's deadline covers
its callee's budget**, so that feosd answers, the change or "the VM is
busy", before ferund gives up, and a pause never ends at its deadline
while the node still writes the snapshot. feosd's suspend takes 190 s +
5 s/GiB at most, of which its wait for the snapshot is 120 s + 4 s/GiB
([node.md](node.md#the-suspends-budget)); a pause waits that and 30 s
more, for the call's way there and back and the pod's read after it
(`feosdSuspendBudget`, `pauseMargin`). A hibernation of a running pod
begins with that suspend, so a hibernate waits a pause's deadline first.
A hibernation uploads the pod's
disk and memory to the object store and takes minutes per GiB, hence its
own timeout. A feosd that reports its hibernations ([Follow-ups for
feosd](#follow-ups-for-feosd), item 2) runs one in a task of its own,
which a `HibernatePod` that comes meanwhile joins and which a cancelled
call or a dropped connection never stops, so the timeout is how long
ferund waits: past it the pod is still suspended, the sandbox `paused`
("hibernation failed: …"), and the hibernation's end arrives as the
pod's event, unless a resume abandons it first. A hibernate released by
a stopping instance goes on the same way, and the next Ensure resumes
the sandbox. An older feosd runs the hibernation in its call, which the
deadline, or a stopping instance that drops it, cuts at an arbitrary
point: there the timeout is how long a hibernation may run. A resume
has a restore's deadline: a `ResumePod` that meets a hibernation it
cannot abandon waits for it, then restores the pod from the new
checkpoint inside the call.

- **Detached.** An op's node calls never run on its caller's context:
  they keep the caller's values but not its cancellation, and end at the
  op's deadline. A client hanging up, an MCP cancellation or the end of a
  leader term never cuts them, because feosd stops a mutating pod call
  (other than `HibernatePod` on a feosd that reports its hibernations) at
  an arbitrary point when its request is cancelled. Callers wait on the
  op and may stop waiting; the op goes on. An instance runs one op per
  sandbox at a time, except that a hibernate a resume preempted runs on,
  fenced out, until its call answers.
- **Before begin.** An op on the node the sandbox is on (start, resume,
  pause, hibernate, repair, a takeover) first waits for this instance's
  connection to that node, up to `--node-wait` or the node's rollout
  deadline, and sends nothing until then. A sandbox paused on a node that
  restarts within `--rollout-grace` thus resumes once the node is back.
  The leader's loops never wait: they consider connected nodes only.
- **Begin.** The row is locked by its ID. An op in flight of another
  instance is taken over only when that instance is not live (dead or
  stopping): the takeover runs the same op again with a new ID and
  deadline, since every call is idempotent or answered from the pod's
  state. An idle pause and a hibernate-after recheck, in later statements,
  that the sandbox is still idle, holds nothing and is not backed off
  ([Policies](#policies)); a pause for a drain only that nothing executes;
  an explicit pause nothing. An admission locks the target node's row,
  rechecks the gates and books. The begin's transaction runs on a context
  of its own, bounded by 30 s, never its caller's: a client that hangs up,
  or a leader term that ends, while the COMMIT is on its way would leave
  the row in an op that nobody runs. A COMMIT whose answer is lost all the
  same (the connection broke) is judged by the row: an op that committed
  runs.
- **Preempt.** A hibernate of a paused sandbox that a resume abandons now
  is replaced by a resume, in one transaction under the row's lock: the
  resume gets a new op ID, this instance as its owner and its own
  deadline, and is admitted and booked as any resume. Its `ResumePod`
  makes feosd abandon the hibernation, which stops at its next step and
  answers `ABORTED`, and the pod resumes on its node from its snapshot;
  what was uploaded stays in the object store, named by no head. Whoever
  owned the hibernate, its op is fenced out by its ID: its finish writes
  nothing but a newer checkpoint, and its activity ends "abandoned".
  Every `HibernatePod` carries its op's ID as `request_id`, and feosd
  reports a hibernation in flight in `PodInfo.hibernation`: its phase,
  whether a resume abandons it now, and the request IDs of the calls in
  it. Only Ensure preempts, and only a hibernation that its op's own call
  has reached; feosd would otherwise start that call's hibernation anew
  behind the resume, and answers `ABORTED` to a late call of a
  hibernation it abandoned. A drain's hibernate, Ensure's off a draining
  node and a takeover's on a draining node send `no_abandon`, which feosd
  keeps for the hibernation's whole run: a resume waits for these, and
  the admission refuses a resume on a draining node anyway. A preempting
  resume that reaches no connection leaves `unknown`, "node <n> is not
  connected to instance <i>; the hibernate the resume was to abandon goes
  on", for a sync to resolve.
- **Call and settle.** After the call, also after its error, the op reads
  the pod and waits while it is pending, on its event stream with a read
  every 5 s, until the deadline. `UNAVAILABLE` and `RESOURCE_EXHAUSTED`
  while waiting are transient. Call errors are never mapped to a state
  directly: the pod read after them decides.
- **A busy VM.** feosd answers `UNAVAILABLE` "the VM is busy: <why>",
  marked with the status detail `type.googleapis.com/feos.microvm.v1.VmBusy`
  (an `Any` without a value; ferund goes by the marker, never by the
  message), to a
  `SuspendPod`, `StopPod` or `HibernatePod` whose microVM takes no change
  now and does later, as while Firecracker still writes a snapshot that a
  suspend gave up on, and when the snapshot of the suspend itself is
  late: nothing changed (a `DeletePod` ends such a microVM). The pod read
  decides the state as for any error, and the description says "<op>
  postponed: the VM is busy: <why>" (`pause`, `hibernation`, `repair`)
  where the op did not reach its goal, and a repair's always. A repair
  whose `StopPod` meets the busy VM calls no `StartPod`: the pod runs on
  as it was, and its processes keep their holds, since nothing ended
  them. The op is
  tried again later: an idle pause or a hibernate-after after its
  policy's backoff ([Policies](#policies)), a drain or a repair on its
  next pass; Ensure and
  the REST pause answer `ErrBusy` "<op> on node <n>: <description>; retry
  in 30s", with a retry time of 30 s. Another `UNAVAILABLE` is a failure,
  as before, whatever its message says. A tool call whose guest feosd
  could not reach because its VM is busy gets the same marker on "the
  guest of pod <id> did not answer within 5s; the VM is busy: <why>":
  the runner does not report the guest unreachable (which would have the
  repair loop restart a pod that is only busy), the call did not run,
  and it fails as a `NodeError` that asks to come back in 30 s
  (`tools.BusyError`; REST answers 502 with `Retry-After: 30`). An
  unmarked "the guest of pod …" of a running pod is reported
  unreachable, as before.
- **Finish** is retried until it commits. An op that is no longer the
  row's (taken over, preempted, or the row deleted or re-created
  meanwhile) writes only a tombstone for a pod it may have made, or a
  newer checkpoint into the row on its node, in any state. A
  rollback, when this run reached no connection and sent nothing, puts
  the row back as the begin found it; after a takeover, which cannot know
  what the first owner sent, it leaves `unknown`.

| Observed on the target | Becomes |
|---|---|
| ours, running | `running`; a run opens, restored from the checkpoint when a resume brought the pod back from a newer one; a failed pause lands here too, "pause failed: …", or "pause postponed: the VM is busy: …" |
| ours, pending at the deadline | `creating`, "still starting on node <n> after <d>" |
| ours, suspended | `paused`; a failed hibernation lands here too, and one that a resume from elsewhere abandoned ("hibernation abandoned for a resume") |
| ours, hibernated | `hibernated`, with the checkpoint (never an older one) |
| ours, stopped or failed | `stopped` or `failed`, with the pod's reason |
| not ours | a tombstone for that pod, then as not found |
| not found | `hibernated` without a node when there is a checkpoint; `lost` when the pod existed; else `pending`, and a node where the create failed is avoided next time |
| no answer until the deadline | `unknown`, "outcome unknown"; a sync resolves it |

A newer checkpoint that our pod reports is taken in every state, here and
by Sync, never an older one. A repair that restarts a pod, and a start,
resume or restore that came up with a cold boot, end the sandbox's process
holds; a repair that found the pod healthy and made no call ends nothing.

**A stop** ends an environment's instance's pod for good, once the
controller has drained its traffic ([A reconcile step](#a-reconcile-step)):
feosd sends its containers SIGTERM and gives them the pod's stop grace
before its microVM ends, and runs the stop to its end once it has the
pod's lock, whatever the call does. The row stays `running` while the
containers drain, as the pod does: booked, its address in its groups,
its credentials renewed and its forwards open, the op saying that it
stops ("stopping: its containers have SIGTERM and 660 s to exit"). A
stop that ends with the pod stopped leaves the row `stopped`, unbooked,
and sends `env-reconcile` on `ferun_leader`; one whose StopPod met a
busy VM leaves it `running`, "stop postponed: …", and one whose pod
still runs, "stop failed: …". Its deadline covers a pause's, since the
StopPod may wait for the pod's lock behind a suspend that feosd still
runs, the stop's own steps and the grace. A takeover's StopPod waits for
the stop that feosd runs already and answers once the pod has stopped.

**Stale ops.** The leader takes over the op of an instance that died or
stops, when it is connected to the op's node; otherwise it releases the
op and the sandbox becomes `unknown`. An op of a live instance is never
taken over by another; one more than 5 minutes past its deadline is
released and logged as an error. An op that the row says is an
instance's own and that the instance does not run is orphaned (its begin
committed, but nothing ran it): Ensure on that instance takes it over at
once, as a dead owner's, and every instance looks for its orphans every
10 s, taking over those on nodes it is connected to and releasing the
others. That look reads all of the instance's ops but those it runs, 64
at a time in deadline order, so an orphaned hibernate, whose deadline
sorts last, is found however many ops the instance runs.

### Ensure

Before every tool call, port forward and explicit resume, `Ensure` brings
the sandbox to running, within the preparation budget of 7 min 5 s, on
any instance: it reads the row and starts or joins what its state needs.
A pending sandbox gets its image resolved and is placed and created; a
paused one resumed on its node, or hibernated and restored elsewhere when
its node has no room or drains; a hibernated one placed and restored; a
stopped or failed one started; an `unknown` one synced. A running sandbox
on a draining node is moved first. A `lost` one is synced once, in case
its node came back with the pod, then "sandbox lost". A hibernate in
flight that a resume abandons now is preempted ([Ops](#ops)), and the
sandbox resumes on its node; while the node's answer may still change (no
hibernation reported yet, the op's call not in it yet, no answer), Ensure
asks again every second. Any other hibernation in flight (a drain's, one
past its point of no return, every one on a feosd that does not report
its hibernations) is waited for at most 30 s; after that the caller gets
`ErrBusy`, "sandbox <id> is hibernating; retry in a minute", which
carries a retry time of 60 s (`apierr.RetryAfterOf`) that the tool routes
and the port door send as `Retry-After`, and a later call restores the
sandbox. Ensure starts at most one op of each kind per node per call,
and returns the error of an op that failed instead of trying again:
"<op> on node <n> failed: <description>". Every error of Ensure reaches
the client as `ensure sandbox: <error>`.

`Acquire` is Ensure and a **hold**: a row in `sandbox_holds` that keeps
the sandbox from being paused while a call or a forward runs, leased for
30 s and renewed every 10 s by its instance, taken under a lock that
excludes a pause's begin. Holds of processes started with `process_start`
last until the process ends or its timeout passes; a timeout of 0 holds
the sandbox until the process is stopped or found ended. An instance of
`ferun-ingress` holds the instances of public environments' idle
services it sends requests to with holds of kind `forward` and the
holder `ingress:<name>`, which it renews itself every 10 s through
`ferund` ([ingress.md](ingress.md#holds-and-the-idle-fence)).

### Placement

Gates, in order, each with the reason that the description and the
placement audit (the placement's activity row, with every node's
verdict) show: the node is `ready`; for a create of a row pinned to a
node (`pin_node`, [Environments](#instances-are-sandbox-rows)), that node
("pinned to node <n>: its volume is there"); not draining; not
forked; connected to this instance; no tombstone of this pod ID on it; not
avoided after a failed create (a pinned row never is); for a sandbox with
a UUID, no other sandbox with a UUID on it whose ID starts with the same 8
hex digits and may hold a TAP device (feosd names a UUID's TAP device
after them; a short ID names its own, and passes: [Sandbox
IDs](#sandbox-ids)); for a restore, the
checkpoint's object store; slots; CPU, `floor(cores × cpu_overcommit)`,
not gated when 0; memory, the total less the headroom; free memory, the
reported available less the headroom; disk, the available against
`--disk-budget`, plus the pod's own disk for a pod that has one
("disk gate (<n> GiB available, <m> GiB for the pod's disk and the
budget)"); and for such a pod the disks of their own size booked on the
node with its own within the node's disk total less `--disk-budget`
("disk booking gate (<booked>GiB+<pod>GiB of <capacity>GiB)"). A pod's
disk is thin and holds what it writes: one of the guest's 8 GiB books
nothing (the slots and the budget cover those, as before), one of its
own size (`resources.diskGib` of an environment's image service or job,
`sandboxes.disk_gib`, `0038`) books it whole, `bookings.disk_gib`, while
the pod runs, as its vCPUs and memory, whatever it wrote of it: the
gates err on the side of room. The booked disks are part of the score's
scarcest resource once any is booked, and of the nodes' view
(`diskBookedBytes`, `diskCapacityBytes`). The live gate sees what the
node holds now, its other pods' disks and diskd's chunk cache with it;
the booking gate the large disks' growth to come. The nodes that pass
rank, for a replica of an image service, by its **peers** first ([ADR
0018](../adr/0018-environments-and-deployments.md), "A service's
replicas go to different nodes"): fewer of the service's other
instances of the replica's template on the node, then fewer of another
template's (`store.Peers`). A peer is an `env_instances` row of the
same environment, kind `service` and object that is not `stopping`,
whose sandbox row names the node in a state other than `pending`,
`hibernated` and `lost`; a pod in its stop grace (`running`, the op
`stop`) is none, so a rollout's next replica may take the place it is
about to free. Then a hibernated sandbox prefers the node that holds
its record; then `binpack` takes the one whose scarcest resource has
the least free share, `spread` the most; ties by name. The peers rank
and never refuse: on one node, or with the others full or draining, a
replica goes beside the others. A sandbox, a project's job, an addon and
a job's run have no peers. The placement's audit gives each node's
peers as `instances` and `otherInstances`. The op's begin rechecks the
gates under the node's lock, so two instances placing at once never
overbook a node. Under the same lock it counts the replica's peers on
the node again (`peersCame`): replicas inserted together are placed at
once from snapshots that rank the same node first, and one that finds a
peer come since its snapshot tries its next candidate, and the node
again after all others, without the count. Nothing moves a running
replica for the spread.
Nothing fits: the sandbox stays, "no capacity (retryable): no feasible
node; n1: <reason>; ...". Slots (50), headroom (1 GiB) and overcommit (16)
are per node, set with `PATCH /api/v1/admin/nodes/{node}`.

### Images

A sandbox's image is resolved once, before its first create, to
`<registry>/<repository>@sha256:<digest>` (Docker Hub names normalised,
`linux/amd64` from an index, the registry's tokens for the create's
credentials or anonymous ones, a tag cache of 60 s per asker), and pinned
in the row: every retry and every later create sends the same digest, so
a moved tag never changes a sandbox. The project names the image, and the image names the
registry, so the resolver reaches registries as bindings reach servers:
over https only, without a proxy, and at IPv4 addresses outside the deny
set (`--deny-prefix`, by default the private, shared, link-local,
loopback, "this network", multicast and reserved ranges), judged on the
address it dials, for the registry, every redirect and the token realm
alike. Its errors
name the address refused, or that the registry is unreachable, never
what a dial found there.

**The question before a create** (ADR 0025). Every create of a new pod
(a pending sandbox's, whatever made it pending) asks the pinned image's
registry first, before placement: `HEAD /v2/<repository>/manifests/<digest>`
(a `GET` whose body must have the digest where `HEAD` is answered with
405), the Bearer challenge answered at its realm. A 200, whose
`Docker-Content-Digest` is the digest when it names one, is a yes and
the only answer that creates the pod. 401 and 403, a realm that refuses
a token, or a challenge for a login, fail the Ensure with
`model.ErrImageRefused` ("image …: the registry refused it"), 404 the
same ("… does not have it for this create"); no answer (unreachable, a
timeout of 30 s, 429, another status, another digest) fails it with
`model.ErrRegistryUnavailable`, retryable after 15 s. Either is the
sandbox's status description, and the sandbox stays pending. A resume,
a restore, a start and a repair ask nothing: they bring up a pod that
was created. The registry's token is kept per asker, registry and scope
until 10 s before its `expires_in` (60 s when it names none), and
nothing else is: questions of the same asker and image at once share
one request, on a context of their own. Tests and test clusters replace
the registries (`Engine.SetImageAccess`): their question is answered by
the replacement, and no pull token is asked for.

**Credentials** (ADR 0025). A sandbox's create may bring
`imageCredentials: {username, password}`, kept sealed under
`--secret-key-file`'s key in `sandbox_image_credentials` (AAD
`sandbox_image_credentials|<id>`), never in the sandbox's row and never
returned; `PUT …/image-credentials` replaces them and `DELETE` removes
them (204). Without the key, a create or `PUT` with credentials is 503;
half given, 400. An environment's image service or job names them in its
spec (`imageCredentials`, each field a string or `{secret}`); its
template keeps a secret by its name at version 0, which
`ResolveSecret` reads at its latest version that is not deleted when a
pod is created, so a rotated token reaches the next replica of an old
deployment; the template's hash takes them, so a change of which secret or
username replaces the pods. The engine resolves a tag, asks the
question and gets the guest's pull token with them: the realm gets them
as Basic authentication, and its token, asked for anew for every create
so that it lives the registry's whole life for the pull, goes beside the
pod's spec in `CreatePodRequest.pull_token` (and in a start's or
repair's `StartPodRequest`, asked for best-effort, since the disk has the
image unless its first pull did not end). A registry that asks a create
with credentials for Basic authentication is refused: its password would
enter the pod. The tag and token caches and shared questions know an
asker by an HMAC of its credentials under a key of the process.

**Baked images** (ADR 0025, `--image-bakes`). A create names, beside its
pod spec, the baked layers of its image that `image_bakes` holds, the
newest first, at most 16, and lets the node bake the image
(`CreatePodRequest.image_layers`); the key is the pinned image, registry,
repository and manifest digest, never a digest alone. feosd starts the
new pod's disk on the first layer made for its guest and blank data
volume that the object store has, or bakes the image at the pod's bake
point ([node.md](node.md#a-pod)) and names the layer in the pod's record
(`PodInfo.baked`) once the store has it. Every observation of a pod
(`getPod`) records a bake it names in `image_bakes`, once per instance
and layer; a layer the store lost is passed over by the nodes, and the
next bake of the image is a row of its own. Nothing collects layers or
rows yet.

### Sync and reconcile

- **Sync** applies one pod's state to its row, after a pod event or when
  a caller found the pod not where or not as expected. A pod found
  suspended under a row that was not `paused`, as one that feosd
  suspended after a pause gave up on it (feosd's suspend outlives its
  call, and a pod follows its microVM into suspended:
  [node.md](node.md#a-pod)), becomes `paused` from now (`paused_at`),
  not since an earlier pause, so that hibernate-after counts from here. While an op runs,
  the sync is deferred until it ends, never dropped. It reads the pod on
  the row's node and applies it under the row's lock, if nothing changed
  in between. An instance not connected to the node hands the sandbox to
  one that is, through a reconcile request.
- **Reconcile** applies a node's whole inventory: it takes a snapshot of
  the node's rows first, then lists the pods, and acts only on rows that
  did not change since the snapshot. A pod of ferund's without a row, or
  whose row is elsewhere or of another incarnation, gets a tombstone. A
  row whose pod is listed takes its state, including a `hibernated` or
  `lost` row whose node came back with the pod: the pod is adopted and
  booked again. A row whose pod is missing becomes what a sync makes of
  not found.

### Tombstones

Every decision that a pod is to go writes a tombstone (pod, node,
incarnation) in the deciding transaction: a delete, a restore elsewhere,
a stale record, an orphan, a fenced-out op. The tombstone is processed by
an instance connected to the node: it reads the pod and deletes it only
when its incarnation is the tombstone's (or it has none), and drops the
tombstone only after the node answered. Processing always runs detached,
like an op's calls. Its `DeletePod` has feosd's suspend budget, 30 s,
2 min, the pod's stop grace (`stop_grace_seconds` of the spec the node
holds: 660 s for an image service's instance, 0 for every other pod,
whose 10 s the 2 min cover) and 4 s/GiB as its deadline: feosd's delete
waits for the pod's lock, which a suspend (an idle pause of a sandbox
deleted meanwhile) holds up to that budget, lets the pod's containers
exit after SIGTERM, and runs the delete to its end once it has the
lock, whatever its caller does. The leader's loop skips a tombstone this
instance processes already and waits for one it starts for 2 min at
most, so that a delete in its grace holds no pass. While a tombstone exists, placement puts no pod of
that ID on that node. Tombstones of removed nodes are dropped.

### Policies

The down sweep marks the sandboxes of down and removed nodes `unknown`,
leaving those with an op in flight to the op. After `--lost-grace` they
become `hibernated` (with a checkpoint, restored elsewhere on the next
use), `lost` (their pod was seen there), or `pending` without a node when
their pod was never seen there, as after a first create whose outcome
the node took down with it: nothing ran, so nothing is lost, and the
next use creates the sandbox. No tombstone is written, since the pod may
still run: a returning node's pod is adopted, or tombstoned by reconcile
when its sandbox is pending or placed elsewhere by then. Idle pause,
hibernate-after, drain and repair begin ops as their triggers. The idle
pause, and its begin's recheck, leave out a public environment's service
instance while an ingress instance that is joined, has an address and
has not left was last seen between 45 s and 15 minutes ago: it may be
cut off from `ferund`, its holds lapsed, and still serve the service
(the [idle fence](ingress.md#the-idle-fence)). A drain
hibernates what is paused, and pauses and hibernates what runs without
execs; a forward does not keep a sandbox, since the port door closes its
upgraded connections, a preview's WebSocket among them, once the sandbox
leaves running, and their clients reconnect to where it runs next. A call
for a sandbox on a draining node starts nothing there: it waits until the
sandbox has moved. After `--drain-timeout`, minutes after the drain's
start, the execs that still run are cancelled and the rest moves
regardless. A sandbox that ran is restored on another node as soon as its
hibernation is done, where the calls that waited go on; without room
elsewhere it stays hibernated until its next use. A resume never abandons
a drain's hibernation. A node without an object store cannot be drained.

An idle pause that leaves the pod running, and a hibernate-after that
leaves it suspended, back their own policy off, so that a node that
cannot write a snapshot, or an object store that refuses uploads, is not
asked again on every pass: the row names the policy (`policy_failed`),
and that policy's loop, and the recheck of its begin, begin no op for the
sandbox before `policy_not_before`, 30 s after the first failure and
doubling per consecutive one of the same policy up to 30 min. The other
policy is not held back: a sandbox whose hibernation failed, resumed
since, is paused when it idles, and its idle pause's failures count from
one. A pause that ends paused and a hibernation that ends hibernated,
whatever began them, and a move to another node clear the backoff. Drain
and repair do not back off.

### Delete

`DELETE /api/v1/sandboxes/{id}` removes the row in one transaction, with
a tombstone for every node a pod of this incarnation may be on (one that a
live op may still create waits for the op's deadline), and its tokens,
holds, watches, bindings and booking with it. An op in flight is fenced
out when it finishes. A row under the same ID later (a drawn ID of a
deleted sandbox) is a new incarnation, which placement keeps off a node
until that node's tombstone is done.

## Front doors

### REST

The routes, bodies, status codes and texts are the sandbox system's;
`go/internal/api` holds the route table, with each route's auth class:

| Class | Routes | Credential |
|---|---|---|
| admin | `/api/v1/admin/…` | an operator's UI session (cookie), or Basic with `--admin-users`; an integration is never an operator |
| person | `POST /api/v1/projects`, `GET /api/v1/invitations/{token}`, `POST /api/v1/invitations/{token}/accept`, `/api/v1/accounts[/…]` ([Accounts](#accounts)), `GET /api/v1/integrations` | a signed-in person's session (an operator's too) with the CSRF rules of a session, in no project; else 401 "sign-in required"; an integration's bearer (a JWT) is 403 `integration_refused` |
| project | `/api/v1/sandboxes`, `/api/v1/sandboxes/{id}` (create, list, get, delete, pause, resume, tokens, access), `/api/v1/tools`, `/api/v1/environments[/…]` but the route door, `/api/v1/domains[/…]`, `/api/v1/jobs[/…]`, `/api/v1/providers[/…]`, `/api/v1/project[/…]` (the project's deletion, leave, members, invitations, tokens, integrations' grants, the account, the move) | a project's token; an integration's access token naming the project in `FeRun-Project`, and maybe a person in `FeRun-Person` ([Integrations](#integrations)); or a person's session naming its project in `FeRun-Project`; with the role and scope each route states ([Who acts in a project](#who-acts-in-a-project)) |
| provider | `POST /api/v1/challenges/open`, `…/accept`, `…/reject`, `GET /api/v1/visits/{visit}` ([Visitors](#visitors)) | a bearer `feos-auth-…` is a service token of kind `auth` (else 401 "unknown service token"); an integration's bearer is 403 `integration_refused` (ADR 0056 sets it aside as a provider of visitors); any other credential is a project principal as in the project class, with its CSRF rules. None: 401 `{"error": "provider credential required"}` with `WWW-Authenticate: Bearer realm="ferun"`. The visits service decides who may, after opening the challenge or reading the visit |
| auth | `POST /api/v1/visits/end`, `GET /api/v1/oidc-providers/{project}/{provider}` ([Visitors](#visitors)) | `ferun-auth`'s service token of kind `auth` alone; else 401 `{"error": "ferun-auth token required"}` with `WWW-Authenticate: Bearer realm="ferun"` |
| sandbox | `/api/v1/sandboxes/{id}/…`: exec, files, dirs, search, fetch, processes, calls, watches, bindings | the sandbox's own token |
| mcp | `/mcp` | the sandbox's token, with the door's own answers |
| forward | `/fwd/…`, `/api/v1/sandboxes/{id}/ports/…` | the sandbox's token in `Authorization` alone ([ports](#ports)) |
| route | `/api/v1/environments/{env}/http/…` | a route token of the environment ([the route door](#the-route-door)) |
| service | `POST /api/v1/service-certificates` | a service token of kind `sink` ([The sink](#the-sink)) |
| public | `/healthz`, `/readyz`, `/auth/…`, the UI, `GET /api/v1/visit-keys` ([Visitors](#visitors)) | none; `GET /auth/me` answers by whatever credential comes ([Who asks](#who-asks)) |

A project's token is not accepted on a sandbox route, not even for its own
sandbox (the forward class answers it 401 "forwarding needs a sandbox
token", [ports](#ports)); whoever names what they may not see gets the
answer of an absent thing, 404. Every unknown route under `/api/` is 404
`{"error": "no such route: METHOD PATH"}`, never 405. A sandbox ID in a
path is a short ID or a UUID, either case ([Sandbox IDs](#sandbox-ids));
anything else is 400 "sandboxId must be a sandbox ID: 11 characters of
lowercase Crockford base32, the first a letter, or a UUID". `POST
/api/v1/sandboxes` takes `environment` (required), `reaches`, `egress`,
`image`, `vcpus`, `memoryMib`, `imageCredentials` ([Images](#images)),
`credentials` ([Sandboxes and jobs in an
environment](#sandboxes-and-jobs-in-an-environment)), `workdir`
([Tools and MCP](#tools-and-mcp); 400 "workdir must be an absolute, clean
path of at most 1024 bytes, like /workspace/app; left out: the root")
and `expiresAfterIdle` ([Expiry](#expiry); 400 for anything but
`<n>d`, `<n>h` of at least an hour, or `never`),
and no `sandboxId`: one that is neither absent, null nor `""` is 400
"sandboxId is not accepted: ferund mints a sandbox's ID; leave it out
and keep status.sandboxId of the answer". Every create makes a new
sandbox, 201 `{status, token, created: true}`, the ID ferund minted in
`status.sandboxId`; it is not idempotent, so a client keeps the ID before
it relies on the sandbox. The admin API has projects, each with `sandboxCount` (its
sandboxes, without its environments' instances), `environmentCount` (its
environments not being deleted) and its tokens (hashed, shown once),
nodes (with their connections to the serving instance, certificates,
drain, removal and capacity settings), join tokens, service tokens (list and revoke, [The sink](#the-sink)), integrations ([Integrations](#integrations)), accounts and the projects' moves ([Accounts](#accounts)), people, instances and the leader, and the
activity of a sandbox or a node, with gaps and traffic records, whole
and a deleted sandbox's too. A project reads its own sandbox's on `GET
/api/v1/sandboxes/{id}/activity` (read on its environment, [ADR
0031](../adr/0031-people-in-ferun.md)), with the same parameters and
answer but without the fleet's part: a `placement` row's detail has no
`candidates`, and `overbooked` rows are left out; an operator's session
gets it whole there too. `GET
/api/v1/admin/nodes` answers the nodes and `defaults`, the serving
instance's settings that the UI explains the fleet with:
`telemetryIntervalSeconds`, `nodeTtlSeconds`, `lostGraceSeconds` and
`drainTimeoutSeconds` (its timings, in seconds), `defaultVcpus`,
`defaultMemoryMib` and `defaultImage` (what a sandbox created without
them gets), and `minVcpus`, `maxVcpus`, `minMemoryMib` and
`maxMemoryMib` (the bounds a create accepts). An undrain clears the text
the drain loop left in the node's status description ("draining: …",
"drained", "cannot drain: …"); another writer's text stays. Deleting
a project deletes its tokens at once, then its sandboxes in batches as a
sandbox delete does, and its environments with their addons' data
(`env-delete`); the leader finishes what a request did not. An operator's
`DELETE /api/v1/admin/projects/{project}` and a project admin's `DELETE
/api/v1/project` ([Members, invitations and
tokens](#members-invitations-and-tokens)) take that one path.
`/readyz` fails while the instance stops, and after its start until it is
connected to every ready node that reported since, at most 30 s, so that a
rolling deploy sends no requests to an instance no node has dialled yet.

### Human sign-in

The sign-in screen asks for the person's e-mail address first and sends it on: `/auth/login?login_hint=<address>` passes it, trimmed and lowercased (nothing for what is not an address), to the provider as OpenID Connect's `login_hint`, which picks the company's sign-in or the password; the browser remembers the address (`ferun-email`). People sign in to the UI and the API with OIDC (`--oidc-issuer`):
FeCode, FeRun and FeChat share one provider, and whom it lets in, and to
which products, is its decision (FeCode's ADR 0020). ferund is a confidential
client (`client_secret_basic`), with the authorization code flow, PKCE,
`state` and `nonce`; the ID token's signature (RS256, ES256 or EdDSA, from
the provider's keys) and claims are checked with the standard library.
The keys are fetched again on an unknown key ID, at most once a minute,
counting the first fetch. Everyone the provider lets in is a person, a
row of `people` keyed by the issuer and the `sub` with an ID of
ferund's, its e-mail address and name the last sign-in's (for display
only), and gets a session in the database, so that a sign-in begun on
one instance completes on another and a sign-out ends it everywhere. A
person whose `groups` claim holds `--oidc-admin-group` is an operator:
the session is marked `admin`, and only such a session reaches the admin
routes (anyone else's is 403 "operators only"). A person an operator
disabled (`people.disabled_at`) gets a page "Your account … is disabled
in FeRun" and no session, and their sessions resolve no more at once.
The session keeps the ID token's `sid`. `GET /auth/me` answers who is
signed in, and with what roles ([Who asks](#who-asks)).

`POST /auth/backchannel-logout` is the provider's back-channel logout
(OpenID Connect Back-Channel Logout 1.0), the URI of ferund's client: the
form's `logout_token` is checked as the ID token is (the provider's keys,
`iss` exactly the issuer, `aud` holding the client ID) and further
needs an `iat` of the last ten minutes, an unexpired `exp` when it has
one, `events` with `http://schemas.openid.net/event/backchannel-logout`
as an object, no `nonce`, and a `sid`. It ends every session with that
`sid` (and that `sub`, when the token names one) on every instance, as
their rows go, and answers 200; a token that does not verify is 400
`{"error": "invalid_request", "error_description"}`; both `Cache-Control:
no-store`. A sign-out ends sessions only: tokens live on. The session's
cookie is `__Host-ferun_session` (`auth.SessionCookie`): HttpOnly,
SameSite=Lax, Secure whatever the public URL (browsers take it from
`http://localhost` too), `Path=/`, no `Domain`, so that no app of a
project in a zone below ferund's host (`apps.run.<domain>`) can set one
the browser sends to ferund. Its name before, `ferun_session`, is read
too for one release (sessions of the release before survive its
rollout; a sign-in or sign-out clears it), and ferund and the sink pass
a session on under both names, so that a peer of the release before
finds it; the release after drops the old name. A request with
the session cookie that changes something must carry `X-Requested-With:
ferun` and, with an `Origin`, the public URL's; ferund sends no CORS
headers. Basic credentials, when present, are checked first, and a
request with them that changes something is refused, 403 "cross-origin
request refused", when the browser marks it as another origin's
(net/http's `CrossOriginProtection`): a `Sec-Fetch-Site` other than
`same-origin` or `none`, or without one an `Origin` that is neither the
`Host`'s nor the public URL's. A browser keeps the credentials typed
into its own dialog and would send them with another site's form; `curl
-u` sends neither header, and the UI's requests are same-origin. Without
OIDC and `--admin-users`, the admin routes answer 503. An admin route's
401 carries `WWW-Authenticate: Basic`, which makes a browser show its
login dialog, only with `--admin-users` and only to a request without
`X-Requested-With: ferun`: the UI sends that header on every request and
shows its own sign-in screen on a 401, so a session that expired does
not bring up the browser's dialog over it.

### Who acts in a project

FeRun has three levels. An **account** (ADR 0059) says whom a project's
use is charged to; it gives no role in its projects and is in no name
([Accounts](#accounts)). A **project** is the border: its environments,
sandboxes, jobs, domains, providers, limits, tokens and grants are its
own, and whoever names what is not theirs gets the answer of an absent
thing. An **environment** is where things run; a grant may be on it
alone.

A project-class request has one **principal** (`auth.Principal`):

- a **person**, by their session (the cookie, the project in
  `FeRun-Project`); an operator's session is `admin` in every project;
- a **project token**, a bearer of 64 hex digits, a principal of its own
  project alone;
- an **integration** (ADR 0056), a bearer that is a JWT (exactly two
  dots), the shared provider's access token for this API, naming the
  project in `FeRun-Project` and, when it acts for a person, that
  person's subject in `FeRun-Person` ([Integrations](#integrations)).

On the few routes that state a scope, a **person** also comes by their
own access token, which a registered integration's app got with their
sign-in ([A person through an app](#integrations)): the principal is the
person, with their own grants.

Only an integration sends `FeRun-Person`: from a session or a project
token it is 400 `{"error": "only an integration names a person", "code":
"person_header_refused"}` on the project, person and admin classes (with
Basic credentials there too) and on `/auth/me`, so that a caller
expecting the narrowing never gets a wider answer.

**The effective role** is one function (`auth.Project`), which every
route need, every handler's check and `/auth/me` use, so that the answer
and the check cannot differ. A side's role on environment *e*, with
project grant *G* and grant *g(e)* there, is the higher of *g(e)* and
what *G* counts for there: *G* itself while *e* is not protected, and on
a protected environment `admin` as `admin` and `read` or `write` as
`read` ([Protected environments](#protected-environments)). Then:

| Principal | On the project | On environment *e* | A plan against *e* |
|---|---|---|---|
| a person | their project grant | their side's role | the higher of both grants, protection aside |
| an operator's session | `admin` | `admin` | allowed |
| a project token | its own grant and its grants rows | its side's role | as a person's |
| an integration alone | its project grant | its side's role, and `read` at most on a protected *e* | as a person's |
| an integration naming person P | the lower of its and P's project grant | the lower of its side's and P's side's role | the lower of both sides', protection aside |

The named person's grants are their own: an operator's
everywhere-`admin` belongs to a session and never comes through an
integration. A project is the principal's to see when it holds a role on
it, or on one of its environments; else it is 404 "no such project",
whether it does not exist, the integration is disabled, or the person
named is unknown, disabled or without a role there. An environment it
holds no role on is 404 "no such environment". Deleting and renaming an
environment need `admin` on it, or `write` on the project while it is
not protected (`auth.Project.MayDelete`). Deleting the project
(`auth.Project.MayDeleteProject`) needs the effective `admin` on the
project, from a person's session, an operator's, or an integration that
names a person (both sides `admin`); never from a project token or an
integration that names nobody; and `MayDelete` on each of its
environments not being deleted already, a protected one too, since the
project's deletion deletes them all.

#### Who asks

`GET /auth/me` (public class) answers by the credential, `FeRun-Project`
ignored, with a `kind` and the projects the caller reaches, each with
its effective roles by the one function: `{kind, …, projects:
[{project, createdAt, role, account?, integrationRole?, personRole?,
delete, environments: [{id, name, role, integrationRole?, personRole?,
protected, plan, delete}]}], accounts}`, projects and environments by
name. `createdAt` is when the project was made: a deleted project's name
made again is another project, and a caller that keeps something per
project (FeCode its repository and transcripts) tells them apart by it,
never by the name alone. `role` is the
effective role (`""` on a project where only environment grants count),
`plan` whether the caller may plan against the environment (`write` were
it not protected), `delete` whether it may delete and rename it; a
project's `delete` whether it may delete the project (`DELETE
/api/v1/project`, `MayDeleteProject`): true for its admin and an
operator, for an integration only with a person named who is its admin
and its own grant `admin`, never for a project token. An
environment the caller does not read is left out, a project it does not
see too. The kinds:

- `session`: `sub`, `person`, `email`, `name`, `username`, `picture`,
  `admin` (an operator), `method` `oidc`; each project with its
  `account` ([Accounts](#accounts)), and `accounts`, those the person may
  put projects on or read. An operator's are every live project and
  every environment as `admin`, `plan` and `delete` true, and each
  project's `delete` true.
- `basic`: `username`, `admin: true`, `method: basic`, no projects.
- `person`: a person's access token with `ferun:projects` ([A person
  through an app](#integrations)): `sub`, `person`, `email`, `name`,
  `integration: {name, title, url}` (the app's), the person's projects
  with their `account` and with `integrationRole`, the app's
  integration's own role on the project (`""`: not let in), and
  `accounts`, those the person may put projects on. Never `admin`: an
  operator is one by their session alone.
- `token`: `token: {label, role, environment}` (the token's own grant;
  `environment` `""` on the whole project) and its project.
- `integration`: `integration: {name, title, url, disabled}`; with
  `FeRun-Person`, `named: {sub, known, person?, email?, name?}`. Each
  project and environment also says `integrationRole`, the
  integration's own role (without the cap of acting alone), and, with a
  person, `personRole`, the person's. The projects are those that grant
  the integration, with a person those where both hold a grant and the
  project is visible; a disabled integration, and a person FeRun does not
  know or who is disabled (`known: false`), reach none (200, `projects:
  []`); a disabled integration is told `named: {sub, known: false}`
  alone, whoever the person is.

`projects` and `accounts` are never null; `accounts` is `[]` but for a
session. The answer's Go types are the module's `api.Me` and its parts.

### People and grants

ADR 0031 gives the projects members. A **grant** (`grants`) gives a
principal a role in a scope: the principal is a person (`person_id`), a
project token (`token_hash`) or an integration (`integration_id`),
exactly one (`grants_one_principal`); the scope is the project
(`environment_id` NULL) or one environment of it; the role is `read`,
`write` or `admin`, each including the one before. A principal holds at
most one grant per scope (an integration's by an index of its own,
`grants_integration_scope`); its role on an environment is the effective
role above, its role on the project its project grant. A grant on an
environment goes with the environment, every grant with its project,
person, token or integration. A project token's own grant is
on its row, minted with it (`project_tokens.role`, `environment_id`):
every token made before `0027`, and every token made without a role, is
`admin` on its project, so FeCode and FeChat go on unchanged; a token's
grants rows add to it. `invitations` hold single-use links with a role
and a scope (their secret hashed, `used_by` and `used_at` once taken).
`projects` carry their `zone` (NULL: the apps zone; the project zone's
name for a project a person makes while there is one,
`model.Zones.ForNewProject` and `store.MakeProject`; [Public
environments](#public-environments)), the person who made
them (`made_by`, NULL for an operator's) and their limits
(`limit_sandboxes`, `limit_environments`, `limit_running_jobs`,
`limit_vcpus`, `limit_memory_mib`; NULL: none). A person is never
deleted; `disabled_at` ends their sessions and every grant's effect, the
grants kept.

**The project class takes a principal.** A bearer of a project token is
its project's: a `FeRun-Project` header that names another is 404 "no
such project". A bearer that is a JWT is an integration's, which must
name its project (400 "an integration names its project in the
FeRun-Project header" without it; [Integrations](#integrations)).
Without a bearer, a person's session cookie acts in the
project its `FeRun-Project` names (400 "a session names its project in the
FeRun-Project header" without it), with the CSRF rules of an operator's
session (`X-Requested-With: ferun` on a change, an `Origin` the public
URL's); a project where the person holds no grant is 404 "no such
project", and an operator's session holds `admin` in every project,
recorded as the operator's own. A session of a version before people
(no person) and an unknown cookie are 401 "project bearer required", as
no credential is. The principal carries the project's protected
environments. Every project-class route states its need at the route
in the route table (`go/internal/api`), as `need.String()` prints it,
and `TestRouteNeeds` holds the list:

| Need | Routes |
|---|---|
| member (any grant; the answer filtered) | `GET /api/v1/environments` (the environments it reads), `GET /api/v1/addons`, `GET /api/v1/sandboxes` and `GET /api/v1/jobs` (those of the environments it reads; `?environment=` one of them, else 404), `GET /api/v1/domains`, `GET /api/v1/domains/{id}` (read on the project, or on the environment a domain is bound to; else 404 "no such domain"), `GET /api/v1/providers`, `GET /api/v1/providers/{provider}` (an environment's admin chooses among them), `GET /api/v1/project`, `GET /api/v1/project/quota`, `GET /api/v1/project/members` (the grants on environments it reads), `POST /api/v1/project/leave` |
| member, no integration | `GET /api/v1/project/invitations` (those of the scopes it is admin of), `GET /api/v1/project/account` |
| read on the project | `GET /api/v1/tools`, `POST /api/v1/environments/plan` |
| write on the project | the preflights, `POST /api/v1/environments`, `…/{env}/clone` (one that copies a secret or a credential needs `write` on the source environment too, which the handler checks) |
| read on the sandbox's environment (ADR 0035) | a sandbox's get, tokens, access, activity, credentials, secrets |
| write on the sandbox's environment | a sandbox's delete, pause, resume, reaches, image credentials, tokens, credentials, secrets |
| write on the environment the body names, which the handler checks | a sandbox's create, a project job's create |
| read on the job's environment | a project job's get and logs |
| write on the job's environment | a project job's cancel and delete |
| admin on the project | a domain's claim, check and deletion; an access provider's `PUT` and `DELETE /api/v1/providers/{provider}` |
| admin on the project, no integration | the project's tokens (`GET`, `POST /api/v1/project/tokens`, `DELETE …/{hash}`), the move (`POST /api/v1/project/move`) |
| admin on the project and the deletion of each of its environments, which the handler checks (`MayDeleteProject`) | the project's deletion (`DELETE /api/v1/project`) |
| read on the environment | `GET …/{env}`, its deployments, logs, tags, secrets (names and versions), credentials, incidents, access logs, traffic, its bindings' use, its workloads' identities |
| write on the environment | apply, revert, objects, tags, secrets' values, credentials, restarts, runs of its jobs, a binding's and a secret's check, its route tokens (ADR 0056: route tokens are `write`'s) |
| write on the environment, protection aside | `POST …/{env}/plan` ([Protected environments](#protected-environments)) |
| admin of the scope the request names (the project, or an environment), which the handler checks, no integration | a member's grant (`PUT`, `DELETE /api/v1/project/members/{person}/grants`), a token's grant (`PUT`, `DELETE /api/v1/project/tokens/{hash}/grants`), an integration's grant (`PUT /api/v1/project/integrations/{integration}/grants`), an invitation's create and revocation (`POST /api/v1/project/invitations`, `DELETE …/{id}`) |
| admin of the scope, or the integration itself | `DELETE /api/v1/project/integrations/{integration}/grants` |
| admin on the environment | `public`, its access (who it admits) and the host label, `PUT …/{env}/protected`, `GET …/{env}/principals`; a domain's binding and unbinding (admin on the environment it leaves and on the one it joins, which the handler checks) |
| admin on the environment, or write on the project unless it is protected | `PATCH …/{env}`, `DELETE …/{env}` |

"no integration" is checked first, before any role: an integration gets
403 `{"error": "an integration changes no principal of a project",
"code": "integration_refused"}` whatever it holds. On an environment the
effective role counts; the environment is resolved only when the
project role does not decide (no protected environment in the project,
or a principal whose project grant covers it either way), and the one
resolved goes with the request, so that the handler acts on the
environment that was checked. An environment it holds no role on is
404 "no such environment", as an absent one. A principal that sees what
it names but lacks the role is 403 `{"error": "this needs the role <role>
on the <project|environment>", "code": "role_required", "role",
"scope"}` (`scope` `account` on the accounts' routes, [Accounts](#accounts)). A
sandbox or a project's job in an environment the principal may not read
is absent as an unknown one (404 "unknown sandbox <id>", "no such job").
Services of runtime `attached` need write on the environment alone: they
run in a sandbox of the environment (ADR 0035), which ADR 0031's project
grant no longer guards. Callers inside ferund carry no principal and are
not checked. The admin API mints
project tokens with `{label, role, environment}` (role `admin` by
default, the environment by ID or name), and lists them with `role`,
`environment` and `madeBy`. Sandbox tokens and `/mcp` are untouched: a
sandbox token is its sandbox's, and the door's answers are as before.
ferund's own reads of the sink on a request's behalf (logs, traffic,
access logs, the bindings' use) pass its credentials on
(`auth.Project.PassOn`): a token as it came; a session's cookie and
`FeRun-Project`; an integration's bearer with `FeRun-Project` and the
person it names in `FeRun-Person`. No service credential reads the sink
for a project.

### Integrations

An **integration** (ADR 0056, `0042_integrations.sql`) is software in
front of FeRun that works in many projects, as FeCode does: a principal
of its own, registered once by an operator, that reaches a project only
by the grants its admins give it, with the roles people have. It makes
no project itself and deletes one only for a person it names who is the
project's admin, as `admin` itself (`DELETE /api/v1/project`), and it
never decides who else acts.

**Registration** is the operators' (admin class), each answering
503 `integrations_unavailable` without `--oidc-issuer`:

| Route | What |
|---|---|
| `GET /api/v1/admin/integrations` | every integration: `{name, title, url, issuer, subject, disabled, disabledAt?, createdAt, updatedAt, lastSeen?, madeBy, projects}`, `projects` the number that grant it |
| `PUT /api/v1/admin/integrations/{integration}` `{title, url, issuer?, subject}` | 201 made, 200 changed. The name `^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`, `url` empty or `https://`, `subject` 1 to 255 characters (each else 400); `issuer` is `--oidc-issuer` when left out, any other 422 `issuer_refused`; a subject another integration holds 409 `subject_taken` |
| `POST …/{integration}/disable`, `…/enable` | `{name, disabled}`: a disabled one signs in and reaches no project; its grants stay, so enabling restores them |
| `DELETE …/{integration}` | `{deleted: true}`: its grants and the route and sandbox tokens it minted go with it (cascade); what it made stays the projects' |

Each change is an activity row (`integration_registered`, `_changed`,
`_disabled`, `_enabled`, `_removed`). `GET /api/v1/integrations` (person
class) lists the enabled ones, `{integrations: [{name, title, url}]}`,
which a project's admin picks from.

**Sign-in.** The integration gets an access token for itself at the
shared provider (the client credentials grant, the audience
`--api-audience`) and sends it as its bearer. ferund verifies it with
the keys it reads for ID tokens (`oidc.VerifyAccessToken`): RS256, ES256
or EdDSA, never `none` or a `crit` header; `iss` exactly
`--oidc-issuer`; `aud` holding `--api-audience`; `exp` present and not
past, `iat` present and not ahead, `nbf` not ahead (60 s of skew each);
a `sub` and a `client_id` that are equal, so that a person's access
token is never taken for an integration's. Then the integration of
(`issuer`, `sub`) is looked up. A token that fails is 401 `{"error":
"bearer refused", "code": "token_refused"}` (the reason to the log
only), a verified one of no registered integration 401
`unknown_integration`, both with `WWW-Authenticate: Bearer
realm="ferun"`; when the provider's keys cannot be read, 502
`provider_unreachable`. A failed discovery or key fetch is kept 5 s
before the provider is asked again. Without `--oidc-issuer` every JWT
bearer is 401 `token_refused`. Its `last_seen` is touched at most once a
minute.

**A call names its person.** With `FeRun-Person: <subject>` (1 to 255
printable ASCII characters, else 400 `person_header_refused`), the
subject at the integration's issuer, the call is made for that person,
who must be known, not disabled and hold a grant in the project, and
does what both may do: the lower of the two roles decides ([Who acts in
a project](#who-acts-in-a-project)). Without it the call is the
integration's own, and on a protected environment it reads at most. Its
rows record `integration:<id>/person:<id>` or `integration:<id>`.

**A person through an app.** A bearer whose `client_id` is not its `sub`
is a person's access token, which an integration's app got with their
sign-in (the authorization code grant). It opens only the routes that
state a scope (`need.app`, and `personVia` in the person class), one of
which must be among its scopes (`scp`, or `scope`); on every other route
it is refused as before (401 `token_refused`, on the person class 403
`integration_refused`):

| Scope | Routes |
|---|---|
| `ferun:projects` | `POST /api/v1/projects`, `GET /auth/me`, `PUT /api/v1/project/integrations/{integration}/grants` for the app's own integration alone |
| `ferun:members` | `PUT`, `DELETE /api/v1/project/members/{person}/grants`, `GET`, `POST /api/v1/project/invitations`, `DELETE /api/v1/project/invitations/{id}`, `POST /api/v1/project/leave` |

ferund verifies it as an integration's (`oidc.VerifyPersonToken`), finds
the integration of (`iss`, `client_id`) and the person of (`iss`,
`sub`), and the call is the person's with their own grants
(`auth.Principal.Via` is the integration). In the project class the
project is named in `FeRun-Project` and must have given the integration a
grant, else 404 "no such project"; the route that gives it one is the
exception. Refusals: 401 `unknown_integration` for a client that is
none; 403 `scope_required`; 403 `app_refused` for a disabled integration
and for a grant to another one; 403 `person_unknown` for a person FeRun
does not know or who is disabled (it records nobody, ADR 0067);
`FeRun-Person` beside it 400 `person_header_refused`. It never has an
operator's rights.

**It acts and never decides who acts.** Whatever its role, it is refused
(403 `integration_refused`) on the routes that change or show the
principals of a project: members' grants, invitations, project tokens
and their grants, an integration's grant, the project's account and its
move; on the person class (it makes no project, joins no account) and
the provider class. It may read the members, give up its own grants
(`DELETE /api/v1/project/integrations/<itself>/grants`, any other
integration's is 403) or leave (`POST /api/v1/project/leave` drops every
grant it holds there), naming nobody or a person who is `admin` of that
scope (of the project, to leave): a reader takes no admin's integration
out through it; its `admin` grant does not count as a project's
admin for the rule that a project keeps one. Everything else of the
project class it does within its role: environments, deployments,
secrets, domains and providers with `admin`, publishing with `admin` on
the environment.

**Tokens it mints.** A route token or a sandbox token minted by an
integration (with or without a person) records it
(`env_route_tokens.integration_id`, `sandbox_tokens.integration_id`) and
is good only while the integration is enabled and holds `write` on the
token's environment by its own grants, protection counted but without
the cap of acting alone; the resolving SQL checks it on every request,
and a token that fails is answered as an unknown one. The route door
refuses to pass an integration's JWT (one whose `iss` and `sub` name a
registered integration), a project token or any sandbox token on to the
upstream ([The route door](#the-route-door)).

A project's admin grants it with `PUT
/api/v1/project/integrations/{integration}/grants {role, environment?}`
(`{integration, role, environment}`, a disabled integration too, whose
grant takes effect once it is enabled; unknown 404 "no such
integration"), and removes a grant with `DELETE
…/grants[?environment=…]` (`{deleted}`). `GET /api/v1/project/members`
lists the integrations beside the people. The sink takes an
integration's bearer with both headers as ferund does ([sink.md](sink.md)).

### Protected environments

An environment is **protected** (ADR 0060, `environments.protected`,
false by default) or not. On a protected environment a project grant of
`read` or `write` counts as `read`, and `admin` as `admin`; a grant on
the environment counts as itself. So a project's writers read it, and
changing it takes a grant on it or `admin` on the project. A plan against
it is not held back (`write environment, protection aside`: whoever
would write it were it not protected plans), deleting and renaming it
need `admin` on it, and an integration that names nobody reads it
whatever it holds ([Who acts in a project](#who-acts-in-a-project)).
Every environment answer carries `protected`; a clone starts
unprotected, and a clone that copies a secret or a credential needs
`write` on its source.

`PUT /api/v1/environments/{env}/protected {protected}` (admin on the
environment; `protected` is required, else 400; 409 while it is being
deleted) answers `{id, name, protected, changed}` and records
`environment_protected` or `environment_unprotected` when it changed.
An integration alone with `admin` on the project may protect an
unprotected environment, which it is admin of, but lift no protection:
on a protected one it reads. `GET …/{env}/principals` (admin on the
environment) names who changes it by a project grant today, the dialog's
list: every principal with a grant in the project, people not disabled,
project tokens and integrations, `{kind, id, label, projectRole,
environmentRole, losesWrite}`, the roles their grants (not effective
roles), `id` the person's ID, the token's hash, or the integration's
name, and `losesWrite` for a project grant of `write` without `write` or
`admin` on the environment: those who read it once it is protected (an
integration is not told the project tokens). A project token with
`write` on the project stops deploying to it until it holds a grant on
it (`PUT /api/v1/project/tokens/{hash}/grants`, listed with the token by
`GET /api/v1/project/tokens` as `grants`). Sandbox and route tokens
minted there by a project grant of `write` stop too: resolving a token
no integration minted checks, on a protected environment, that its
minter (`made_by`) holds `write` on it or `admin` on the project, or is
an operator by Basic; lifted, they work again. Deleting a domain bound
to it needs `admin` on it, as unbinding does.

### Members, invitations and tokens

**A person makes a project**: `POST /api/v1/projects {name, account?}`
(class person) makes it under today's name rule on the account named
(`""` or none: `default`), with `made_by` the person, and gives them
`admin` on it; the answer is `{name, createdAt, role, limits, account:
{name, title}}`, no token (the session acts). Through an integration's
app ([Integrations](#integrations)) the body may hold `integrationRole`
(`read`, `write` or `admin`): the integration gets that grant on the
project in the same transaction; from a session it is 400. The person must be allowed
to put projects on the account ([Accounts](#accounts)): one they may not
use is 404 "no such account", a closed one 409 `account_closed`; with
`--project-creation operators`, `default` without a row of it is 403 "on
this platform only operators make projects". `--projects-per-person`
bounds the projects a person made that are not being deleted, on every
account, under a lock of the person's row so that concurrent
creates do not pass it (422 `quota_exceeded`, `resource` `projects`);
operators are not bound. `project_created` records the account. Names the platform keeps are 422
`reserved_name`: `operator`, `admin`, `api`, `www`, and the first
label of the public URL's host, of
`--edge-name`, of `--apps-zone` and of `--project-zone`. A taken name is
409. Projects an
operator makes with the admin API are as before (no maker, a token).

**A project's admin deletes it**: `DELETE /api/v1/project {name}` (class
project, `api.DeleteProjectRequest`), `name` the project's again, so
that a call meant for another project deletes nothing (else 400
`name_mismatch`). Who may is `MayDeleteProject` ([Who acts in a
project](#who-acts-in-a-project)), the rule `/auth/me`'s `delete`
answers by: a project token is 403 `person_required`, an integration
that names nobody 403 `integration_refused` ("an integration deletes a
project only for a person it names who is the project's admin"), a role
too low 403 `role_required` (on the project, or naming the environment
it may not delete). It takes the operator's path ([REST](#rest)): its
tokens go at once, then its sandboxes, its environments with their
addons' data, and the project once they have; the answer is 202
`{project, deleting: true}` (`api.DeleteProjectAnswer`), also when the
request ends before the sandboxes have gone, which the leader finishes.
The project is 404 "no such project" from then on, to its people and
integrations alike. A `project_deleted` row records who
(`person:<id>`, `integration:<id>/person:<id>`). Its logs and traces
stay in the sink until their retention (`--log-retention`,
`--trace-retention`, 720 h by default; a stream's own up to
`--log-retention-max`): the sink keys streams and spans by the
project's name and reads a project from its `createdAt` on (sink.md,
Readers), so a project made under the name again reads none of them,
but for what a pod of it on a node out of the leader's reach when its
environment went sends after the making (the bound is a time). No
deletion calls `DELETE /api/v1/log-streams`, nor resets the day's quota
usage, which the sink keeps by the name too; binding the reads to the
project itself, purging them before their retention and the usage are
in the backlog (ADR 0026).

**Members.** `GET /api/v1/project/members` answers `{members: [{person,
name, email, issuer, subject, disabled?, role, madeBy, madeByName,
environments: [{id, name, role, madeBy, madeByName}]}], integrations:
[{integration, title, url, disabled, role, madeBy, madeByName,
environments}]}`: every person and every integration with a grant in the
project, which only its principals see, `role` the project grant ("" for
none), of the grants on environments those the caller reads, `madeBy`
the grant's principal and `madeByName` a name for it. Project tokens are
not listed there; their admins list them. An admin of the scope sets a member's
role with `PUT /api/v1/project/members/{person}/grants {role,
environment?}` (the environment by ID or name; none: the project) and
removes it with `DELETE …/grants[?environment=…]`; the handler checks
the scope (403 `role_required`, an environment the caller does not see
404). Only a member (a person with a grant in the project) is given one:
a person joins by an invitation (404 "no such member"). `POST
/api/v1/project/leave` gives up every grant of the calling person, or
of the calling integration (a token is 400: it is revoked instead).

**A project keeps an admin**: removing, lowering or leaving that would
leave a project that had an admin without one is 409 `last_admin`. Its
admins are the people with `admin` on the project itself who are not
disabled and its tokens with `admin` on the project (their own grant or a
grants row), never an integration; the changes of admin grants and the tokens' revocation run
with the project's row `FOR NO KEY UPDATE`, so two concurrent ones cannot
both pass. The admin API's revocation of a token is an operator's and
not checked.

**Invitations** are single-use links: `POST /api/v1/project/invitations
{role, environment?, email?, continue?}`, by an admin of the scope
(checked by the handler), answers `{id, role, environment?, environmentName?, madeBy,
createdAt, expiresAt, token, url}` once; `id` is the SHA-256 of the
secret `token`, which alone is stored, and `url` the UI's page
`<public URL>/invite/<token>`. They are valid 7 days by the database's
clock. With `email` ferund mails the link there and the answer holds no
secret (ADR 0067). `continue`, only through an integration's app, is an
`https://` page at the origin of the integration's registered URL (else
400): the preview and the acceptance answer it, and the console goes
there once the invitation is accepted. `GET /api/v1/project/invitations` lists the
project's invitations (open, used with `usedAt`, `usedBy` and
`usedByName`, expired) of the scopes the caller is admin of; `DELETE
/api/v1/project/invitations/{id}` revokes one (admin of its scope; one on
an environment the caller does not see is 404). Class person: `GET
/api/v1/invitations/{token}` previews one, `{project, role,
environment?, environmentName?, expiresAt}`, while it is open or the
caller's (else 404); `POST /api/v1/invitations/{token}/accept` marks it
used by the person in one `UPDATE`, so only the first taker gets it, and
gives them its role on its scope, or keeps the higher role they hold
there: `{project, role, environment?, environmentName?}`. The taker
asking again gets the same answer; anyone else 410 "this invitation was
used", after 7 days 410 "this invitation expired", a revoked or unknown
one 404 "no such invitation". The grant's `made_by` is the inviter. The
secret is in those paths and the UI's: `ferund`'s request log writes
`/api/v1/invitations/…` and `/invite/…` without it.

**Tokens**: an admin of the project lists (`GET /api/v1/project/tokens`,
as the admin API does), mints (`POST /api/v1/project/tokens {label?,
role, environment?}`, the role required, never above the minter's role
on the token's scope; the answer has the token once) and revokes
(`DELETE /api/v1/project/tokens/{hash}`) the project's tokens. A token's
grants beside its own are set as a member's: `PUT
/api/v1/project/tokens/{hash}/grants {role, environment?}` (`{token,
role, environment}`) and `DELETE …/grants[?environment=…]`
(`{deleted}`), by an admin of the scope, with the last-admin rule; an
unknown hash is 404 "no such token". These are how the protect dialog
keeps a token deploying ([Protected
environments](#protected-environments)).

**People**: an operator lists them (`GET /api/v1/admin/people`, the last
seen first) and disables or enables one (`POST
/api/v1/admin/people/{person}/disable`, `…/enable`): a disabled person's
sessions end at once and they sign in no more; their grants stay, so
enabling restores them.

### Accounts

A project is on an **account** (ADR 0059, `0043_accounts.sql`), which
says whom its use is charged to. An account gives no role in its
projects, and it is in nothing that names a project or what is in it:
no name, host, route, identity, sink key or path; only activity rows and
logs carry it. Nothing is measured or priced yet: the account is who a
later meter will charge.

- `accounts`: `id` the name, formed as a project's
  (`^[a-z0-9][a-z0-9.-]{1,62}$`), `title`, `reference` (free text the
  operator's accounting reads: a cost centre, an order; FeRun reads
  nothing into it), `made_by`, `closed_at`, `closed_by`.
- `account_members`: the people who may put projects on an account,
  `member` or `admin`; an admin also invites and removes its people and
  changes their roles. Being on an account gives no role in its projects.
- `project_accounts`: a project's accounts over time, not one field.
  Each row is the account it came to at `moved_at`, brought by
  `moved_by` (its maker, its mover, `''` for the migration's backfill),
  left at `left_at`; the row with `left_at` NULL is the current one, one
  per project. The rows go with their project; an account a row names is
  not deleted.
- `invitations` have an account as a second kind of scope, with the
  roles `member` and `admin`.

Every installation has the account **`default`** (title "Default"), and
every project made before `0043` is on it since it was made; it is never
closed or deleted, holds `member` rows only, and its admins are the
operators. `--project-creation people` opens it: every signed-in person
who is not disabled may put projects on it, an implicit membership that
lets them do that and nothing else; `operators` keeps it to the people
with a row of it and the operators. Its page and its moves are the
operators': a person's row of `default` lets them put projects on it,
not read it.

Who uses an account (`accountRole`): an operator, as admin of every
account; a person by their row; on an open `default`, every person as a
member. An account a caller may not use answers as one that does not
exist, 404 "no such account". Reading its page needs a row of an account
other than `default`, or an operator. Project tokens and integrations are
on no account and move no project. An account that had an admin keeps
one (409 `last_admin` "an account keeps an admin"; only admins who are
not disabled count, under the account's row `FOR NO KEY UPDATE`). A
closed account takes no project, new or moved (409 `account_closed`
"account <a> is closed: it takes no new project"), keeps those it has,
and still invites. Only an account that never held a project is deleted
(409 `account_in_use`); `default` is never closed, deleted or given an
admin row (422 `default_account`). An account member calling an admin's
route of it is 403 `role_required` with `scope` `account`.

| Route | Class | What |
|---|---|---|
| `GET /api/v1/accounts` | person | `{accounts: [{name, title, role, explicit, closed}]}`, as `/auth/me` lists them: the person's rows (`explicit` false for a row of `default`), an open `default` as `member` without a row, an operator every account as `admin` |
| `GET /api/v1/accounts/{account}` | person | the page: `{name, title, reference, closed, role, members: [{person, name, email, role, disabled}], projects: [{name, madeBy, admins, since, deleting, limits, use}], moves}`; of a project its name, maker, admins, since when it is there and its use against its limits, nothing inside it |
| `PUT`, `DELETE /api/v1/accounts/{account}/members/{person}` | person | an admin sets a member's role (`{role}`, `member` or `admin`; one who is no member is 404: people join by invitation) or removes them; a person removes themself, from `default` too |
| `GET`, `POST /api/v1/accounts/{account}/invitations`, `DELETE …/{id}` | person | an admin lists, makes (`{role}`, 201 the invitation as listed with `token` and `url`, once; on `default` only operators, only as `member`) and revokes (`{revoked}`) the account's invitations |
| `GET /api/v1/invitations/{token}`, `POST …/accept` | person | an account's invitation previews as `{account: {name, title}, role, expiresAt}`; accepting gives the higher of the role held and the invited, `{account, role}` |
| `GET /api/v1/project/account` | project, member, no integration | `{account: {name, title}, since, moves}`, never the reference |
| `POST /api/v1/project/move` `{account}` | project, admin project, no integration | a project's admin who may put projects on the account, or an operator, moves it there; a project token is 403 `person_required` |
| `GET`, `POST /api/v1/admin/accounts`, `GET`, `PATCH`, `DELETE …/{account}` | admin | every account `{name, title, reference, createdAt, madeBy, closed, closedAt?, projects, members}`; make one (`{name, title?, reference?}`, 409 `name_taken`); its page as `admin`; change `title`, `reference`, `closed`; delete |
| `PUT`, `DELETE /api/v1/admin/accounts/{account}/members/{person}` | admin | any person FeRun knows |
| `POST /api/v1/admin/projects/{project}/move` `{account}` | admin | as the project's move; `POST /api/v1/admin/projects` takes `account` and every admin project answer carries it, `GET /api/v1/admin/projects?account=` lists one account's |

**The move** locks the project `FOR UPDATE` (being deleted: 409) and the
account `FOR SHARE`, closes the current row at `greatest(now(),
moved_at)` and opens the next at the same instant, and changes nothing
else of the project: no grant, token, host, name, limit or running
thing. Its answer is `{project, account, from, movedAt, moved}`; a move
to the account it is on writes nothing and answers `moved: false`, on a
closed account too. A move is an activity row
(`project_account_moved`). A move entry is `{project, from, to, at, by:
{principal, name}}`, newest first (`from` null for the first, `by.name`
"FeRun" for the backfill); a project's members, both accounts' people
and the operators read it. The accounts' changes are activity rows too
(`account_created`, `_changed`, `_closed`, `_reopened`, `_deleted`,
`account_member_set`, `account_member_removed`).

### Quotas

A project has **limits** (`projects.limit_*`, NULL: none) on what it asks
for (ADR 0031, `go/internal/quota`): `sandboxes` (its own, not an
environment's instances or a job's), `environments` (not being
deleted), `runningJobs` (projects' jobs queued or running), and the sums
`vcpus` and `memoryMib` over its sandboxes, the replicas of its
environments' services of runtime `image` by their current
deployments' resources, its addons' plans and its running jobs (an
attached service runs in a sandbox, which counts already; environments'
own jobs are not counted). A service's or job's disk (`diskGib`) counts
towards no limit: it is bounded per pod (200 GiB), booked on its node
whole while the pod runs ([Placement](#placement)), and scratch, so it
costs a node's room while it runs and nothing after. A project a person makes gets the
`--project-default-*` limits; a project an operator makes has none; an
operator replaces any project's with `PUT
/api/v1/admin/projects/{project}/limits {sandboxes, environments,
runningJobs, vcpus, memoryMib}` (each at least 0, null or left out for
none), and the admin list shows them with `madeBy`. A member reads `GET
/api/v1/project/quota`: `{limits, use}`, each `{sandboxes, environments,
runningJobs, vcpus, memoryMib}`, a limit left out being none.

They are checked when asked. A sandbox's create, an environment's
create and clone and a project job's create that would pass a limit are
422 `{"error", "code": "quota_exceeded", "resource", "limit", "use"}`
(`use` before the request). A plan, and so an apply, revert or object
change, whose deployment brings `vcpus` or `memoryMib` past a limit and
asks for more than the current deployment has an error finding (path
""); a deployment that asks for no more passes, so lowering what an
environment asks for works under a lowered limit. What runs stays when
a limit goes down. Concurrent creates cannot pass a limit together: a
create of a project with limits takes the project's row `FOR NO KEY
UPDATE` (a project without limits `FOR SHARE`, as before) and counts and
inserts under it, and an apply rechecks its finding under it; the
creates of one project with limits run one after the other. The sink's
daily quotas for logs and traces are apart.

### Expiry

A caller's sandbox **expires** once it has been idle for its
`expiresAfterIdle` (ADR 0065): `sandboxes.expires_after_idle_s`, NULL
for `never`. A create writes the request's value or
`--sandbox-expires-after-idle`; every row from before migration 0045
has NULL. An instance and a project's job have none. The status shows
`expiresAfterIdle`, `expiresAt` (`last_active_at` plus the idle time,
absent while the sandbox runs and for `never`) and `expiredAt`.

The leader's `sandbox-expiry` loop takes the rows without an op in
`pending`, `paused`, `hibernated`, `stopped`, `failed` or `lost` whose
`last_active_at` is older than their idle time and that no hold keeps
(`store.ExpiryCandidates`), and expires each in a fenced transaction of
its own after a recheck on the locked row (`ExpiryDue`): tombstones for
its node and its lost node (its pod goes as a deleted one's does), its
run ends, `store.MarkSandboxExpired` writes `client_state = 'expired'`,
`expired_at`, no node, no checkpoint, and its booking and process holds
go. The row stays. Ensure answers `model.ErrExpired`: 410 `expired` on
the tool routes, `POST …/resume` and the port door. An expired sandbox
counts toward no quota, holds no environment against its delete, and
goes with its environment (`DeleteExpiredSandboxesOf`).

### The object store's sweep

The leader's `object-store-sweep` loop (package `sweep`) reads, in one
transaction, every row's `checkpoint_head` of the object store (and the
heads that name none) and every layer of `image_bakes`
(`store.SweepLiveSet`), adds what a `sweep.LiveSource` names (the backups
of ADR 0064) and what every node of the store needs now
(`ListLiveObjects`: diskd's `LiveLayers`, the chains of its open disks,
its memory layers and what it has not uploaded, and its volumes'
checkpoint heads), and calls `SweepObjectStore` on a ready node of that
store it is connected to. A store with a node that is not ready, not
connected or does not answer `ListLiveObjects` is not swept. feosd
refuses an empty live set and has diskd sweep with it (`Sweep`, its
grace of 24 hours, a budget of 20 minutes, at most 1000 of its keys in
the answer). A node whose feosd does not know `SweepObjectStore` is
passed over for the next. diskd trusts a chunk's upload marker for 12
hours after its own PUT (`MARKER_TRUST`), never one it learned from a
pull, a probe or `Fsck`, so that a push never skips a chunk a sweep may
delete. `--object-store-sweep=dry-run` deletes nothing and
logs what it would; every run logs what it saw and deleted.

### Tools and MCP

The agent's tools are the sandbox system's twelve, with their
descriptions and schemas: `bash`, `read`, `write`, `edit`, `ls`, `rg`,
`fd`, `process_start`, `process_list`, `process_logs`, `process_stop`,
`webfetch`. A call acquires the sandbox, then runs on its node over this
instance's node connection: the file tools and `webfetch` as
`feos.tool.v1` calls in the container `main`, `bash` as an exec of `bash
-c` in the sandbox's working directory, the process tools as execs of
small scripts that keep their records in the container.

A sandbox's **working directory** is the `workdir` of its create, an
absolute, clean path, fixed for its life; left out, it is `/`, as every
sandbox had it before (`sandboxes.workdir`, `''` for that). The tools
start there, so that a client that names its working copy at the create
can call them as one would in a shell there:

- `bash`, and `process_start` without `cwd`, run in it. While the
  directory does not exist yet, the guest runs them in `/` (its rule for
  any working directory it cannot enter), so that a create may name the
  directory its first command makes, for example a clone.
- The file tools (`read`, `write`, `edit`, `ls`, `rg`, `fd`) take a
  relative path as relative to it, `..` included, and none as it; an
  absolute path stays as it is. ferund resolves the path before the call
  leaves for the guest, and the answers name the path resolved: `wrote
  /workspace/app/docs/product.md`. The REST door's `files/{path}` and
  `dirs/{path}` are rooted, as before; `search`'s `path` is a tool's.
- A sandbox without a working directory passes every path on as it is,
  and the guest takes a relative one from `/`.

A command runs as **root**, as the container does, unless `bash` or
`process_start` names a `uid` other than 0. Then it runs as that user,
the way a container runtime runs a container's process as a user it is
given (`docker exec --user <uid>`): with the primary group,
supplementary groups and `HOME` that the container's `/etc/passwd` and
`/etc/group` give the user, and `USER` and `LOGNAME` set to its name. A
uid those files do not list gets group 0, no other groups and `HOME=/`.
The container's root becomes the user in a small script
(`baseline.RunAsScript`, python3 like the process tools), which then
execs the command. This keeps the guest out of it: a sandbox that still
runs an older guest gets the same user, and no guest version can ignore
the uid and run the command as root. `bash -c` is that script's command.
For `process_start`, only the command runs as the user; the start
script, the process's records and the wrapper that writes its exit code
stay root's, and `process_list` shows the process's `uid`. A uid outside
0 to 4294967294 is refused before anything runs. The file tools always
work as root: a file `write` creates belongs to root.

The working directory comes with the lease (`model.Lease.Workdir`, read
in Acquire's transaction), so that a keyed call that another instance
finishes resolves its paths as the first did. Outputs are capped at 50,000 bytes with the old
markers; a call has 120 s by default and then reports `timeout after Ns`.
A call that finds the pod not running or not there syncs, acquires again
and retries once. REST and MCP share the one entry point:

- **REST** answers 200 whenever the tool ran, its exit code being its
  verdict, and 502 `{"error": "<tool>: <error>"}` otherwise, with a
  `Retry-After` when a retry is worth it (no capacity, a node or instance
  unavailable or stopping, a hibernation in flight, a budget): 60 for a
  hibernation in flight, 5 for the others.
  `PUT …/files/{path}` writes its body byte for byte, whatever the bytes;
  the activity log records the write with its content when that is UTF-8
  text, as MCP's, and by its path and size otherwise.
  Every tool route takes a key in `Idempotency-Key`, bare or as one
  quoted sf-string, and answers a malformed key, or more than one, 400
  `bad_idempotency_key`; exec, `PUT` and `PATCH …/files/{path}`, `POST
  …/processes` and `DELETE …/processes/{pid}` honour it, the other
  routes ignore it. A keyed
  call's answer carries `Ferun-Call-State` (`done`, `interrupted`,
  `not_run`, `running`) and, when it is another request's call, attached
  to or read from its record, `Ferun-Call-Replayed: true`. Beside the
  answers above, a keyed call is 422 `call_id_conflict` when its key
  names another call in the sandbox, 400 `call_timeout_too_long` for a
  `bash` timeout over 600 s, 503 `call_running` with `Retry-After: 1`
  when it runs on another instance and this one stops, and 502
  `call_interrupted` without `Retry-After` when it may have run and
  stopped without a result; one that ran and failed is 502 without
  `Retry-After`, one that did not run keeps the rule above. The codes
  are the error body's `code`. `GET …/calls/{key}?wait=N` reads a keyed
  call's record and `DELETE …/calls/{key}` cancels the call ([Calls that
  outlive their caller](#calls-that-outlive-their-caller)).
- **MCP** (`/mcp`) runs the go-sdk's Streamable HTTP handler stateless,
  so that any instance serves any request: the bearer is resolved on
  every request. Its answers are the door's own, which the SDK's clients
  act on: 403 for a foreign Origin, 405 for a GET, 401 for a missing
  token or an unknown one on `initialize`, a JSON-RPC "session not found"
  (404) for an unknown token on any other request, so that a client
  starts a new session, and 503 when the token cannot be looked up. A
  session ID exists only for cancellation, and only `initialize` issues
  one: it is signed with the cluster's key and verified by any instance,
  and a `notifications/cancelled` with it is broadcast (`ferun_cancel`)
  to whichever instance runs the call. Such a cancel reaches a keyed call
  only for these session clients: the door keeps a request's keyed call
  cancellable for 30 s after the request ended, since the go-sdk hangs up
  before it sends the cancel, and remembers for 30 s a cancel that came
  before its request, which then starts nothing. It keeps both per
  token, at most 256 of each a token on the instance: a token that would
  pass that loses its own oldest ended entry, never another token's, so
  no client's churn flushes the entries another client's cancels need,
  and a token with 256 keyed requests running on the instance gets an
  error result without `_meta` for the next, before its call is looked
  up. The broadcast names the token by a digest of its hash, so that
  every instance counts the cancel alike. Nothing in this memory is
  scanned: its entries expire and are evicted in the order they ended.
  A known limit: the `notifications/cancelled` of a verified session are
  not rate-limited before their broadcast; each is one `pg_notify` on
  `ferun_cancel`, which every instance receives, as fast as the client
  sends them.
  The go-sdk's default protocol opens with `server/discover` and has no
  session; its clients, FeCode among them, cancel a keyed call with REST
  `DELETE …/calls/{key}`. A tool call's key is its `_meta["ferun.callId"]`, and a
  keyed result carries `_meta` `ferun.callId`, `ferun.callState` and
  `ferun.callReplayed`. A JSON-RPC error `-32602` with `data.reason`
  refuses a key that is not a string or not a key (`invalid_call_id`), a
  key that names another call (`call_id_conflict`, with `data.tool`) and
  a `bash` timeout over 600 s (`timeout_too_long`, with
  `data.maxTimeoutSeconds`). The answers to `initialize` and
  `server/discover` advertise `experimental["ferun.callId"]`, beside the
  SDK's `logging` and `tools`:
  `{"tools": […], "retentionSeconds": 3600, "maxTimeoutSeconds": 600}`.
  While a call runs, progress goes out every 10 s and per output chunk,
  and an SSE comment every 25 s keeps balancers from closing the
  response.

Every deployed guest decodes at most 4 MiB a message (tonic's default),
restored ones included, and the test node's services take as much. A
write, an edit or a command whose request is larger than 4032 KiB (4 MiB
less room for framing) is therefore refused before it runs: "the content
is larger than 4032 KiB, the most one write carries into the sandbox"
(the edits, the command), on REST a 413. A JSON body is read up to 32
MiB, a write's body up to that limit.

### Calls that outlive their caller

A call of a tool with a side effect, `bash`, `write`, `edit`,
`process_start` or `process_stop`, that carries a key (MCP's
`_meta["ferun.callId"]`, REST's `Idempotency-Key`) is a **keyed call**
([ADR 0023](../adr/0023-calls-outlive-their-caller.md)). It is a row of
`tool_calls` and runs on a context of its own, in the instance that
received it; its request only waits for it. A request that ends, because
its client hung up, crashed or was deployed, therefore cancels nothing:
the call runs to its end, and its result is kept. A repeat of the key
with the same call attaches to it or gets its result, on any instance; a
repeat with another tool or other arguments is a conflict, and nothing
runs. The read-only tools check a key and ignore it: their calls run on
their request, as calls without a key do.

- **Keys** are 1 to 255 characters of `A-Z a-z 0-9 . _ ~ : @ -`, which a
  URL path never escapes and an RFC 8941 sf-string holds as they are. A
  key is unique per sandbox, whichever of the sandbox's tokens sends it.
- **The arguments' hash** is a SHA-256 over the tool and its normalised
  arguments: decoded into the tool's parameters and encoded again, so
  that spacing, key order, unknown keys and zero values spelled out make
  no other call. `write` hashes its path as given and its content's
  bytes, so that REST's raw body and MCP's string hash alike.

The row holds an ID of its own for every run of the call, the sandbox,
the key, the tool, the hash, the instance that runs the call, its state,
`sent`, its lease, its start and end, and its result: the exit code, the
output, `truncated`, `is_error` and the error. `sent` is committed before
the call's request leaves for the guest, and a call whose row cannot be
marked is not sent, so that every state is exact, whoever writes it:

| State | Means |
|---|---|
| `running` | the call runs, or its instance stopped renewing it and nobody has ended the row yet |
| `done` | the call ended with its result, or with an error after it reached the guest (a timeout, a node's error, a forced drain), or its caller cancelled it |
| `interrupted` | the call reached the guest, may have run, and stopped without a recorded result: its instance was cut at the shutdown grace, died, or lost its database; ferund never runs it again |
| `not_run` | the call never reached the guest; the same call under the same key runs anew |

```
(none) ─begin─> running ─finish──────────────────────> done ─────────1 h─> (deleted)
  ▲               │ ─finish: cut at the grace, sent──> interrupted ──1 h─> (deleted)
  │               │ ─expiry or claim, sent───────────> interrupted
  │               │ ─expiry or claim, not sent───────> not_run ──────1 h─> (deleted)
  │               └─finish or abandon, not sent──────> not_run
  │                                                       │
  └────── a begin of the same call: a new run, a new ID ──┘
```

- **The run.** The call's context keeps the request's values and drops
  its cancellation. A timer ends it at its budget, the sandbox's
  preparation (7 min 5 s), the tool's timeout and 1 min, and never a
  deadline, which gRPC would send to the node as `grpc-timeout`; the
  instance's end ends it too (the drain's cut, the runner's stop).
  `Acquire` runs inside it, so the exec hold that keeps the sandbox awake
  is the call's, not the request's: a `bash` of 600 s whose client left
  holds the sandbox for 600 s. A forced node drain (`ferun_cancel` kind
  `exec`) cancels keyed calls as it cancels the others.
- **Joining.** A request takes the key's lock on its instance. A call of
  the key that runs on the same instance is attached to in memory.
  Otherwise the request reserves one of the sandbox's 64 slots on the
  instance and inserts the row: a new row, or a new run in place of a
  `not_run` row of the same call, starts the call; an existing row of the
  same call is attached to while it runs and answered once it ended.
  Attaching across instances waits on the row, for a `ferun_call`
  notification or a read every 1 s, and tolerates database errors for
  1 min. Requests that wait for a call they did not start, attaches in
  memory or on a row and record waits (`?wait` over 0), count per
  sandbox and instance: past 256, four times the slots, one is refused
  at once with the cap's retryable error and state `running` (REST 502
  with `Retry-After`, MCP an error result whose `ferun.callState` is
  `running`, the record 502 with `Retry-After`), and the call runs on.
  This bounds a sandbox's goroutines on an instance, and its row reads
  every 1 s. A stopping instance, one whose renewal does not run and a
  full cap refuse the slot; the refusal is answered `not_run` only when
  the key has no row or a `not_run` row of the same call, and a running
  or ended row is attached to or answered instead. A request that has
  already ended when its call would start starts nothing. An answer that
  is another request's call says it is replayed.
- **Not run.** A call ends `not_run` when it failed before the guest
  could have run anything. Once its row is inserted, `not_run` is a
  stored state, and the row keeps the error for the retention: its
  preparation failed; its row could not be marked sent; the exec cap
  refused it, or the nodes' port did before the call reached a node
  connection (the node not connected to this instance, its connection
  closing, a budget of the connection exhausted); feosd's
  own refusals ("pod <id> is <STATE>", "no pod <id>") came before any
  output; the drain's send gate held it back, or the drain's cut came
  before the send; its row was ended before the send. A refusal before
  the insert stores nothing: the cap of 64, an instance that stops or
  does not record keys, and an insert that failed are answered
  `not_run`, and a later read of the key finds no record (404
  `no_such_call`) or the key's earlier `not_run` row. Only an insert
  that committed without its answer leaves a row, which the instance
  ends `not_run` at once, or its expiry later. A guest that feosd could
  not reach because its VM is busy (its marker, [A busy VM](#ops)) is a
  refusal: feosd gave up on the connect before the call reached the
  guest. An unreachable guest is otherwise
  no refusal: feosd says so in the same words before and after it hands
  the call to the guest, so the call may have run; it keeps `sent` and
  ends `done` with the error. The same call under the same key replaces
  a `not_run` row with a new run, another call under it is a conflict,
  and REST answers `not_run` 502 with a `Retry-After` when its cause is
  worth a retry. A cancel by the caller is final even before the send:
  `done`, "the call was cancelled by its caller".
- **The lease.** The instance renews the leases of its running calls
  every 10 s, for 30 s, in one statement, and cancels a call whose row
  the renewal no longer returns, because another writer ended it; the
  call's final write is then refused. It records keys only while that
  renewal runs, and refuses keyed calls `not_run` otherwise. A running
  row whose lease passed is ended by three writers, each with a
  conditional update that sends `ferun_call`, `interrupted` when the call
  was sent and `not_run` when not:
  - the leader's `tool-calls-expiry`, every 5 s, fenced, 256 rows a
    transaction, only while the leader has led for a lease and its
    database has not failed within one, so that after a failover or an
    outage every instance has had a full lease to renew its rows;
  - any instance that waits on the row, for that row, once its own
    database has not failed within a lease and the lease passed more than
    a lease ago: waiters end a dead instance's calls also while the
    leader runs an older version, or died with that instance;
  - the start of an instance under the same ID, for its earlier run's
    rows ([Leader and instances](#leader-and-instances)).

  The leader ends a dead instance's call 30 to 35 s after its last
  renewal, a waiter about 60 s after it.
- **A call on an instance that lost its database** runs on until one of
  two things stops it. The nodes drop the instance once its row is
  stale, at their next telemetry answer, about 15 to 25 s after the loss
  ([Nodes](#nodes)): its exec streams end, and the guest kills the
  command's process group. Or the database comes back first, the renewal
  misses the call's ID, and the instance cancels the call. Either way its
  final write is refused, and the row holds the expiry's verdict. This
  relies on the nodes' handling of the instance list: a node keeps its
  list while its telemetry fails, so in an outage of the whole database
  every call runs on, and the guards of the leader and the waiters keep
  their rows running. A self-fence by time was set aside: it would cut
  every keyed call on a database failover.
- **Cancel.** `DELETE /api/v1/sandboxes/{id}/calls/{key}` cancels a
  running call for every client, on whichever instance runs it
  (`ferun_cancel` kind `call`): 202 `{"cancelled": true}`, or 404
  `no_such_call` when no call of the key runs. MCP's
  `notifications/cancelled` reaches a keyed call only for session
  clients ([Tools and MCP](#tools-and-mcp)). A cancelled call ends `done`
  with "the call was cancelled by its caller", and whoever waits for it
  gets that error.
- **The record.** `GET /api/v1/sandboxes/{id}/calls/{key}?wait=N` reads
  a keyed call's record and never runs anything. It answers at once when
  the call ended; otherwise when the call ends, or after N s (0 to 60)
  with state `running`, and at once with `running` on a stopping
  instance. The body is `{key, tool, state, instance, startedAt}`, and
  once the call ended also `finishedAt`, `exitCode`, `output`,
  `truncated`, `isError`, `error` and `text`, where `text` and `isError`
  are the result as MCP renders it. A key without a record, never used or
  past its retention, is 404 `no_such_call`; a malformed key or a wait
  outside 0 to 60 is 400; a wait past the sandbox's 256 waiting requests
  on the instance (see Joining) is 502 with `Retry-After`. A client that
  lost an answer reads it here rather than sending the call again:
  FeCode recovers its calls only this way, and sends one again only
  after `not_run`.
- **The drain** ([Stopping](#stopping)) begins when a stopping instance
  stops accepting requests. New keyed calls are refused `not_run` unless
  their key names a call that ran or runs. A call reaches the guest only
  if its timeout and 30 s end before the shutdown grace; otherwise it
  ends `not_run`, and its client sends it to another instance. Requests
  that wait on another instance's call, and record reads, are answered
  at once that the call still runs (REST 503 `call_running` with
  `Retry-After: 1`, MCP an error result whose `ferun.callState` is
  `running`, the record with state `running`). After the
  HTTP shutdown the instance waits for its keyed calls until the grace's
  end, then cuts them: a call that reached the guest ends `interrupted`,
  with its output so far, one that did not ends `not_run`, and their
  final writes get 15 s more. A call sent before the drain ends within
  its timeout, at most 600 s after the drain began, and one sent during
  it ends 30 s before the deadline. So a grace below 600 s can cut a call
  that was sent before the stop, and one below 630 s refuses a keyed
  `bash` of the full 600 s `not_run` from the drain's start. The default
  of 11 minutes does neither.
- **Bounds.** The output is the tool's text as cut, at most 50,000 bytes,
  stored as bytes (`bytea`), since it may hold NUL and invalid UTF-8. The
  error is made valid UTF-8 without NUL and cut at 4 KiB on a character
  boundary. A keyed `bash` names at most 600 s, so a call lives at most
  its preparation, 600 s and 1 min. The final write is retried for up to
  5 minutes; when another writer ended the row first, the call's waiters
  get the stored row.
- **Retention.** The leader's `tool-calls-retention` deletes, every
  minute, the rows that ended more than an hour ago, up to 10 × 1000 a
  run; their keys are free again.
- **Progress** is heartbeats only: MCP's progress every 10 s, and per
  output chunk for a request on the instance that runs the call. No
  output is relayed to a request on another instance, or replayed to one
  that attaches late.
- **Older instances**, in a rolling deploy from a version without keyed
  calls, ignore the key, the header and `ferun_cancel` kind `call`, run
  such a call on its request, and never touch `tool_calls`.

### Ports

`/fwd/{id}/{port}/…` and `/api/v1/sandboxes/{id}/ports/{port}/…` forward
HTTP to a port inside the sandbox, with the sandbox's token in
`Authorization: Bearer` and nowhere else. Without it the door answers 401
"forwarding needs a sandbox token", and so it answers a project's token,
on both paths: the answer names no sandbox. An unknown token and another
sandbox's get 404 "no such sandbox". A sleeping sandbox is brought up
detached from the request, so that a browser that gives up on a cold
start does not cancel it. The request goes through a reverse proxy whose
transport dials `PortForwardService/Forward` on the sandbox's node
connection; the token stops at the door, and the guest sees the Host the
client sent, which for FeCode's previews is the preview host. A client
that reaches the door through an ingress that routes by Host, at the
platform's own name, names that Host in `X-FeRun-Host` instead: a
`host[:port]` there is the guest's Host, and the header stops at the
door, also at the route door. It is no credential, since whoever may
call the door may send any Host. Upgrades
such as WebSockets ride through. Connections are pooled per pod and port;
a sandbox has at most 32 on the instance, pooled ones included, and a
port's pool no more. A request waits up to 30 s for its turn at a
connection, a pooled one or a slot for a new one, then gets 503 "too many
connections into this sandbox on this instance, try again" with
`Retry-After: 1`; a dial that waits for a slot closes the sandbox's idle
pooled connections. The 30 s bounds that wait only: a dial that has its
slot waits for the node (up to its rollout deadline when it announced a
restart) and for the guest's ready as long as they take, and the request
gets their answer. A forward holds the sandbox awake. A sandbox that
cannot be brought up is 503 "the sandbox could not be brought up:
<error>" with `Retry-After: 5`, 60 for a hibernation in flight; one whose
node is unavailable is 503 "the sandbox's node is unavailable", also with
`Retry-After: 5`. A failed dial is read by its code and feosd's text,
since both failures that matter come as `UNAVAILABLE`: "127.0.0.1:<port>:
…", the guest's, means nothing listens on the port (502), "the guest of
pod …" that the guest does not answer (503), as when it does not answer
feosd's connect within 5 s while its microVM is paused or Firecracker
writes a snapshot ("…; the VM is busy: <why>"), anything else that the node
connection failed (503). A refused Kubernetes listener is 403, a pod that
does not run yet 503 with a retry. A feosd that does not forward this
service for pods answers `UNIMPLEMENTED`, and the door 502 "node <n> does
not forward ports yet" ([follow-ups](#follow-ups-for-feosd)). The
environments use the door too: their readiness checks with probe slots of
their own beside the 32, and their route door through its forward
([Environments](#probes-exits-and-restarts)).

### Watches

`POST`, `PUT`, `GET …/events` (SSE) and `DELETE` on
`/api/v1/sandboxes/{id}/watches` keep the sandbox system's contract: a
PUT carries the whole path set and doubles as the heartbeat, and `stale`
means "read these paths again". A watch is a row, so any instance answers
it, with one **owner**: the instance that holds the guest's watch stream
and the replay ring of the last 1024 events. An event stream opened on
another instance takes the watch over, and event IDs carry the owner's
epoch, so they keep increasing across owners. A PUT on another instance
writes the set and waits for the owner's answer. When the guest's stream
ends (a pause, a lost node connection, a feosd restart) the owner sends
`stale` and places the set again once the sandbox runs and its node is
connected. A watch never wakes a sandbox and never holds one awake.

### Kubernetes and SSH bindings

A sandbox's bindings ([ADR 0014](../adr/0014-identity-and-credentials.md))
are served only with `--bindings` and `--secret-key-file`. Off, the
default, their routes are not registered, so they answer 404 "no such
route", which FeCode reads as "no such surface on this platform", and
`GET …/access` answers `{"kube":null,"ssh":null,"denies":[]}`. On, they
are stored with every credential sealed at rest (AES-256-GCM under the
key, bound to the table, sandbox, name and kind), validated with the old
codes, checked with preflights that dial from the instance, and reach a
pod sealed to its run's key when its `feos-authn` asks for its
credentials; nothing is pushed to a node, so a change reaches a running
pod at its next start, resume or restore. `…/access` shows them with
their use from the pods' audit records. They stay off by default until
feosd delivers them ([follow-ups](#follow-ups-for-feosd)).

### HTTP bindings

A pod's HTTP bindings ([ADR 0028](../adr/0028-http-bindings.md)) are the
HTTP APIs it calls by a name at the node's address, `feos-authn` adding
the credential. They are on with the same switch as the Kubernetes and
SSH bindings, `--bindings` and `--secret-key-file` (`internal/bindings`,
`http*.go`, the rules shared with the spec in `internal/bindings/httpcheck`).
They come from three places, and from no other:

- **a sandbox's own set**, stated whole by `PUT
  /api/v1/sandboxes/{id}/http` (sandbox class) before ADR 0055's release
  2, which answers it 410 `gone` "a sandbox's own HTTP set is gone (ADR
  0055): name HTTP secrets of its environment"; a set stated before
  serves until its sandbox ends, and reads and deletes as before;
- **the HTTP secrets of its environment a sandbox names**, at their
  latest versions ([HTTP secrets of an
  environment](#http-secrets-of-an-environment));
- **an environment's pod**: the HTTP secrets its image service's or
  job's variables reference (`{"secret": "s4", "key": "url"}`), each a
  binding named by the secret at the version the deployment pins, and,
  in a deployment stored with them (a new plan refuses them, ADR 0055),
  the bindings stated in the spec that it names (`"bindings": ["erp"]`),
  as the deployment its
  instance or job run belongs to has them ([The deployment
  spec](#the-deployment-spec)), a binding that names a credential at the
  version the deployment pins. A pod gets exactly those; an attached
  service has its sandbox's.

**The routes.**

| Method and path | Class | Answers |
|---|---|---|
| `PUT /api/v1/sandboxes/{id}/http` `{"bindings": [B…]}` | sandbox | 410 `gone` since ADR 0055's release 2; before, 200 the set as `GET` answers it, 400 with a code below, `bindings` absent 400 (`[]` is none) |
| `GET /api/v1/sandboxes/{id}/http` | sandbox | `{"version", "bindings": [B…]}`, by name, every secret field `{"set": true}`: a header's value, `password`, `clientSecret`, `keyPem`; `version` `""` for none |
| `DELETE /api/v1/sandboxes/{id}/http` | sandbox | 204 |
| `POST /api/v1/http/preflight` `{"binding": B, "probe"?: {"method", "path"}}` | project | 200 the result, ok or not; 400 for a body that is no JSON object; 429 `too_many_preflights` |
| `POST /api/v1/environments/{env}/bindings/{name}/check` `{"probe"?}` | project | 200 the result of the latest deployment's binding with the secrets' latest versions (of one that names a credential, or of an HTTP secret the deployment pins, its latest version); 404 `no_binding`, `bindings_off`; 429 `too_many_preflights` |

A project has at most two preflights and checks in flight on an
instance, together: each resolves, dials out and may take its 10 s.
Beyond, 429 `too_many_preflights` with `Retry-After: 1`.

A binding B: `{"name", "upstream", "mode", "caPem", "pathPrefixes",
"forwardedHost", "rateLimit": {"perSecond", "burst"}, "credential": C}`,
C one of `{"kind": "headers", "headers": {name: value}}`, `{"kind":
"basic", "user", "password"}`, `{"kind": "oauth2", "tokenUrl",
"clientId", "clientSecret", "scope", "audience", "clientAuthInBody"}` and
`{"kind": "clientCertificate", "certPem", "keyPem"}`. `GET` answers
`upstream` as its origin (`https://host`, the port only when it is not
443), `mode` and `rateLimit.burst` explicit (`burst` 0 is the rate),
`rateLimit` null for none, and the header names canonical.

**Validation** (codes as `code` beside `error`):

| Code | When |
|---|---|
| `invalid_binding` | a name that is not a DNS label (1 to 63 of `[a-z0-9-]`, not beginning or ending with `-`) or twice in the set; an upstream that is not `https://host[:port]` (a path but `/`, a query, a fragment or userinfo; an IPv6 address); a mode other than `name` and `intercept`; `intercept` on a port other than 443 or of an address; two bindings the pod would resolve as one name (two intercepting one host); a path prefix not beginning with `/`, with a query, a fragment, whitespace, a control character, `\`, an encoded `/`, `\` or `.`, or a `.` or `..` segment, over 1 KiB, twice, or more than 32 (a prefix holds whole segments); a rate over 100,000 or a burst without a rate; no credential, no or an unknown kind, a field of another kind, a missing field; a Basic user with `:`; more than 32 bindings or a set over 1 MiB |
| `insecure_upstream` | an upstream or a token endpoint over plain `http` |
| `bad_header` | a header name that is not a token, or `Host`, `Connection`, `Keep-Alive`, `TE`, `Trailer`, `Transfer-Encoding`, `Upgrade`, `Content-Length`, `Proxy-*`, `Forwarded`, `X-Forwarded-For`, `-Host`, `-Proto` or `FeOS-Binding-Error`; two names of one header; an empty value, over 8 KiB, with a control character or surrounding whitespace; more than 16 headers |
| `bad_ca` | a `caPem` without a certificate or with another block |
| `bad_client_cert` | a client certificate whose key does not parse or match |
| `destination_denied` | the upstream's or the token endpoint's host is an internal address, resolves to one, or does not resolve (the destination rule of the other bindings, `--deny-prefix`); the message names no address a name resolved to, and a preflight answers no `addresses` with it |
| `name_taken` | the name the pod would resolve is one an environment with attached services in the sandbox gives it (its tables include theirs) |

**At rest.** `http_bindings` holds a sandbox's set: the upstream, mode,
CA and options in the clear, the credential's JSON sealed (AES-256-GCM,
the additional data `ferun/http_bindings/v1`, the sandbox, the name and
the kind). `sandboxes.http_version` is the set's version, random, new at
every change; the same set again changes nothing (no version, no push).
A PUT runs under the sandbox's row lock and validates before, the
destination rule last.

**The interception CA** (ADR 0028 §5). A pod with an intercept binding
gets a CA of its own (`pod_intercept_cas`): ECDSA P-256, self-signed,
basic constraints CA with path length 0, key usage certificate and CRL
signing, critical name constraints with its permitted DNS names exactly
the pod's intercepted hosts at its issue (a name constraint permits a
name's subdomains too; `feos-authn` issues leaves for the exact hosts
only) and every IPv4 and IPv6 address excluded, valid ten years from an
hour before its issue, its key PKCS#8 sealed as a credential (bound to
the pod and the CA's number). `ferund` makes it when the pod first
needs one: in the PUT that brings a sandbox's first intercepted names,
at an environment's pod's first create (or its first credentials). A pod
that comes to intercept a name its newest CA does not permit gets a new
CA beside the old ones; one whose names shrink keeps its newest, so that
a set and a part of it never make CAs by turns; the newest issues; at
most eight are kept, the oldest going first. A pod
without intercept bindings is given none of them.

**Sealed to the run.** `IssuePodCredentials` seals a pod's HTTP bindings
beside its other sets (`PodBindings.http`, the credential's values as
stored or resolved) and its CAs, oldest first, each with its key
(`intercept_cas`). The pod's version (`SealedBindings.version`) covers
them: for a sandbox, the SHA-256 of `http v1`, the version of its other
sets, the HTTP set's version and each given CA's certificate digest,
each followed by a zero byte; it stays the version of its other sets
without HTTP bindings. For an environment's pod, the same over the
SHA-256 of its bindings' definitions with the versions of the secrets
they name, never a value.

**The clear part.** `PodSpec.http_bindings` (`PodHttpBindings`): the name
mode's names, sorted; the intercepted hosts, sorted; the given CAs'
certificates, oldest first; the pod's version. None without HTTP
bindings. A create carries it in its spec; the engine sends
`SetPodHttpBindings` when it changes, without a restart:

- at once after a PUT or a DELETE that changed the set, and after a kept
  instance moved to a deployment (its bindings' secrets may have moved),
  in the background, up to four tries with backoff;
- before an op's `StartPod` or `ResumePod`, and after a restore's
  `RestorePod` or a repair's calls, when the node did not take the row's
  part yet;
- from the leader's loop `sandbox-http-bindings` (15 s), for the rows of
  connected nodes, running, paused or stopped without an op, with an
  HTTP set, a template that names bindings, or a part taken before,
  whose part is not the one their node took (256 a pass).

`sandboxes.http_pushed` is the version the node took last for the row's
incarnation, a push's answered OK, recorded against the value the
pusher read before it pushed: when another push (the loop's, another
instance's) changed it meanwhile, the node may hold that one's part, and
it becomes `unknown`, which the loop pushes again. A create records none: a `feosd`
from before ADR 0028 drops the spec's part unread, so the loop sends the
part once after every create, which changes nothing on a node that took
it (`feosd` answers the same part again without a change); a push records an
activity event `pod_http_bindings` (`sent`, `unimplemented`). A node
that answers `UNIMPLEMENTED` is recorded and not asked again for ten
minutes; its pods get the part with their next create. `NOT_FOUND` is
left: the pod's next create carries it. A failed push never fails an op.
A create delivered again with another part takes it (the test node does;
[follow-ups](#follow-ups-for-feosd)).

**Preflight.** From the instance, within 10 s: the upstream resolved and
every address judged by the destination rule; one judged address dialed
(the dial judged again), TLS 1.2 or later checked against `caPem`, else
the system's roots, with the client certificate when the credential is
one; for OAuth 2.0 client credentials a token fetched (`grant_type
client_credentials`, `scope`, `audience`, the client in Basic or the
body; the token endpoint's host judged, its certificate checked against the
system's roots and `caPem`); with a probe, one `GET` or
`HEAD` of the path (within the binding's prefixes, by whole segments as
`feos-authn` holds them: `/api` holds `/api` and `/api/x`, not `/apix`)
with the credential.
No body and no token is ever answered:

```json
{"ok": true, "addresses": ["203.0.113.40"],
 "tls": {"subject": "CN=api.erp.example", "issuer": "CN=…", "notAfter": "2027-01-31T00:00:00Z"},
 "token": {"expiresIn": 3599}, "probe": {"status": 200, "latencyMs": 120}, "error": null}
```

Fields not reached are null. Not ok: `error` with the validation's codes,
or `unreachable`, `tls_failed`, `token_failed` (the token endpoint failed
or gave no Bearer token), `unauthorized` (the probe answered 401 or 403,
or the token endpoint refused the client); an environment's check also
`binding_unresolved` (a secret it names does not resolve). Another
status of the probe is ok: it is the API's to answer.

**Scoping in environments.** An image service's or job's pod template
names each of its bindings with its upstream and mode
(`PodTemplate.httpBindings`): a change of a binding's name, upstream or
mode, or of the bindings an object names, is a new template, a rollout.
An HTTP secret a variable references is such a binding, named by the
secret, its upstream and mode the pinned version's (the pin carries
them, [The deployment spec](#the-deployment-spec)); an object that gets
no binding has none in its template, as before ADR 0055, so that a
release of `ferund` changes no pod's template.
The rest of a binding, its options and its credential with its secrets'
pinned versions, is read from the instance's deployment whenever the pod
asks for its bindings (`env.RowHTTPBindings`): a deployment that pins a
new version of a binding's secret keeps the pods (`in place`), and the
kept instance, moved to it, is sent its bindings again; so does a
deployment that pins a new version of an HTTP secret whose upstream and
mode stay, whose binding is read the same way (`OpenCredential` of the
pinned version, its definition's hash the pin). A secret a
binding names enters no container's environment unless a service's env
names it itself; an HTTP secret's key enters none. A binding whose resolved secret is no valid value (a
header value with a line break) is given to the pod without its
credential, so that its names and version are the same in its clear part
and in what its `feos-authn` gets, which answers its requests 503
`binding_invalid`; it is logged, a plan warns of it
(`bindings.<name>.credential`, the check's words, never the value), and
the check says why.

**Incidents** (ADR 0028 §6). A pod's requests through its bindings are
the sink's records ([sink.md](sink.md#a-pods-egress-records-adr-0028)):
`ferund` keeps none of them as activity. Of the audit events `feosd`
publishes of them (kind `http_request` or `http`, `feos-authn`'s `http`
records; `http_end` it drops) it counts, in the batch's transaction and
so once each, those of a sandbox's pod that name a binding and count
below, per pod, binding and minute of the database's clock at their
arrival (`http_egress`), and keeps the newest ten records of each pod's
binding (`http_egress_records`); the leader's loop `env-bindings` (30 s)
deletes both after ten minutes by the database's clock. That loop
reads, for every environment with bindings, its pods' counts per binding
of the current minute and the five before it. A binding's requests are those the upstream answered and those
`feos-authn` refused because the upstream could not be reached
(`unreachable`, `tls`) or no token could be had
(`credential_unavailable`); its refusals for the pod's own mistakes
(`denied_path`, `unknown_binding`, `rate_limited`, `misdirected`,
`method_not_allowed`, `bad_request`) and of the platform's
(`denied_destination`, `not_ready`, `binding_invalid`,
`audit_unavailable`) count for none. With at least five requests it
opens, on the object `binding/<name>` of the environment's latest
deployment (its bindings are those stated in its spec and the HTTP
secrets it pins, by name):

| Condition | While more than half of the requests |
|---|---|
| `token_failing` | had no token (`credential_unavailable`) |
| `credential_refused` | were answered 401 or 403 by the upstream |
| `upstream_failing` | were answered 429 or 5xx by the upstream, or did not reach it (`unreachable`, `tls`) |

One condition at a time, in that order. The evidence is `egress`:
`{windowSeconds, requests, refused, failing, tokenFailed, records}`, the
newest ten kept records of the binding's requests within the window,
each with the pod's ID. Every pass that sees an open incident's
condition hold records it (`held_at`, the database's clock). An
incident closes only once its condition has not held for a whole window
(also without requests), so that a share around a half does not open
and close it by turns, and at once when its binding is gone. A
condition that holds again within an hour of its incident's close, on
the same deployment, opens that incident again (`closed_at` cleared, its
summary and evidence the new ones) instead of a new one. The loop
deletes a binding's incidents 30 days after they closed.

**Use.** `GET /api/v1/environments/{env}/bindings/usage?window=24h|1h`
(project class, read on the environment; 24 h when no window is named,
another a 400) says what the environment's pods sent through each
binding in the window that ends now, and who sent it, for the console's
view of where a credential lives: every binding of the latest
deployment (those stated in its spec and the HTTP secrets it pins), an
unused one with zeros, and every other one its pods'
requests named (a sandbox's own set, its environment's credentials), by name.

```json
{"window": "24h", "unavailable": "…", "truncated": false,
 "bindings": [{"name": "erp", "requests": 1204, "refused": 2, "failing": 0, "tokenFailed": 0, "blocked": 1,
   "lastAt": "2026-11-19T10:02:03Z",
   "lastProblem": {"at": "…", "status": 403, "code": "denied_path", "message": "…", "traceId": "…"},
   "users": [{"kind": "service", "name": "api", "requests": 1200}, {"kind": "sandbox", "name": "<id>", "requests": 4}]}]}
```

`requests` is every request through the binding, feos-authn's refusals
among them; `refused` those the upstream answered 401 or 403 (its
credential refused), `failing` 429 or 5xx, or not reached (`unreachable`,
`tls`), `tokenFailed` those without an OAuth token
(`credential_unavailable`), `blocked` feos-authn's other refusals
(`denied_path`, `rate_limited`, `misdirected`, `method_not_allowed`,
`denied_destination`, `not_ready`, `binding_invalid`, …): the classes of
the incidents above, and the refusals they leave out. A request no
binding matched (`unknown_binding` without a name) is of none.
`lastAt` is the newest request's start (`""` for none), `lastProblem` the
newest of the four classes (`null` for none), with feos-authn's code and
message for a refusal of its own (`""` for the upstream's answer), and
`users` the services, jobs (by name) and sandboxes (by ID) that sent
them, the most first. The numbers are the sink's, counted from the pods'
egress spans in the trace index ([The sink](#the-sink),
[traces.md](traces.md#reading-the-bindings-requests)), with the caller's
token or session; `ferund`'s own counts (`http_egress`) last ten minutes
and serve the incidents alone. Without `--sink-url` or a credential to
pass on, and when the sink fails or is older than the route, the
bindings are answered with zeros and `unavailable` says why (200, never
a 503: the list is the bindings' and stands without the numbers);
`truncated` says the sink left span names or users beyond its bounds
uncounted. A request is counted once its answer ended (its span comes
with its `http_end`, ADR 0028), at most 5 s after, and for as long as
the trace index keeps it (`--trace-retention`, 30 days); a pod killed
mid-request leaves no span, and the spans beyond a project's trace quota
(`--trace-quota`) are not kept, nor counted.

### HTTP secrets of an environment

An HTTP secret ([ADR 0055](../adr/0055-a-secret-is-a-value-or-an-http-api.md),
what [ADR 0033](../adr/0033-credentials-of-an-environment.md) called a
credential of the environment) is an HTTP API's definition that an
environment states once and its workloads use by name: its origin, its
CA, how the code calls it (the mode), the forwarded host, the path
prefixes, the rate limit and its authentication, the `credential`, of
one of the four kinds of a binding (`internal/bindings/credentials.go`,
`internal/store/env_credentials.go`). Environments share none. It is on
with the HTTP bindings. A secret of an environment is a value
([Secrets](#secrets)) or an HTTP secret: one name space of both, and a
secret's kind does not change.

| Method and path | Need | Answers |
|---|---|---|
| `GET /api/v1/environments/{env}/secrets` | read on the environment | `{secrets}`: both kinds, by name ([Secrets](#secrets)); an HTTP secret's item is its latest version as below with `"type": "http"` |
| `GET /api/v1/environments/{env}/secrets/{name}` | read on the environment | one item of either kind; 404 `no_secret` |
| `PUT /api/v1/environments/{env}/secrets/{name}` `{"type": "http", upstream, mode?, caPem?, pathPrefixes?, forwardedHost?, rateLimit?, credential}` | write on the environment | 201 the item of a new version, 200 the same definition again; 400 for a `value` beside the definition; 422 as a binding's PUT; 409 `secret_kind` for a value's name ("secret s4 is a value; a secret's kind does not change: delete it and make a new one"); 409 while the environment is being deleted |
| `DELETE /api/v1/environments/{env}/secrets/{name}` | write on the environment | 204; 409 `secret_in_use`, naming its users; 409 while the environment is being deleted |
| `POST /api/v1/environments/{env}/secrets/{name}/check` | write on the environment | the preflight: of the latest version (404 `no_secret` without one), or of `{binding}`, a draft that is not stored (its `type` `http` allowed); `{probe}` optional; a draft the rules refuse answers 200 with the result's `error`, as `/api/v1/http/preflight` does, a body that is no draft 400; 409 `secret_kind` for a value; 409 while the environment is being deleted |
| `GET /api/v1/sandboxes/{id}/secrets` | read on the sandbox's environment | `{secrets}`: the HTTP secrets the sandbox names |
| `PUT /api/v1/sandboxes/{id}/secrets` `{secrets}` | write on the sandbox's environment | the same, after the whole list is stated; 422 `secret_kind` for a value secret, `no_secret` for a name its environment has no secret of |

An item: `{name, type, version, createdBy, createdAt, upstream, mode,
caPem, pathPrefixes, forwardedHost, rateLimit, credential, usedBy}`,
`upstream` its origin, `mode` and `rateLimit.burst` explicit
(`rateLimit` null for none), the header names canonical, every secret
field `{"set": true}`; `usedBy` `{sandboxes, objects, bindings, latest,
deployed}`: the environment's sandboxes that name it, the services and
jobs of its latest deployment that get it (`service/app`: by a variable
that references it, or a binding stated in the spec that names it), the
bindings of the latest or deployed deployment that name it
(`credentialRef`), and the versions the two deployments pin (0: none).

The credentials' routes of ADR 0033 stay one release as aliases on the
same data, with their words and codes (`no_credential`,
`credential_in_use`, a sandbox's `credentials`):

| Method and path | Need | Answers |
|---|---|---|
| `GET /api/v1/environments/{env}/credentials` | read on the environment | `{credentials}`: the latest version of each, with `usedBy` |
| `GET`, `PUT`, `DELETE /api/v1/environments/{env}/credentials/{name}`, `POST …/{name}/check` | as the secrets' | the item without `type`; 404 `no_credential`; 409 `credential_in_use`; a PUT's 409 `secret_kind` as the secrets' |
| `GET`, `PUT /api/v1/sandboxes/{id}/credentials` `{credentials}` | as the secrets' | `{credentials}`; 422 `no_credential` |

A PUT's body is a binding of a sandbox's set without its name (the
path's): upstream, mode, CA, path prefixes, forwarded host, rate limit and
credential, checked by the same rules and the destination rule. Every
write that changes the definition makes version n+1 (`env_credentials`,
one row per version, the credential sealed and bound to the environment's
ID, the name and the version), n the highest version the name ever had in
the environment, a deleted one's too (`env_credential_names`), so
that a number never names two definitions and a pin of a deleted version
finds none; the same definition again makes none. A
secret field sent as `{"set": true}` keeps the latest version's value, so
that a GET's answer, edited and sent back, keeps the secrets it did not
touch; keeping a field the latest version has not (another kind, a header
it lacks) is a 422. **The key is bound to its API**: it keeps one only
while the origin (the upstream, canonical), the CA (but for the white
space around it) and the token URL are the latest version's: a write
that changes any of them is a 422 "re-enter the secret fields when the
upstream, CA or token URL change", so that write on the environment,
which reads no secret, never sends a stored one elsewhere. The mode, the
forwarded host, the prefixes and the rate limit change while keeping it:
the key goes to the same API. A check's draft takes `{"set": true}` the
same way, so that a form can be checked before it saves. No answer
carries a secret: each answers `{"set": true}`. An HTTP secret goes with
its environment; a rename keeps it.

**One name space.** A write of an HTTP secret checks, under the
secret's advisory lock (`LockEnvCredential`), that no value secret of the
environment holds the name (a version that is not deleted), and a
value's write, under its environment's lock, that no HTTP secret does:
409 `secret_kind` either way. Migration `0040_secret_kinds.sql` makes it
the database's rule as well: a trigger on the inserts of `env_secrets`
(but a system secret's or a deleted version's) and of `env_credentials`
takes the same advisory lock and refuses a name the other kind holds,
its error the constraint `secret_kind` (`store.SecretKindConflict`),
which ferund answers as the 409; the migration refuses to run, naming
them, while a name of an environment is both.

**A sandbox** names HTTP secrets of its environment at its create
(`secrets`, or `credentials`, its alias; not both) or by the PUT
(`sandbox_credentials`); each must be one of its environment's (422
`no_secret` otherwise, also for another environment's, 422 `secret_kind`
for a value), two must not make the pod resolve one name, and none may
share a name with the sandbox's own set or a name an environment gives it
(409 `name_taken`). Its pod gets each at its latest version as a binding
named by the secret, beside its own set; its bindings' version covers
both, so a new version moves it: the PUT that wrote it makes the
interception CAs each such sandbox needs and pushes the pod its clear
part, and its feos-authn fetches the new definition. Nothing restarts.

**A service or job** gets an HTTP secret by a variable that references
it, `{"secret": "s4", "key": "url"}` (or `"host"`), and its pods get it
as a binding named by the secret ([The deployment
spec](#the-deployment-spec)): the variable is `http://s4` in the name
mode and the API's origin, `https://<host>`, in the intercept mode (`key:
host`: `s4`, or the API's host), never a field of it. An apply pins the
latest version, `"secrets": {"s4": {"version": 2, "type": "http",
"upstream": "https://api.example.com", "mode": "name"}}`, whose upstream
and mode decide whether a pod is another; the pods get the pinned
version, opened when they ask for their bindings. A newer version reaches
the environment's services with a deployment that moves the pin: in
place unless the upstream or the mode changed, which replaces their
pods. An attached service's variable renders the same, and the service
has its sandbox's bindings: a sandbox that does not name the secret is a
warning.

**A binding stated in the spec** may name an HTTP secret instead of
stating one: `{"credentialRef": {"name": "github"}}` (ADR 0033), with no
other field of its own, pinned with the version's upstream and mode in
the normalised binding. Since ADR 0055's release 2 a new plan refuses
such a binding, and an inline one, with the error "bindings in the spec
give way to HTTP secrets (ADR 0055)" at `bindings.<name>`, whose remedy
is the HTTP secret of its name and a variable, but for one the current
deployment has unchanged (normalised alike, a `credentialRef` by its name
alone), so that a deployment that changes something else leaves an
environment not yet converted as it is. A stored deployment's spec, a
revert's and a clone's of its source's deployment, takes them with the
warning of the same words: it runs what it ran. A binding and an HTTP
secret a variable references of the same name are an error.

**A clone** copies the HTTP secrets its request names in `secrets`
(`{"s4": {"copy": true}}`, as a value is copied; `credentials`, the
alias, too): the source's latest version becomes the clone's version 1,
and the cloned spec's pins are dropped, so that the clone's apply pins
its own. One its variables reference that it does not copy is the
clone's finding at the first of them.

**A delete** is refused while a sandbox of the environment names the
HTTP secret or its latest or deployed deployment pins it; then every
version goes, and the name made again goes on from the number it had.

**The conversion** (ADR 0055, step 2). `ferund convert-bindings`
turns, for every environment that is not being deleted, each binding
stated inline in its latest deployment (not one that names a credential)
into an HTTP secret of the binding's name: its upstream, mode, CA,
prefixes, forwarded host and rate limit, and its credential with every
field that names a secret resolved at the version that deployment pins
(a literal stays a literal), written as a PUT writes one (every rule, the
destination rule among them, `createdBy` `ferund convert-bindings`). A
name a secret of either kind holds is skipped and said. It writes no
deployment: the next deployment of each environment references the
HTTP secrets, and until then its pods keep their bindings. Without
`--apply` it prints what it would make. Each line names the environment,
the binding, the upstream, the mode and the credential's kind and the
outcome, never a value; a binding it cannot convert is a line and the
command's exit 1 after the others. It reads the flags and variables of
`serve` for the database (`FERUN_DATABASE_URL`, and
`FERUN_DATABASE_AUTH` where the release signs in by IAM), the key
(`FERUN_SECRET_KEY_FILE`) and the destination rule (`FERUN_DENY_PREFIX`),
so that it runs in an instance's container:

    kubectl -n ferun exec deploy/ferund -c ferund -- /ferund convert-bindings
    kubectl -n ferun exec deploy/ferund -c ferund -- /ferund convert-bindings --apply

**Rolling it out** (migration `0040_secret_kinds.sql`, additive but for
its trigger: the release before neither reads nor writes the kinds).
Before the roll, no name of an environment is both a secret and a
credential (the migration refuses otherwise, naming them). The release
changes no pod: an object that references no HTTP secret has the
template it had, and a stored deployment's bindings resolve as before.
During the roll an old instance's write of a name the other kind holds
fails with a server error (the trigger), and an old instance answers no
`/secrets/{name}` GET, no `type` and no sandbox `secrets`. Release 2,
which refuses bindings stated in a new plan (and then a sandbox's own
set's PUT), follows once `convert-bindings` has run and the clients reference
HTTP secrets and name them in their sandboxes; it needs no migration,
and a stored deployment and a set stated before keep running.

The migration of ADR 0033's credentials (`0035_env_credentials.sql`)
refused while the projects' credentials held a row, in the table
`tenant_credentials` that `0041_projects.sql` drops <!-- KEEP-TENANT: a name of before ADR 0061 -->
with the same refusal; a stored deployment whose binding names a credential
in the field `tenantCredential` still reads, as a binding without a <!-- KEEP-TENANT: a name of before ADR 0061 -->
credential: its pods get the binding without one, and a revert or a
clone of it is refused with a finding at the binding.

### The management UI

`web/` is a React app built with Vite into `go/internal/ui/dist`, which
ferund embeds; only `dist/.keep` is committed, so the module builds
without npm, and such a build answers the UI's routes with 404. It shows
projects with their members and tokens, sandboxes with their activity, network and
access, nodes with their certificates and capacity, join tokens, and
instances with the leader, and signs people in through `/auth/`. A
project's delete asks with the number of its sandboxes and environments
("delete with 2 sandboxes and 3 environments and their data?") and says
that its environments' addon data goes with it. A table
too wide for the window scrolls sideways in its own box; the nodes'
table fits a 1280 px wide window, and its memory bar fills by, and is
labelled with, the host's memory in use against its total. Its node
connections are those to the instance that answered, which with several
replicas need not be the one a node dialled; so it calls a node not
connected only when the node is down or removed. An instance is shown
live, stopping while it stops but still writes its row (it serves on),
or gone once its row is older than 15 s; the API's `live` and `fresh`
say which, on the database clock.

The UI is the projects' console ([ADR 0031](../adr/0031-people-in-ferun.md)).
`/auth/me` decides what it offers (`web/src/people.js`): an operator gets
the operators' pages (projects, nodes, join tokens, instances) and acts
in every project as its admin; everyone
else gets their projects with their roles ("Your projects", a new one with
`POST /api/v1/projects`), never an operator's page, and the UI calls no
admin route for them. The browser keeps no project token: every project
page calls with the session and names its project in `FeRun-Project`,
and never sends `FeRun-Person`; the tokens an earlier UI kept in
`localStorage` (under the key `OLD_TOKENS_KEY` of `web/src/storage.js`)
are removed at sign-in. The topbar holds where one works, the search (⌘K) and the
person's menu (the architecture page, light or dark, sign-out). Where
one works is a switcher at the head of the topbar's trail, in two
columns: a project, from the person's projects with their roles, and one
of its environments (the right column lists the environments of the
project chosen on the left); for operators also the platform (fleet:
nodes, ingresses, control plane, join tokens; accounts: projects,
people, integrations, accounts). Choosing another environment keeps the page open (prod's logs
lead to stage's logs). The sidebar picks the thing, the tab bar how to
look at it. In an environment the sidebar shows the environment as a
card (its name, a suffix of 8 hex digits that FeCode adds dimmed; its
state; its host) and below it its objects by kind, each with the dot of
its state and, only while something is wrong, what (`1/2`, `failed`);
the project is one entry at its foot. The environment is the open one,
else the one last open in this browser, else the project's first, since
people use the UI in an environment; its status is read once for the
sidebar and the page (`web/src/envstatus.jsx`, every 3 s while one of
its pages is open). An environment's views are its tab bar
(`ENV_LENSES` in `web/src/routes.js`): overview, activity, logs,
traces, traffic, reachability (the deployed deployment's
`reachability`, ADR 0034: per object who reaches it and by which
reference, what it reaches, its egress; the sandboxes and running jobs
with their `reaches`) and settings; Activity has the deployments and the
incidents as pages of its own, besides everything in one list, and
Settings the general page (the environment's name, ID, labels; clone
and delete) and the domains and access.
An object's page (`…/objects/<kind>/<name>[/<view>]`) has the views the
object has: overview, logs, traces and traffic (a service), and config
(its definition, its row of the reachability, the routes to it, who
uses it). Picking another thing
in the sidebar keeps the view where the thing has it: from prod's logs
to api's logs and back; an object's logs under the environment's Logs
(`…/logs/<kind>/<name>`) redirect to its page's. The overview says
first what needs someone, in a sentence with its evidence and the next
step: each open incident with the end of its log and the way to its
object, a failed or running rollout with its reason, else that every
object matches the deployment; then the traffic of the last hour and
where the environment is reached, the objects as cards, the bindings
and the recent activity. A state is said once. An object's overview
says first what is wrong with it (its open incident, else its first
instance that exited with the end of that replica's log), then its
instances, its traffic and the deployments that changed it. New
deployment opens the builder. While none of an environment's pages is
open the sidebar shows the project's pages (`PROJECT_NAV` in
`web/src/people.js`): Home, the environments, the project's domains,
jobs and sandboxes (last: agents use sandboxes through the
API and FeCode, people rarely through the UI), then Project settings, one
entry whose pages (people, tokens, usage, general) are tabs. An
environment's Secrets view (`…/secrets[/<kind>/<name>]`, a tab of its
own between Reachability and Settings; kind `secret`, `binding` or
`addon` and a name point at a row) shows every key its workloads reach
once, grouped by where it lives (ADR 0055, `web/src/views/access.js`):
**by identity** (an addon whose type admits a workload by its
certificate, the catalog's `byIdentity`), **at the node** (the HTTP
secrets; value secrets only image pulls name; bindings still stated in
the latest deployment's spec, marked "in the spec — becomes an HTTP
secret", with the value secrets they hold in their row; bindings a
sandbox's own set stated, from their requests), **in the container**
(value secrets a variable references, addons' passwords) and **unused**
(value secrets nothing references). An HTTP secret's row has its URL,
how the code calls it (`http://<name>` or the API's own name,
intercepted), its authentication's kind, who uses it (the services and
jobs of the latest deployment with their variables, the version the
deployments pin; the sandboxes, at the latest), its last 24 h from
`…/bindings/usage`, Check and Move to vN, a plan and an apply of the
latest deployment's spec with the pin moved. A value secret's row has
its uses, its version against the pin, missing when the spec names it
without a value, Set value and Delete. Add secret asks the kind first:
an HTTP API the platform calls with the key (recommended for an API)
opens the HTTP secret's form, a value the code reads asks for a name
and a value. An HTTP secret's pages are `…/secrets/http/new |
/<name>[/edit]`: the form runs the preflight before it saves (the
draft's check, its kept secret fields the stored ones; a change of the
origin, CA or token URL asks for every secret field again), the page
checks the stored version, lists the sandboxes that name it (added and
removed there) and the services and jobs whose variables reference it
with the versions their deployments pin, and deletes it. The mark
`offloaded` reads "at the node"; the word credential names only the
authentication inside an HTTP secret. In the builder a variable's value
is a typed choice: text, a secret value, the URL or the host of an HTTP
secret (`{secret, key}`, from the environment's HTTP secrets), an
addon's output, a service's address; no form makes a binding: one still
in the draft shows read-only with what becomes of it and can be
removed. A new sandbox names HTTP secrets of its environment
(`secrets`); its page's Secrets tab lists them, each at its latest
version, with add and remove (`PUT …/sandboxes/{id}/secrets`), beside
its cluster and SSH access and its registry login.
Settings keeps General and Domains & access; the credentials' paths of
old (`…/credentials[/…]`, `…/secrets/credential/<name>`) lead to the
Secrets view and an HTTP secret's page. Home and the environments, domains,
people, usage and settings go to every member; the project's sandboxes
and jobs pages and the tools' reference with a project grant, an
environment's sandboxes and jobs with a grant on it (ADR 0035); tokens to
its admin. The UI is set
in FeCode's face and forms (IBM Plex Sans at 15 px, cards with 12 px
corners); names are in the text's colour, icons grey, and colour is kept
for states and for a count that needs someone: on Home, open incidents,
domains in trouble.
Home lists first what needs someone, each item with the page that fixes
it (`web/src/attention.js`): the environments' open incidents, a failed
deployment without one, sandboxes `failed`, `lost` or `unknown`, domains
whose state needs someone, open invitations that end within 48 h, and
limits from 80 % of their quota; then the environments, the most
recently active sandboxes and the use against the limits. One summary
per project (`web/src/summary.jsx`, every 15 s) reads the lists for Home,
the counts and the search; the open incidents one by one for at most 8
environments, the rest by their count. ⌘K (or Ctrl+K) searches the
pages, the person's projects and the project's things by name or ID (a
prefix of a sandbox's ID too), and opens "prod#13" or "prod 13" as
deployment 13 of prod (`web/src/search.js`). A page hides the actions
the role lacks, and takes the roles from `/auth/me` alone: a project's
`role` and each environment's `role`, `plan`, `delete` and `protected`
(`envEntry`, `envCan`, `mayPlan` in `web/src/people.js`), never a rule
of its own; it reads `/auth/me` again after a make, clone, rename,
delete, protection or grant change, and once more when an environment
it opens is not listed yet. ferund decides anyway, and a 403
`role_required` reads "Your role does not allow this: it needs write on
this project.". On a protected environment the environment's head says
it is protected; whoever may plan there but not deploy gets a builder
that plans and applies nothing, sets no secret and says why
("protected: deploying here needs a grant on this environment, or admin
on the project", `PROTECTED_DEPLOY`). A
person with grants on environments alone opens a project at those
environments. A Basic sign-in (`--admin-users`) has the operators' pages
but no project's: the project routes take a person's session or a token.

The people's pages call the routes of members, invitations, tokens and
quotas (`web/src/api.js`): `GET /api/v1/project/members`, `PUT|DELETE
/api/v1/project/members/{person}/grants` (`{role, environment?}`, `?environment=`),
`POST /api/v1/project/leave`, `GET|POST /api/v1/project/invitations`,
`DELETE /api/v1/project/invitations/{id}`, `GET /api/v1/invitations/{token}`
and `POST …/accept` (the session's, no project header), `GET|POST
/api/v1/project/tokens` (`{label, role, environment?}`), `DELETE
/api/v1/project/tokens/{hash}` and `GET /api/v1/project/quota` (`{limits,
use}`, each `{sandboxes, environments, runningJobs, vcpus, memoryMib}`).
A ferund without one answers 404 "no such route", and the page says it
is not available; the quota card on a project's overview is left out. An
invitation is shown once as a link, `/invite/<token>` (or the answer's
`url`); opened signed out, the sign-in returns to it, and the signed-in
person accepts it with a click, a project's or an account's.

The People page of a project (`/projects/<t>/members`) lists the
integrations beside the people, with their roles and who granted them,
and grants one from `GET /api/v1/integrations` (`PUT
/api/v1/project/integrations/{integration}/grants`). The role of a member
or an integration, on the project or on an environment, is changed in
place, a member's own not; an admin of one
environment grants on that environment alone. FeCode links to it as
`/projects/<t>/members?integration=<name>`, which opens the grant with
that integration chosen, and to `/projects?new`, which makes a project,
on an account the person chooses among `/auth/me`'s open ones,
`default` first. An environment's Settings hold its **protection** (ADR
0060, `ProtectBox` in `web/src/views/EnvTabs.jsx`): its state and the
rule in words, and for an admin of it Protect… or Lift protection. The
Protect dialog is modal: it reads `GET …/principals`, names who loses
write, offers a grant `write` on the environment to every principal of
a kind with a grant route that does not hold `write` there already
(neither a project admin), ticked for those who lose write, gives the
ticked grants one after the other and then protects; a failure stops
it, the grants given stay and the environment is not protected. The
project's General settings show its account and its moves (`GET
/api/v1/project/account`), and its admin moves it to another open
account they may use. Where `/auth/me` says the project's `delete`, they
offer Delete project: a modal dialog that asks for the project's name
and sends it as `DELETE /api/v1/project` (`DeleteProjectDialog` in
`web/src/views/ProjectPages.jsx`), then reads `/auth/me` again and goes
to the projects; a refusal stays in the dialog and changes nothing. `/accounts` lists a person's accounts (an
operator's: every one, to make, change, close, reopen and delete one
that never held a project), `/accounts/<a>` an account's page (its
projects with their makers, admins and use, the moves, its people and
invitations), and `/integrations` is the operators' registry of
integrations (register, change, disable, enable, remove; a name already
registered is edited, not registered again).

In a project the UI shows its environments
(`/projects/<t>/environments[/<env>[/<tab>]]`), and in each what runs in
it (ADR 0035): the list, with label filters; an environment's overview
(its rollout, its
objects by kind, a row each with its image, ready replicas, last hour's
traffic, restarts and the deployments it runs, the instances folded
under it, its routes, its open incidents, its sandboxes and its newest
jobs made by a call, and a line that counts its keys and leads to its
Secrets view, where they are); an object's page
(`…/objects/<kind>/<name>`: on its overview a service's and a job's
keys counted by where they live, with each binding whose upstream
refused or failed in the last 24 h, its instances with the node a link
for operators only, its incidents, and the deployments of the last ten
whose diff changed it, one read each; in its Config its definition as
the latest deployment's normalised spec has it, its environment with a
secret at its pinned version and references as links, then a service's
and a job's Secrets: its identity (its SPIFFE ID and when its pods'
first certificate ends, from `…/identities`; unfolded, the
certificate: the subject with the pod in the CN and the workload in
the OU, the URI, the issuer, the key, which part each addon by identity
reads, and each pod's serial, issue and end) and a row per target it
reaches, by where the key lives (an HTTP secret a variable references,
with its upstream, how it is called, the pinned version and its last
24 h; a binding still stated in the spec; a variable from a value
secret; the registry login; an addon), its environment table showing
`{secret, key}` as "url (or host) of HTTP secret <name> v<pin>",
then its reachability, the routes to it, who uses it);
its deployments with their tags, annotations, diff and spec (which it
exports as a file); its incidents
with their evidence, also what a deployment past its deadline waited for;
its jobs made by a call (`…/jobs[/<id>]`, in Activity: the runs to
completion with their phases, a new one with the command one argument
per line and secrets never shown again, a run's log tail, result,
cancel and delete); its sandboxes (`…/sandboxes[/new | /<id>[/<tab>]]`:
the list, a new one, a sandbox's page);
and an object's logs, where the 501 of a node that serves none and the
409 of a paused instance are messages, not errors; its traffic per
service (`…/traffic`, 1 h or 24 h) and the ingress's records
(`…/access-logs`); its secrets' names and versions, a new value (never
shown again) and a delete; its domains and access (publish with a host
label, the bound domains, a route token minted and shown once, all
revoked at once); and its settings (a clone, the delete). The writes
beside the builder follow the role on the environment: a revert (to
the deployed deployment from the head when the latest failed, or to any
earlier one), tags, a service's restart, a job's run and a binding's
check with `write`, as are a sandbox's changes, a job's run, cancel
and delete, and route tokens; public, the host label and protection
with `admin`. The sidebar lists, under the environment, its objects, the
jobs made by a call that are on their way, and its sandboxes (many
hibernated ones folded into one entry). The project's former pages of
sandboxes and jobs (`/projects/<t>/sandboxes[/<id>[/<tab>]]`,
`/projects/<t>/jobs[/<id>]`) lead to their environment, which `GET
/api/v1/sandboxes/{id}` and `GET /api/v1/jobs/{id}` name. It polls (the
list every 4 s, an environment every 3 s, its sandboxes and jobs every
4 s while one of its pages is open, the rest every 5 s) and reads no
secret's value.

The project's domains (`/projects/<t>/domains[/<id>]`) show each claim
with its state in words and its way (claimed, verified, bound, routed,
certificate, served, from `domains.Derive`'s states), the records to
set with what DNS answers now (`found`), the check, the binding (admin
on the environments), the certificate and the delete; the claim needs
admin on the project. Usage
shows the quota's use against each limit and where vCPUs and memory are
booked; Settings the project, the role and leaving it. A sandbox's page
says its state in words with what it costs, and its Connect tab mints a
token (shown once) beside the MCP address, ready snippets and the
tools' reference; a new sandbox is made in the environment open, and
takes what it reaches of it, its egress, image credentials and the
environment's credentials. A credential's form runs the preflight before
it saves (the check of the draft, its kept secrets the stored ones), its
page checks the stored version, lists the environment's sandboxes that
name it and its bindings with the versions they pin, and moves the
environment to the latest when its latest deployment pins an older one
(a plan and an apply of that deployment's spec with the pin moved).
Everything about credentials needs a grant on the environment, read to
see and write to change. The platform's pages add the ingresses, every person
(disable, enable), the integrations, the accounts, a project's limits,
zone and account (a move), and join tokens of kind `ingress`.

The Edit action (the route's tab `builder`, `…/builder/<kind>/<name>`
for one object's form, which an object page's Edit opens; its page is
titled New deployment, under the environment's name) and
`/projects/<t>/new-environment` are the deployment builder (ADR 0032), the
main part that writes: a draft, a spec and its base, from the latest
deployment, empty or an imported file, kept in the browser's local
storage per project and environment (`ferun-draft:<project>/<env>`,
`ferun-draft:<project>/` for a new one; in memory where storage
refuses). It is edited in forms, as cloud consoles edit a service: a
list of the spec's objects by kind (services, jobs, addons, routes,
bindings, secrets), each with a one-line summary and its change against
the base, and beside it the selected object's form in sections (a
service's container, variables, scaling and resources, health check,
credentials and bindings, rollout), a variable's value a typed choice
(text, a secret, an addon's output from `GET /api/v1/addons` or a
built-in list where ferund answers none, a service's address); or as
JSON text. No graph. It plans 500 ms
after every change, one plan in flight, shows each finding at the
object and field its path names and the diff against the base, and
applies with the base and a message it proposes from the diff, after
it wrote the plan's `images` pins into the draft (a ferund that answers
none pins at apply); `deletes data` and `recreates (downtime)` are asked
again, and a `409 base_mismatch` rebases the draft object by object onto
the current deployment, with the conflicts to decide. A secret's value
goes to `PUT …/secrets/{name}` at once and the draft pins the version it
made; a new environment's values stay in the page until its first apply,
which creates the environment (with an ID the draft keeps, so that a
repeat is the same create), writes them, and applies deployment 1. A
binding of a credential of the environment (ADR 0033) is added from the
service's form and ticked on it; a new environment has none until it
exists. The draft's operations are pure modules beside
`views/envs.js` (`draft.js`, `refs.js`, `fields.js`, `findings.js`,
`rebase.js`, `pins.js`, `catalog.js`, `planner.js`). Below 900 px the
list is the first screen and an object's form opens at full width. The
role decides what it offers (`people.js`, `mayBuild`, `mayPlan`): "New
environment" needs `write` on the project, a change of an environment
the effective `write` on it as `/auth/me` answers it, an attached
service `write` on the project; where `/auth/me` says `plan` but not
`write` (a protected environment's project writer) it plans, but applies
nothing and sets no secret; below that the builder shows the latest
deployment's spec read-only, plans nothing, applies nothing, writes no
secret and stores no draft. The
instance tables fit a 1280 px wide window. Its tests read the fixtures
of ferund's API tests (`go/internal/api/testdata/ferun`).

Beside the UI, the build carries the architecture page,
`web/public/docs/index.html`: FeRun and FeOS on one page with their
diagrams, a snapshot of these documents, served without sign-in at
`/docs/` (`/docs` redirects there), in the UI's theme (`ferun-theme`,
dark by default) with a toggle of its own. A directory of the build with an
`index.html` of its own is served as that page; every other path that
names no file gets the UI's `index.html`.

## Environments

An environment ([ADR 0018](../adr/0018-environments-and-deployments.md)) is
a project's set of typed objects that run together: services, jobs,
addons, routes and secrets, each with a DNS label for its name. It
changes only by deployments, numbered from 1 per environment and never
changed: a deployment holds the whole desired state as a spec, the deployment
it was made on, who made it, why, and annotations of the caller's. The
controller brings each environment to its latest deployment and keeps it
there. FeCode drives environments for its projects' applications
(FeCode's ADR 0008); the management UI reads them.

### The environments' packages

| Package | What it is |
|---|---|
| `env` | the service: plan, apply, revert, object changes, clone, deployments, tags, secrets, status, incidents, logs, the route door and its tokens; the wire bodies and error answers; `New`, `Run`, `Loops` |
| `env/spec` | the deployment spec: types, strict parse, validation, normalisation, diff, merge patch, hashing |
| `env/addons` | the addon blueprints and their registry |
| `env/ctl` | the controller: its leader loops, the Ensure pool, probes and restarts, attached services, security groups, name tables, the engine's prepare hook, secret resolution |
| `env/envdeps` | the interfaces both reach the instance through (`Engine`, `Runner`, `Ports`, `Sealer`) and `SecretAAD` |

`store/env_*.go` hold the queries, `api/environments.go` the routes.
`server.New` builds the service after the streams, with the engine, the
tools' runner and the port door (`Streams.Forwarder`), each picked up by
its type, and the sealer when `--secret-key-file` is set, then sets the
engine's secret resolver and prepare hook to the controller's. What is
missing is named in one log line at the start, "environments run without
some parts": without the runner, attached services and exec checks fail;
without the port door, http and tcp checks and the route door; without
the sealer, secrets and addons.

### Instances are sandbox rows

Every pod of an environment, a service's replica, an addon, a job's run,
is a row of `sandboxes` with `instance` set (`0032`; before it,
`environment_id` alone marked an instance): the engine places,
creates, syncs, moves, pauses, hibernates and deletes it as any sandbox,
with its ops, bookings, tombstones and holds. Every other row is in an
environment too, a sandbox or a project's job's pod ([Sandboxes and jobs
in an environment](#sandboxes-and-jobs-in-an-environment)), so a query
of an environment's instances asks `environment_id` and `instance`;
`store.Sandbox.IsOwn` tells a project's own sandbox. `0006` adds five
columns:

| Column | What it is |
|---|---|
| `environment_id` | the row's environment, not null since `0032`; fixed |
| `instance` | (`0032`) the row is an instance of it; fixed, never with `project_job` |
| `pod_template` | `model.PodTemplate`: the pod's command, env (literals, secrets by name and version, or parts of both with a URL's userinfo escaped), volumes, mounts, security groups, name tables, its egress by name (`restrictEgressNames`, `egressDomains`, ADR 0034 revised) and labels; fixed, but that the begin of a pod's next create or restore drops the first version's `sg-` groups from it (`store.DropLegacyGroups`). NULL: a pod without one (sleep infinity, feosd's default group) |
| `pin_node` | a create goes to this node alone; a start or resume goes to the row's own node anyway, where its pod and volume are, and a restore anywhere, its checkpoint carrying the volume; a pinned row avoids no node |
| `idle_after_s` | NULL: `--idle-pause`; 0: never; n: seconds |
| `address` | the pod's IPv6 address as last observed in CreatePod, RestorePod, GetPod and ListPods, cleared when the pod is gone or hibernated; a change sends `env-groups` in its transaction: every row is in its environment's groups |
| `log_labels` | (`0019`) the labels of the pod's container logs, sent beside the spec with its create ([The sink](#the-sink)); fixed |

A row with a template builds its pod from it: the container `main` with
the row's pinned image and the template's command (none: the image's
entrypoint and command run), its env resolved by the engine's secret
resolver (one that does not resolve fails the op before any pod call),
its volumes, mounts, groups and name tables, and the sandbox's labels
beside the template's `ferun.environment`, `ferun.object`
(`<kind>/<name>`) and `ferun.template` (the template hash). There is no
deployment label: an object a deployment does not change keeps its pods. Rows
are inserted with `idle_after_s` always written, IDs ferund mints ([Sandbox
IDs](#sandbox-ids)), and at least 256 MiB, the rows' floor,
which valkey's and nats's `dev` plans are raised to. `disk_gib` (`0038`)
is the row's disk of its own size, fixed, 0 for the guest's: an image
service's or job's `resources.diskGib` when it is larger than 8, which
the pod's spec carries (`Resources.disk_gib`) and the template hash
takes only when it is set, so that every template of before hashes as
it did.

Instance rows are no project's sandboxes: the project's listing and the
admin listing's `sandboxCount` leave them out, the project routes answer
them 404 `unknown sandbox <id>`, the sandbox-token doors `no such
sandbox`, and no sandbox token is minted for one.
A project with environments is not deleted: `DeleteProjectIfEmpty` waits
for them, `env-delete` marks the environments of a deleting project
deleting, and an environment's create, apply, clone and secret, and the
controller's instance insert, take the project's row FOR SHARE and refuse
a deleting one.

| Table | Holds |
|---|---|
| `environments` | owner, name (a DNS label, never a UUID, unique per owner), labels, `deployment` (the latest desired), `deployed` (the latest deployed), `deleting`, `gen` (the env group's version); `public` (its project's decision that the ingress serves it), `ingress_group` (set at its first publish and never cleared: its image services' pods name `ing-<sandbox id>`) and `host_label` (its default host's label, given at its first publish or chosen by its project, unique), public only with both ([Public environments](#public-environments)) |
| `env_deployments` | per number: the normalised spec, `base`, author, message, annotations (a string map, at most 4 KiB), `origin` (`apply`, `revert`, `clone`, `object`) with `origin_ref` (the number reverted to, `<env id>/<number>` of a clone's source, `<kind>/<name>` of an object change), `state` (`waiting`, `deploying`, `deployed`, `failed`, `replaced`), `reason`, start and end |
| `env_tags` | a tag's deployment, who moved it and when |
| `env_secrets` | one version of a secret, sealed; `system` for an addon's credential, `addon.<addon>.<key>`, never listed; soft-deleted |
| `env_instances` | the controller's view of an instance row: kind, object, replica, template hash, deployment, phase (`starting`, `ready`, `unready`, `exited`, `succeeded`, `failed`, `stopping`), restarts, the last 5 exits (starts that failed among them), probe failures, the next restart, an addon's provisioning hash, detail; `ingress_ports`, the ports its `ing-` group opens to the ingress as its node holds them ([Security groups](#security-groups)) |
| `env_job_runs` | one attempt of a job: template hash, deployment, attempt, phase, exit code, detail, the last 50 lines of its log, redacted and bounded ([Logs](#probes-exits-and-restarts)) |
| `env_attached` | an attached service: its sandbox and the incarnation of it the service last used, template hash, process ID, phase, restarts, the next restart, probe failures, the last exit, detail |
| `env_volumes` | an addon's volume (`addon/<name>`): ID, size, node, `provisioned`, holder, `addon_type` (fixed) and `data_version`, `deleting` |
| `env_incidents` | a condition of an object in a deployment: `rollout_failed`, `crash_loop`, `job_failed`, `no_capacity`, `addon_unhealthy`, `volume_unavailable`, `names_unserved`, or of a binding `credential_refused`, `upstream_failing`, `token_failing` (`attach_failed` is reserved), opened, closed, summary, evidence, when a binding's condition last held; one open per object, deployment and condition; a binding's deleted 30 days after it closed |
| `env_route_tokens` | the route door's tokens, as hashes |
| `host_labels` | every default host label ever given, per zone (`zone`: `''` for the apps zone, else the zone's name; key `(zone, label)`, `0029`): its owner, the project that first claimed it there and alone may claim it again, and the environment that has it, set free when that is deleted |

`hosts_written` of `env_instances` and `env_attached`, the hash of the
hosts block that ferund wrote into a pod before its names moved into
`feosd`'s resolver, is read and written by nothing since `0007` and goes
in a later migration: the previous version, which a rolling deploy runs
beside this one, still reads and writes it.

The states' words changed in three steps (ADR 0018, "The states'
words"), each safe beside the version before it in a rolling deploy.
`0021` added `environments.deployed`, kept equal to `realised` by a
trigger, and its version wrote the earlier words `pending`, `rolling`,
`realised`, `superseded` and `retiring` while reading both. `0022`
rewrote the rows to the new words, let the checks of
`env_releases.state` and `env_instances.phase` admit both, and dropped
`realised` and the trigger; its version wrote the new words and still
read both. `0023` rewrote what `0021`'s version wrote meanwhile and
lets the checks admit the new words only; it rolls once no instance of
`0021`'s version is left.

The deployments' word changes in two steps (ADR 0018, "The deployments'
word"). `0024` renamed `env_releases` to `env_deployments`, left a view
`env_releases` over it, which is updatable as its table, for the
version before, and gave `environments`, `env_instances`,
`env_job_runs` and `env_incidents` a column `deployment` beside
`release`, kept equal both ways by triggers (`deployment_sync`), with
`env_incidents_open_deployment` beside `env_incidents_open`; its version
reads and writes the new names only, and still stored a deploy job's
`on` as `release`, the word the version before knows. `0025` rewrote
the stored specs' `"on": "release"` to `"deploy"` and dropped the view,
the triggers, their function, the `release` columns and
`env_incidents_open` on `release`, whose name the index on `deployment`
took; its version stores `deploy`, and both versions take a deploy job's
`on` in either word as the same (`spec.EqualNormalised`, the diff). It
rolls once no instance of the version before `0024` is left.

The database holds no secret value: the log tails it keeps, a run's and
an incident's, are redacted before they are stored, as far as
redaction reaches ([Logs](#probes-exits-and-restarts)). A writer that
wants the controller to act sends `env-reconcile` (or `env-groups`,
`env-names`) on `ferun_leader` in its transaction. The writers of what
the ingress's table shows (publishing, an environment's deployment,
deployed deployment and deletion, a project's deletion, a service
instance's insert, delete, phase, deployment and admitted ports) send
`ferun_ingress` `env:<id>` themselves.

### Sandboxes and jobs in an environment

ADR 0035 puts every sandbox and every project's job into an environment,
outside its deployments: a call makes one, a deployment never does, and
an environment without deployments is a valid place for them.

- **Rows.** A sandbox's row and a project's job's pod name the
  environment (`environment_id`, required at the insert, fixed), what of
  it they reach (`sandboxes.reaches`: `"all"` or a list of entries
  `{service, port}` and `{addon}`, `[]` for nothing, the default) and
  their egress (`sandboxes.egress`, ADR 0034's form; NULL the
  internet). An instance has neither: its references are its
  deployment's. A job's record keeps them too (`jobs.environment_id`,
  `jobs.reaches`, `jobs.egress`, fixed); its record goes with the
  environment (`ON DELETE CASCADE`).
- **Entries are objects of the deployed deployment** (ADR 0035,
  revised): a create, and a sandbox's `PUT …/reaches`, lock the
  environment FOR SHARE (an environment being deleted is 409) and check
  every entry against its deployed deployment's spec
  (`store.DeployedSpec`, `spec.UnknownReaches`): an object or a port it
  lacks is 422 naming what it has ("reaches: the environment's deployed
  deployment has no service web; it has service api (http), addon db").
  `"all"` and `[]` need no deployment. A later deployment that removes
  an object an entry names is not refused: the entry admits nothing.
  `securityGroups` in a create's body is 400 "securityGroups is gone
  (ADR 0034, revised); use reaches"; a malformed entry or an egress whose
  domain is no name or whose block is not canonical or lies inside
  `--deny-prefix` is 400.
- **A change of what a sandbox reaches is a change of rules.** `PUT
  /api/v1/sandboxes/{id}/reaches` writes it (`store.SetSandboxReaches`)
  and sends `ferun_leader` `env-groups`, which puts the rules of the
  workloads it names, in from the sandbox's group, on the nodes that hold
  them ([Security groups](#security-groups)). The sandbox's groups,
  `env-<env>` and `wl-s-<id>`, never change: no move, no hibernation, no
  new address. A hibernated sandbox has its rules at its restore. A
  job's reaches and egress are fixed.
- **Delete and clone.** `DELETE /api/v1/environments/{env}` with
  sandboxes or queued or running jobs is 409 `environment_in_use`
  `{error, code, sandboxes: [ids], jobs: [ids]}`: their makers delete
  them first. A create holds the environment FOR SHARE, so it cannot slip
  in after the check. `env-delete` waits for every row of an environment
  (`CountEnvironmentRows`) before it deletes it, which matters for a
  project's deletion, where the engine deletes the sandboxes. A clone
  copies neither.
- **Grants** follow the environment ([People and
  grants](#people-and-grants)).
- **Logs.** A sandbox's `log_labels` are `ferun.project`,
  `ferun.instance`, `ferun.environment`, `ferun.kind` `sandbox` and
  `ferun.object` its ID; a project's job's carry `ferun.environment`
  beside its own, so that a reader of the environment sees them ([The
  sink](#the-sink)).
- **Every sandbox has a template** (`model.SandboxTemplate`, made at the
  create): `sleep infinity`, the groups `env-<env>` and `wl-s-<id>`, the
  name table `env-<env>` and its egress by name (`restrictEgressNames`,
  `egressDomains`); a project's job's pod names `env-<env>` and
  `wl-j-<id>`, the same table and its egress, beside its own command and
  env. Any sandbox can run its environment's attached services: an
  attached service names a sandbox of its own environment, is its
  sandbox's pod on the network (`uses` and `egress` on it are errors of
  the plan) and is named in `env-<env>`'s table with the sandbox's
  address. The group and the table `sbx-<id>` are gone; `env-groups` and
  `env-names` delete those a node still has once no pod names them. A
  create that sends `attachable` is 400 "attachable is gone with ADR
  0035: …".
- **The migration** (`0032`) moved the rows once: a sandbox that the
  latest deployment of an environment not being deleted named as an
  attached service's went into that environment, the most recently
  created of several; every other sandbox, and every job of a project
  (its record and its pod), into the project's environment `sandboxes`,
  which it made (empty; a project that had one kept it). Their log labels
  got their environment. It is not additive: the version before inserts
  rows without an environment, which the not-null columns refuse. A
  project with a limit of environments got one more for the environment
  `sandboxes` made for it. **Nodes first**: feosd takes a restore's
  `security_groups` and `name_tables` (`RestorePodRequest`, which
  replace the checkpointed spec's; every restore of a row with a template
  sends both).
- **The migration** (`0033`, ADR 0034 revised) strips `securityGroups`
  from every stored spec (every deployment, the top level and every
  service, job and addon), gives a sandbox or job in FeCode's
  `workspace` group `reaches` `"all"` and every other `[]`, appends the
  workload's group to every pod template (`wl-<hash>` of an instance,
  `wl-s-<id>`, `wl-j-<id>`) while keeping its `sg-` entries, and drops
  `security_groups`, `sandboxes.security_groups`, `groups_pending`,
  `move_restore` and `jobs.security_groups`. A pod made before keeps its
  `sg-` group, built as a transition ([Security groups](#security-groups)),
  until it is replaced (every image service, job and addon rolls once:
  their templates' hashes change, so deploy jobs run again) or restored
  (the begin drops `sg-` from its template). Not additive: the version
  before reads the dropped columns; stop it first.

| Method and path | Answers |
|---|---|
| `POST /api/v1/sandboxes` `{environment, reaches?, egress?, image?, vcpus?, memoryMib?, imageCredentials?, credentials?, workdir?}` | 201 `{status, token, created}`; 400 without `environment`, for `securityGroups` ("securityGroups is gone (ADR 0034, revised); use reaches"), a malformed `reaches` entry or `egress`, and for a body with `attachable`; 404 "no such environment"; 409 for an environment or a project being deleted; 422 for an entry naming an object or a port the deployed deployment does not have, with what it has |
| `GET /api/v1/sandboxes[?environment=]` | `{sandboxes}`, oldest first: those the principal reads, of the one environment when it names one (by name or ID) |
| `GET /api/v1/sandboxes/{id}` | the view: the status with `environment {id, name}`, `reaches` (`"all"` or the entries, `[]` for nothing), `egress` (`"internet"` when the create left it out, `"none"` or `{domains, blocks}`) and `workdir` (`"/"` when the create left it out) |
| `PUT /api/v1/sandboxes/{id}/expiry` `{expiresAfterIdle}` | 200 the view with the new idle time; 400 without it or for a malformed one; 410 `expired` for an expired sandbox |
| `PUT /api/v1/sandboxes/{id}/reaches` `{reaches}` | 200 the view, the rules changed in place; 400 without `reaches` or for one malformed, 422 as a create's. `…/security-groups` is gone (404) |
| `POST /api/v1/jobs` `{environment, reaches?, egress?, …}` | as before ([Projects' jobs](#projects-jobs)), and as a sandbox's create for the two fields |
| `DELETE /api/v1/environments/{env}` | 409 `environment_in_use` while sandboxes or queued or running jobs are in it |

### The deployment spec

JSON, its objects in maps keyed by name (`services`, `jobs`, `addons`,
`routes`, `secrets`, `bindings`), parsed strictly: an unknown field, a wrong type, a
duplicate key or trailing data is a finding at its path, and null is
absent for lists, maps and objects. Or YAML, read as the JSON it stands
for ([YAML](#a-spec-in-yaml) below). The types and the strict reader are
the published module's `ferun/spec` ([Packages](#packages)); the rules
below are ferund's. Every problem is a finding
`{severity, path, problem, remedy}`; an error refuses the spec. Beyond the
shapes:

- **Services** run `image`, pods of their own: replicas 0 to 20 (1),
  vCPUs 1 to 32 (1), memory 256 to 65536 MiB (512), a disk of 8 to 200
  GiB (`resources.diskGib`, left out the guest's 8 GiB, see below), readiness by http,
  tcp or exec with an initial delay (0s), a period of at least 1 s (2s)
  and a failure threshold (3), `idle` of at least 1m only on a route's
  target ("nothing would wake it") or `never`, every runtime's word for
  staying awake, which an image service needs no route for and which
  normalises away (the same deployment as no `idle`), `rollout.timeout` (10m). Or they run
  `attached`: a sandbox of the environment ([ADR
  0035](../adr/0035-everything-runs-in-an-environment.md); one of another
  environment is an error), a command, an absolute `cwd`, `idle` of at
  least 1m or `never` (no route needed: the sandbox's own activity wakes
  it), and none of image, replicas, resources, rollout, `uses` and
  `egress` (it is its sandbox's pod on the network, which the error
  names). Port names are required DNS labels; two attached services in
  one sandbox do not share a port number. A service and an addon do not
  share a name: both are names of the env table.
- **Env values**: a string, `{value}`, `{secret}`, `{secret, key}` with
  key `url` or `host` (an HTTP secret's, ADR 0055), `{addon, key, …}` with
  the blueprint's fields, `{service, port, key}` with key `url`, `host` or
  `port`. Every reference resolves. An attached service is a name of the
  env table with its sandbox's address, reached as any pod of the
  environment is, where a reference opens its port.
- **Jobs**: an image, `on` `deploy` (the default, a deploy job; its
  earlier word `release` is the same, accepted for good) or `manual`, retries 0
  to 5, a timeout of 10m by default and 2h at most; resources as a
  service's, the disk among them.
- **The disk** (`resources.diskGib`) is each pod's, the guest's data
  volume: the image, the container's own files and whatever it writes
  outside its volumes. It is **scratch**: every new pod, a new
  deployment's, a replacement, a job's next run, starts on an empty one
  (or on a baked layer of its image), and what must last belongs in an
  addon's volume. It does go along when its pod moves (a drain or a
  hibernation takes the whole disk to the object store and back, [The
  pods' disks](disk.md#the-pods-disks)). 8, the guest's size, is the
  same pod as none; a change of the size is a new template, which rolls
  the object.
- **Image credentials** (`imageCredentials`, image services and jobs):
  a username and a password, each a string or `{secret}` of the
  environment, the secret existing as an env value's does; not on an
  attached service. A plan resolves an image with the credentials of the
  first service or job, by name, that names it with some, a secret at its
  latest version ([Images](#images)).
- **Addons**: a registered type and a version, both required; the plan
  (the blueprint's default when absent) and the options are the
  blueprint's to check, against the addon that the volume holds when it
  has one (its `addon_type` and `data_version`), else the latest
  deployment's: a postgres major version change and a valkey downgrade are
  errors, a volume of another type is the warning that its data is
  deleted.
- **Routes**: a path of unreserved characters without empty, `.` or
  `..` segments, unique among the routes of its host, of at most 1 KiB
  (every ingress instance holds it); a service and one of its ports;
  `strip`; `host`, the host it answers on alone ([ADR
  0045](../adr/0045-hosts-domains-and-certificates.md)): a name of LDH
  labels or a wildcard `*.<name>`, stored in lower case without a
  trailing dot, never an address or with a port, and one its environment
  has or may have: its default host once it has a label, a domain bound
  to it in any state, or a name a wildcard domain of it serves (else an
  error naming the hosts it may name; without an environment, in `POST
  /api/v1/environments/plan`, its form alone); left out, every host of
  the environment; `from`, the clients' blocks (1 to 32 canonical
  prefixes of either family, each once; `[]` is an error), which the
  ingress checks ([ingress](ingress.md)); left out, every client.
- **Secrets**: every `{"secret": n}` names a value secret of the
  environment that exists and is not deleted; one that names an HTTP
  secret is an error ("its key never reaches a container: reference its
  url or host"), as is one in an image's login or a binding's
  credential. Every `{"secret": n, "key": "url" | "host"}` names an HTTP
  secret of the environment (ADR 0055), a DNS label: another key, a value
  secret's name, none of the name and HTTP bindings that are off are
  errors at the variable; a spec without an environment (`POST
  /api/v1/environments/plan`) has none to look up, a warning. An image
  service's or job's pods get each HTTP secret their variables
  reference, as a binding named by the secret, which is one of the pods'
  names in the name mode and the API's host in the intercept mode: a
  service or an addon of that name, another binding the pods would
  resolve as the same name, and a binding stated in the spec of the
  secret's name are errors; an attached service has its sandbox's, and a
  sandbox that does not name the secret is a warning. A pin in `secrets`
  of a version the HTTP secret lacks, or with an upstream that is not
  the version's, is an error.
- **What the code expects of a secret** ([ADR
  0058](../adr/0058-a-spec-says-what-its-code-expects-of-a-secret.md)):
  a pin in `secrets` may say it, `{"type": "value" | "http", "mode":
  "name" | "intercept", "forwardedHost": bool}`, each optional.
  `forwardedHost` is the name mode's (with `intercept` an error);
  `type: value` with `mode`, `forwardedHost` or `upstream` is an error,
  and so is a kind the references contradict (`type: value` and a
  variable reading its `url` or `host`, `type: http` and a plain
  `{secret}`), each said once at `secrets.<n>.type`. The plan compares
  the expectation with the version it would pin (the pinned one, else
  the latest): another kind, mode or forwarded host is an error at
  `secrets.<n>.type`, `.mode` or `.forwardedHost` naming the
  environment's secret and the expectation, its remedy both ways (a new
  version of the secret, which keeps its key, or the spec's expectation
  with the code). A missing secret's finding says what to make, an HTTP
  secret's with its kind, mode and forwarded host. A spec without an
  environment checks the expectation's form alone.
- **Bindings** (`bindings`, [HTTP bindings](#http-bindings)): a DNS
  label each, at most 32, checked as a sandbox's (upstream, mode, CA,
  prefixes, rate limit, headers), the credential's secret fields (a
  header's value, `password`, `clientSecret`, `keyPem`) a `{secret}` of
  the environment, never a literal, which would stand in the clear in the
  spec, its plans, its deployments and the pod's version; its other
  fields (`user`, `clientId`, `scope`, `audience`, `certPem`) a string,
  `{value}` or `{secret}`, `tokenUrl` a literal; the
  hosts of the upstreams and token endpoints judged by the destination
  rule; no binding named as a service or addon, and no intercepted host
  either (the pods' names); no host intercepted twice. Image services
  and jobs name theirs in `bindings`, each declared and once; an
  attached service naming any is an error ("attached services use their
  sandbox's bindings"); a binding no object names is a warning; the
  names a sandbox's own HTTP bindings resolve are no names of an
  environment's attached services there. Bindings while they are off
  are an error. Every binding stated in the spec, inline or by
  `credentialRef`, is an error "bindings in the spec give way to HTTP
  secrets (ADR 0055)" at `bindings.<name>`, its remedy the HTTP secret of
  its name referenced by a variable, unless the current deployment has
  it unchanged or the spec is a stored deployment's (a revert's, a
  clone's of its source's), which takes it with a warning of the same
  words ([HTTP secrets of an environment](#http-secrets-of-an-environment)).
- **Reachability** ([ADR
  0034](../adr/0034-reachability-from-declarations.md), revised): what a
  deployment references, it may reach; nothing else is open between its
  workloads. `securityGroups`, at the top or on an object, is an error
  "securityGroups is gone (ADR 0034, revised): what an object references
  opens its port; use egress, uses or a route's from". Image services
  and jobs take:
  - `uses`, at most 64 entries `{"service": s, "port": name or number}`
    or `{"addon": a}`: a reference without a variable. An entry naming no
    object of the spec, a port its service does not declare, a service
    without a port, an addon with one, both or nothing is an error.
  - `egress`: `"internet"` (left out), `"none"`, or `{"domains": […],
    "blocks": [{"cidr", "except"}]}`, which allows those alone (`{}` is
    none). A domain is a lowercase DNS name of at least two labels or
    `*.` and one (every name below it), at most 64, each once; a block is
    a canonical prefix with exceptions of its family inside it, at most
    32. A block inside a prefix of `--deny-prefix` is an error (no
    declaration opens it: the deployment gives ferund the set it gives
    feosd, beside the built-in one); one that contains such a prefix is
    an info finding that it stays closed there. An addon's egress is its
    type's, the internet: its guest pulls its image.

  The plan derives the edges (`spec.Derive`): an env reference `{service,
  port}` of any key opens that port (one without a port, `key: host`,
  every port the service declares), `{addon, …}` the addon's port, a
  plain string's URL whose host is a service or an addon its port (the
  URL's, else the scheme's, http and ws 80, https and wss 443, else an
  addon's own), `uses` its entry, a route the ingress to its port, all by
  port name in the same spec. A URL naming a service without a port, or
  on one it does not declare, is a warning (the call would fail), as is
  an addon's URL on another port. Normalisation adds none of `uses`,
  `egress` and `from`: the spec stays as written.
- `volumes` and a service's `mounts` are errors: not available yet.
- At most 1 MiB, 64 services, 32 jobs, 16 addons, 128 routes, 32
  bindings.

Normalisation fills the defaults, writes durations as Go does, pins
every image to `<registry>/<repository>@sha256:…` (keeping
`imageAsWritten`; a digest reference stays) and every referenced secret
to its latest version, and drops the secrets nothing references. A value
secret's pin is its version, `{"version": 3}`, with a written `type:
value` kept; an HTTP secret's carries
its kind and what makes a pod another, the version's upstream and mode,
and `forwardedHost` only where the spec wrote it, so that stored
deployments do not change:
`{"version": 2, "type": "http", "upstream": "https://api.example.com",
"mode": "name"}`. The
normalised spec is what a deployment stores and what plans diff. A diff
entry is `{kind, name, change, fields: [{path, from, to}], effect}`, the
effect `in place`, `restarts` (a job's template), `replaces N pods` (an
image service's), `recreates (downtime)` (an addon's version, plan or
rendered option), `reprovisions` (an addon's databases or roles), or
`deletes data` (an addon removed, or of another type); a secret shows by
its version, an image as written with its digest. A binding's entry
(kind `binding`) is `in place` for its options and credential, a
secret's new version among them (sealed to the running pods again), and
`replaces N pods` of the image services that name it (or `restarts` its
jobs) for its upstream or mode, which their own entries show as well.
An HTTP secret's pin shows in its `secret` entry (`in place`) and in the
variables that reference it (`{secret, key, version}`); the objects'
entries are `in place` for a new version alone, sealed to their pods
again, and replace their pods (restart a job) for another upstream or
mode.
A change of `uses`, of a reference's port or of a route's `from` is `in
place`: rules, put on the nodes that hold them. An egress's domains are
part of its pods' template (their resolver's names): a change of them
replaces an image service's pods and restarts a job; its blocks are
rules, in place.

**The answer.** A plan's answer and `GET
/api/v1/environments/{env}/deployments/{n}` carry `reachability`, the
normalised spec's: `{"edges": [{from, to, port, number, via}], "egress":
[{object, mode, domains, blocks}], "routes": [{route, service, port,
from}]}`. `from` and `to` are `<kind>/<name>` (`service`, `job`,
`addon`) or `ingress`; an attached service is `service/<name>` on either
end (on the nodes its sandbox's pod). `via` is `env <VAR>`, `uses` or
`route <name>`. Edges are sorted by from, to and number, one per (from,
to, number) with the first way found; an object's reference to itself is
none. `mode` is `internet`, `none` or `restricted`; every list is `[]`
when empty, and all three are `[]` for a spec that does not parse. How
the controller makes rules of them is in [Security
groups](#security-groups). The delta log of member changes, the batched
push to the nodes (`UpdateSecurityGroups`), drops in the sink and the
propagation metric of ADR 0034 are not in this release: the groups reach
the nodes through `env-groups`, put whole.

#### A spec in YAML

The four routes that take a spec, `POST /api/v1/environments/plan`,
`POST …/{env}/plan`, `POST …/{env}/deployments` and `POST …/{env}/clone`,
take it in YAML when the `Content-Type` (read with
`mime.ParseMediaType`, the charset ignored, the body UTF-8) is
`application/yaml`, `application/x-yaml` or `text/yaml`; any other type,
or none, is the JSON envelope as before. In YAML the body is the spec
document alone, and the envelope's scalars come from the query: a plan's
`?base=`, a deployment's `?base=&author=&message=`, a clone's
`?name=&id=&deployment=&author=`. Annotations, labels and a clone's
`secrets`, `credentials` and `data` are JSON's alone: a YAML clone copies
no secret, and its missing-secret findings say so ("a YAML clone copies
no secret: clone with JSON and pass secrets: …"). No other route takes
YAML, answers are JSON, and nothing stores YAML: a deployment's spec is
its normalised JSON.

`spec.ParseYAML` reads the document into the tree `Parse` reads, so its
findings and paths are JSON's (`go.yaml.in/yaml/v3`, its node API only;
the scalars are resolved by the module, since v3's resolution is partly
YAML 1.1's). One document (a second: "send one YAML document"); empty
or only comments is "the request has no spec"; a syntax error names its
line. A key is its scalar's text whatever its style (`true:` is the key
`"true"`), held once; a key that is a mapping or a list is refused, and
so is a merge key `<<` (a quoted `"<<"` is a key). A plain scalar takes
YAML 1.2's core schema: `null`, `~` and empty are null, `true` and
`false` (three spellings each) booleans, decimal, `0o` and `0x`
integers and decimal floats numbers; everything else is a string, `on`,
`yes`, `1_000` and `2026-01-01` among it; `.inf` and `.nan` are refused,
which JSON cannot carry. Quoted, literal and folded scalars and `!!str`
are strings; every other tag, `!` among them, is refused ("tags are not
read: quote a string"). Aliases are followed, each use counting in full:
the JSON may be at most `MaxSpecBytes` (1 MiB), every node visited
counts towards a bound of as many nodes, refused ones too, the nesting is
at most 64 deep with an alias a level, and the reading stops after 100
errors with a last finding that says so. `spec.YAMLToJSON` gives the
JSON instead, with the same findings, for a caller that keeps a spec in
YAML.

### Plan, apply, revert, clone

- **Plan** parses, validates, resolves the images (one that does not
  resolve is a warning), normalises and diffs against `base` or the
  current deployment; it writes nothing. `POST /api/v1/environments/plan`
  validates without an environment. Both answer `images`, the pins they
  resolved (ADR 0032): each image of an image service or a job that is
  not a digest reference, as written, to its digest reference; one that
  did not resolve is no key, a digest reference never one. A client that
  writes them into its spec (`image` the pin, `imageAsWritten` the key)
  applies what the plan showed: apply resolves the images again, and a
  digest reference stays with its `imageAsWritten`, while an image that
  is not one drops a stale `imageAsWritten`.
- **Apply** plans and refuses any error (422 with every finding), pins
  the images outside the transaction (one that does not resolve is now
  an error), then in one transaction locks the project FOR SHARE and the
  environment FOR UPDATE (each refused while it is deleted), checks the
  pinned secret versions again, answers a spec equal to the current
  deployment's with that deployment (200 `unchanged`, checked before the base,
  so that a no-op on a stale base is no conflict) unless that deployment
  failed, where the same spec is the retry, checks `base` (409
  `base_mismatch` with `current`), inserts deployment `current+1` waiting,
  replaces older waiting and deploying ones, and sends `env-reconcile`.
- **Revert** to n applies n's stored spec, origin `revert`, with n's
  annotations and `ferun.revertOf: n`; the call takes no annotations of
  its own. A secret version n pins that was deleted is an error.
- **Object changes**, `PUT` and `DELETE …/objects/{kind}/{name}`, apply
  the current spec with the object set or removed (origin `object`), or
  plan it with `dryRun`.
- **Clone** creates an environment (a name or ID taken is 409: a clone is
  not repeated; an ID taken, whoever's environment holds it, is refused
  with `id_taken` before anything is planned under it), sets its secrets
  (`{"copy": true}` the source's latest version that is not deleted,
  opened and sealed again as version 1, of an HTTP secret too, `{"value":
  …}` version 1 of a value), and
  applies as its deployment 1 (origin `clone`, the source deployment's
  annotations without `ferun.revertOf`, whose number names a deployment of
  the source) a whole spec of the caller's, or the source deployment's
  without its attached services and their routes, and without its routes
  that have a host, whose host is the source's (info findings), and
  with its secret pins reset. It changes no single value of the source's
  spec: a caller that wants other sizes or replicas passes its own spec.
  `data: true` is an error: no data is copied. The source's pins are
  carried as `spec.Portable` makes them: what the code expects of each
  secret stays, its version and upstream are the new environment's. A
  clone that copies a secret or a credential needs `write` on the source
  besides `write` on the project (else 403 `role_required` on the
  environment), so that a reader of a protected environment takes none
  of its values; the clone is never protected.

### The controller

The leader runs eight loops of `env/ctl`, fenced, none with a node call
inside a transaction:

| Loop | Interval | Does |
|---|---|---|
| `env-reconcile` | 2 s, hint `env-reconcile` | a step ([below](#a-reconcile-step)) for each environment that has a deployment and is not deleted, four at once |
| `env-probe` | 1 s | exits, restarts and readiness of the instances whose rows run without an op on a node this instance is connected to; attached services; the projects' jobs that have not ended, and the pods their ends left ([Projects' jobs](#projects-jobs)); at most 16 checks at once |
| `env-groups` | 10 s, hint `env-groups` | per connected node, the groups its rows' templates name and the groups their rules name (`ferun-ingress` among them), put again where the node's differ, and what the node holds of the ingress's groups recorded ([Security groups](#security-groups)); the groups of environments that are gone, the workloads' and legacy `sg-` groups no row's template names, an `ing-` group of a sandbox that runs elsewhere and the `sbx-` groups of before ADR 0035 too |
| `env-names` | 2 s, hint `env-names` | per connected node, the name tables its rows' templates name and the tables they include, updated by a delta or put again where the node's differ; the tables of environments that are gone, and the `sbx-` tables of before ADR 0035, deleted once no pod names them ([Names](#names)) |
| `env-volumes` | 30 s | volumes marked deleting, 64 a pass, deleted on their node once no pod holds them (`FAILED_PRECONDITION`: later, at the end of the queue; `NOT_FOUND`: done), then their rows; a removed node's lose their rows only; records of environments' volumes on a connected node that no pod holds and no row places there are deleted |
| `env-delete` | 5 s | the environments of deleting projects marked deleting; per deleting environment, 16 a pass, the oldest-touched first: its instances ended as a rollout's old ones without the traffic's drain (marked stopping, a running pod stopped with its grace, the row deleted once the pod has ended; [A reconcile step](#a-reconcile-step)), its attached services cleaned up ([below](#attached-services)) before their rows go, its volumes marked deleting, its env group and env table deleted from every connected node; its row goes once no instance, volume, group, table or attached service still to clean is left, and its deployments, secrets, runs, incidents and route tokens with it; an environment whose pass did not finish (a volume on a node that is down, a sandbox not woken yet) is touched, so that it goes to the end of the queue and stuck environments never hold the others back; the projects' jobs that ended 7 days ago |
| `env-bindings` | 30 s | the incidents of the environments' HTTP bindings from their pods' requests over the last five minutes ([HTTP bindings](#http-bindings)) |

**The Ensure pool.** The controller runs `Engine.Ensure` for the rows
that should run, and its other slow work (an addon's provisioning, an
attached service's start in a sandbox it wakes, the cleanup of an
attached service that goes), in a pool of 8 workers per instance, one
task per key at a time, each ending with the loop's context. A step
never calls Ensure itself; it enqueues. A paused or hibernated row of a
service that idles is not enqueued: traffic wakes it. Nor is an unknown
one: it may be paused in truth, and the engine's unknown sweep or lost
grace finds out without waking it.

### A reconcile step

The target T is the latest deployment R, unless R failed: then the deployed
deployment (nothing when none was), so that a failed deployment is not tried
again until a new one comes. R waiting turns deploying when T is R. An
instance's template hash is the sha256 of its rendered template without
labels, with the image, vCPUs and memory; an addon's takes the image as
the blueprint writes it, its tag, so that a new digest under the tag
never recreates it. Instance rows are inserted in a fenced transaction
together with the controller's row (and a job's run).

An instance is **live**, and counts as ready, when its phase is `ready`
and its row runs without an op; for a service that idles, a paused or
hibernated row without an op counts too, so that an idle service still
gets deployed. A `ready` phase left from a pod that is unknown, stopped,
failed or lost does not count: the probes look only at rows that run, so
nothing else resets it. Liveness decides the services' ready counts (the
status shows the same) and their rollouts, how long a restart of a
service waits for each replica before the next, an addon's readiness,
which the deploy jobs and the services wait for, the names, and when a
crash loop closes. Then:

1. **Addons**, each by its blueprint ([Addons](#addons)):
   - Credentials: system secrets `addon.<addon>.<key>`, 32 hex
     characters (`tls.key`: an Ed25519 key, PKCS#8 PEM), version 1,
     generated once and never changed. Without a sealer the deployment
     stays deploying with the reason "secrets need --secret-key-file", and
     no incident.
   - The volume row, `addon/<name>`, with the plan's size at its first
     creation, never resized, its type and its version.
   - No instance: one is inserted, never idle, pinned to the volume's
     node once the volume was created there, but only when the pod that
     held the volume last has no row and no tombstone left, and never
     onto a removed node (`volume_unavailable`).
   - Another template (a version, a plan, a rendered option): recreated,
     only while the instance runs on a ready node (else it is brought up
     first, a restore), or while it is lost on a node that has its volume
     free (below): the old row stops and goes, the volume records its
     node and the old row as holder, and the new row comes on that node
     once the old pod is gone.
   - Before any create or recreate onto a volume, its data decides:
     another `addon_type` is a removal and an add (the old instance and
     credentials go, the volume is deleted, a new one comes); the same
     type is checked by the blueprint with the volume's `data_version` as
     the previous version, and an error keeps the current row, fails a
     deploying R (`rollout_failed`, the finding its reason) or else opens
     `addon_unhealthy`. `data_version` becomes the version an instance
     ran ready with.
   - While R failed, an addon whose row runs R's template stays as R has
     it, never recreated back.
   - Live, with a provisioning hash that is not the steps': the steps
     run in the container, hold-free, the credentials in their env, at
     most 2 minutes each; their output is redacted of every credential
     before it is stored anywhere; a failure is the instance's detail and
     runs again after 10 s. Databases and roles change the steps, never
     the pod. Not live, the deployment waits: "addon <a> is <phase>", or,
     with a ready phase, "addon <a> is <state> (<description>)".
   - Whenever the row's pod is materialised on a node (running, paused,
     stopped or failed there, without an op), the volume row's node and
     the row's `pin_node` follow it there: a restore elsewhere took the
     volume along, also when the pod stopped or failed there since.
   - A lost row is replaced only on the node it was lost on, where its
     volume is, and only when that node is ready (not draining) and
     connected to this instance, GetPod there answers `NOT_FOUND`, and
     the volume is free there: never created yet, or GetVolume shows no
     pod or the lost one and AVAILABLE or CHECKPOINTED. Then, in one
     fenced transaction that checks the row is still lost there, the row
     stops, the volume records the node and the lost row as holder,
     the row goes, and a new one comes as for no instance above ("addon
     <a> was lost; it is replaced on node <n>", or "… recreated …" when
     its template changed too). Otherwise it is never replaced:
     `volume_unavailable` opens, "addon <a> is lost with node <n>, which
     has its volume" when the node was not asked or still has the pod,
     else "addon <a> is lost on node <n> and not replaced there: <why>",
     the why "the node does not have volume <v>", "volume <v> is
     attached to pod <p> there" or "volume <v> is <STATE> there"; Ensure
     stays queued to sync the row if the node returns with it. An addon
     without a volume (nats without JetStream) is never replaced when it
     is lost.
2. **Deploy jobs** (`on: deploy`, or its earlier word `release`), while R
   is deploying: one whose template hash has no succeeded run runs once
   every addon is provisioned. Exit 0 succeeds;
   another code, none ("the node did not report an exit status"), its
   timeout or a lost row fail the attempt, which runs again while
   retries are left; the run keeps the last 50 lines of the log before
   its row goes. A failed last attempt fails R (`job_failed`). A job runs
   at most once at a time per environment, across deployments: while a run
   of it that is not R's runs (a replaced deployment's, a manual one,
   another template's), R's waits ("job <j> waits for its run of deployment
   <n> (attempt <k>)") and never cancels it; that run's success under
   the same template hash serves R, and otherwise R's attempt 1 starts
   once it ended. A run's insert checks under the environment's row lock
   that no run of its job runs. Any job of T runs as a new attempt 1 on
   `POST …/jobs/{name}/run`, refused while a run of it runs.
3. **Image services**, while R is deploying only after the addons are
   provisioned and the deploy jobs succeeded: rows of T's template are
   kept (their deployment and idle updated in place) and healed; the others
   are replaced one at a time, surge 1: a new one, ready, then an old
   one stops (phase `stopping`, `retire_at` 10 s ahead: routes drop it
   at once, the env table within a pass of `env-names`, and the answers
   that named it expire after their 5 s) and goes; surplus replicas stop
   from the highest; a lost row is replaced. An instance that goes ends
   in three steps, its state in its rows alone (`stepStopping`):
   - **Its traffic drains** until `retire_at`: no route, no name, no
     ingress sends to it, and the deployment waits for it.
   - **Its pod stops** (the op `stop`, [Ops](#ops)): its node sends its
     container SIGTERM and gives it up to 660 s to exit before the
     microVM ends (the pod's `stop_grace_seconds`,
     `model.ServiceStopGrace`), so that a service that drains, as
     FeCode's backend hands its agents' turns over to another replica
     within 630 s, finishes. The row stays, `running` with the op
     `stop`: still out of the routes, the env table and the ingress's
     table, but a member of its groups, so that the peers that admit it
     by group (its addons, other services) take its new connections
     while it finishes its work, and booked on its node, so that
     placement does not fill the node meanwhile and a drain does not
     count the node drained. Nothing else waits for it: the rollout goes
     on with the next replica at once, and the deployment is deployed
     without it.
   - **Its row goes** once the pod has ended, at once when its container
     exits sooner (the stop's end wakes `env-reconcile`), and its pod
     by tombstone. A row that runs nothing to finish goes at once after
     the drain (paused, hibernated, stopped, failed, lost, pending, or
     in another op: an idle pause, a drain's move, a repair), and so
     does one whose node is down or removed. An `unknown` row on a node
     that is up is waited for (a stop released by a ferund instance
     that stopped, which a sync resolves, and the next pass stops the
     pod again, its StopPod joining the stop that feosd runs). Whatever
     the pod does, the row goes 2 minutes past its drain and its grace.

   Only an image service's pods have that grace: a sandbox's container
   (`sleep`, which ignores SIGTERM as PID 1) would wait out any grace, an
   addon's next pod waits for its volume, and a job that is stopped is
   cancelled; their pods have the node's 10 s, by the same steps when
   they stop (an environment's deletion, `env-delete`). A repair that
   restarts a service's pod waits the grace in its `StopPod`. Like a
   rollout's surge replica, a stopping instance counts against no project
   limit: quotas count what the deployments declare, not the rows. A
   node without room for the next replica keeps it pending until an old
   pod there has ended, within the rollout's budget. The service's
   `rollout.timeout`
   counts from R's start, moved on by the time R's deploy jobs waited
   for runs that were not R's (see the deployment's deadline below): past
   it, or once one of R's new instances exited 3 times (a start that
   failed counts, [below](#probes-exits-and-restarts)), R fails
   (`rollout_failed`, "service web: a new instance (replica 0) exited 3
   times, last with code 1", with the exits, the log tail and the diff
   since the deployed deployment), and R's new instances stop while the
   old serve on. Healing, always: a desired row stopped, failed or
   pending gets Ensure, a failed one only once its restart is due, and
   one unknown, paused or hibernated too when its service does not idle
   ([the pool](#the-controller)).
4. **Attached services** ([below](#attached-services)),
   ready within 10 minutes of R's start, moved on in the same way, or R
   fails (`rollout_failed`).
5. **Removed objects**: their instances stop and go; an addon neither T
   nor R has loses its volume (marked deleting) and its credentials,
   while an addon of a failed R that T lacks stays, so that a failed
   first deployment deletes no data; an attached service is cleaned up, its
   process stopped, a sleeping sandbox woken for it, before its row, and
   its name with it, goes. The open `crash_loop`,
   `volume_unavailable` and `addon_unhealthy` incidents of objects that
   neither T nor R has close.
6. **Deployed**, when T is R: every object as R has it and ready, addons
   provisioned, deploy jobs succeeded, no stopping instance still
   draining its traffic (a pod's stop goes on after it). R is
   `deployed`, the environment's `deployed` with it, older deployed and
   waiting deployments are replaced, and the open `rollout_failed`,
   `job_failed` and `crash_loop` incidents of older deployments close.

**The deployment's deadline.** A deploying R fails (`rollout_failed`) once it
rolled longer than the longest of T's image services' `rollout.timeout`,
T's deploy jobs' timeout × (retries + 1), and 10 minutes, naming the
first object it still waits for; the evidence lists what it waits for
and those instances' details, credentials redacted. R's budgets, this
deadline as well as its services' `rollout.timeout` and its attached
services' 10 minutes, count from R's start moved on by the time its
deploy jobs waited for runs that were not R's: to the latest end of a
run of such a job by another deployment that ended after R started (the
present while one runs), unless a run of R's template of the job had
succeeded before R started. The shift is worked out on every step, so
that R keeps it once its jobs are done; the reason names the time R had
from its own start. A deployment without a sealer is spared. An instance
pending without capacity for 2 minutes opens `no_capacity`, with the
placement's text, which closes once it places. An object of T with a pod
on a node that serves no names opens `names_unserved` ([Names](#names)).

### Probes, exits and restarts

`env-probe` reads each running instance's pod with the lease its row
gives, without a hold:

- **An exit** of the container `main`, with its code from GetPod: a job's
  run ends; a service's or an addon's instance counts a restart, keeps
  the exit (the last 5), is `exited` ("exited with code 1; restarting in
  4s"), and is restarted after 2^(n-1) s, at most 5 minutes, by
  `Engine.Restart`, a repair op of trigger `restart`: the precheck allows
  it on any running row, it skips the repair's recheck, and it stops and
  starts the pod. An exit counts only for a new run: the same microVM pid
  with no restart due is a restart that did not happen ("repair not done:
  …"), scheduled again without counting. 3 exits within 10 minutes open
  `crash_loop` (the exits, the log tail), which closes once every
  instance of the object has been ready for 10 minutes and is live, or
  once a later deployment is deployed. Restarts count from zero again after 10
  minutes ready.
- **A start that failed** counts as an exit: an Ensure of an instance's
  row (its first, from the insert, and every one healing brings) that
  moved the row (`gen`) and left it `failed` without an op, its pod
  failed on its node ("container main: … executable 'sleep 3000' not
  found in $PATH"). The exit has no code and `notStarted`, the row's
  status redacted of the environment's secrets and cut to 2 KiB; the
  instance is `failed` ("did not start: …; restarting in 2s"), and
  healing Ensures it again only once `next_restart_at` passed (read
  anew, not from the view), never on every pass. It counts for
  `crash_loop` ("web (deployment 2) did not start 3 times within 10
  minutes, last: …") and for a rollout's 3 exits. An Ensure that did not
  get to start the pod (no capacity, a node away, a busy row, its
  budget) leaves `gen` or the state as they were and counts nothing. A
  job's run ends `failed` with it ("its container did not start: …").
- **Readiness**: http, a GET of the path over a port-forward with `Host:
  localhost:<port>`, 200 to 399 within 2 s; tcp, a port-forward that is
  answered; exec, exit 0 in `main` within 10 s; an addon's, its
  blueprint's probe, its output redacted. `starting` becomes `ready` on
  the first success after the initial delay, `ready` becomes `unready`
  after the threshold's failures in a row, and `ready` again on a
  success. Without a check, an instance is ready once its container has
  run 2 s since it was first seen running. Routes use only `ready`
  instances.

The checks use exports of the port door, `Probe` and `DialPod`, which
take no hold and touch nothing, each within 2 s and with one of
`ports.ProbeSlots`, 4 probe slots per sandbox and instance apart from its
32 streams, so that forwarded traffic never fails a check; with every
probe slot taken a check fails at once with `ErrProbeBusy`, which counts
neither way. The runner's detached calls (`tools/detached.go`: exec,
process start, list, logs and stop) take no hold, record no activity and
touch nothing; a process's env travels in its exec request and is never
written down. `VolumeService`, `SecurityGroupService` and `NameService`
calls count as lifecycle calls in the node connections' budgets.

**Logs**: `StreamContainerLogs` with `tail_lines` (200 by default, 10000
at most), never followed; the guest also stops a tail 4 MiB from the
end ([guest.md](guest.md#containers)), a node without that cap does
not. ferund cuts each line it reads to 8 KiB, the "… (cut)" marker
included, and keeps at most 4 MiB of a logs answer, dropping the oldest
lines while it reads. A node that answers Unimplemented is 501 "this
node does not serve container logs yet", a paused or hibernated instance
409 "paused" (never woken for it), an instance that does not run 409
`not_running`. A replica the object has no row for is 409 `not_running`
"<kind> <name> has no instance of replica <r> yet: no log to read"
below the replicas the target deployment asks for, "… runs no replica
(replicas: 0): no log to read" for none, and 404 "<kind> <name> has no
replica <r> (it has <n>)" beyond them. A job's log is its latest run's,
the stored tail once its row is gone; an attached service's is its
process log, bounded by the tools' output cap (50 000 bytes) rather
than by the line budget.

**Stored tails.** A job's run, and the evidence of `crash_loop` and of a
service's `rollout_failed`, keep an instance's last 50 lines, read with
the 8 KiB line budget, redacted, then cut to 2 KiB a line and 64 KiB in
all; `job_failed` copies the run's. Redaction comes before the cut, so
that no part of a value the cut splits is kept, and replaces with
`[redacted]` every value of four bytes or more, also as it reads escaped
in a URL's userinfo, of: the credentials of every addon of T and R, the
environment's project secrets at their latest versions and at those T and
R pin, and the secrets the instance's own template names. It is best
effort: a value in another encoding is not caught. A logs answer read
from a running instance is not redacted.

### Security groups

The controller's groups are `env-<env id>` and the workloads' `wl-…`
(ADR 0034 revised, ADR 0035 revised), the first version's `sg-<uuid>` as
a transition, and the ingress's `ing-<sandbox id>` and `ferun-ingress`
(below). Every group and rule is derived; a project writes none. The
internet, wherever a rule names it, is the egress table: `0.0.0.0/0` except `0.0.0.0/8`, `10.0.0.0/8`,
`100.64.0.0/10`, `127.0.0.0/8`, `169.254.0.0/16`, `172.16.0.0/12`,
`192.0.0.0/24`, `192.0.2.0/24`, `192.88.99.0/24`, `192.168.0.0/16`,
`198.18.0.0/15`, `198.51.100.0/24`, `203.0.113.0/24`, `224.0.0.0/4` and
`240.0.0.0/4`, and `2000::/3` except `2001::/23`, `2001:db8::/32`,
`2002::/16` and `3fff::/20`, feosd's internet sets; never `::/0` or a bare
`0.0.0.0/0`. DNS, the metadata service and the node address need no rule.

- **Every pod of an environment** names `env-<env>` and its workload's
  group, in its template: an instance `wl-` and the first 32 hex digits
  of the SHA-256 of `<env id>/<kind>/<name>` (`model.WorkloadGroupID`,
  35 characters), a sandbox `wl-s-<id>`, a project's job's pod
  `wl-j-<id>`. A pod's groups never change while it lives. An attached
  service has no group of its own: its process runs in its sandbox's pod,
  so its references are that pod's and a reference to it opens the
  sandbox's group.
- **Egress by name.** A pod whose egress is `none` or restricted has
  `restrictEgressNames` in its template, and a restricted one's domains
  in `egressDomains` (sorted), which the pod spec sends as
  `PodNetwork.restrict_egress_names` and `egress_domains`: feosd's
  resolver answers it only those upstream names ([api.md](api.md)),
  and the names of its image's registry, since its guest pulls over the
  pod's network until the node pulls (ADR 0022): the registry's host,
  for Docker Hub `*.docker.com`, `*.docker.io`,
  `*.r2.cloudflarestorage.com` and `docker.io`, for `ghcr.io`
  `*.githubusercontent.com`, and the names `--registry-egress` gives the
  host. An addon's pod has neither. They are part of the template
  hash.
- **The env group** takes nothing in; its one rule is egress of any
  protocol to itself, the implied rule: a pod may send to every pod of
  its environment, and the receiver's rules decide. Its members are the
  IPv6 addresses of every row of the environment, its instances in any
  phase until the row goes, its sandboxes and its projects' jobs' pods.
- **A workload's group** has derived rules (`envReachOf`, once per pass
  and environment). The specs are the target (the latest deployment,
  unless it failed: then the deployed one) and the deployed deployment:
  while a deployment rolls, an edge either declares is admitted.
  - In: from its own group, TCP on its declared ports (a service's
    ports, an addon's port): a workload's replicas reach each other.
  - In: for every edge caller → it on port n (`spec.Derive`; the
    ingress's go through `ing-`), TCP on n from the caller's group (an
    attached caller's sandbox's); for every sandbox and project's job of
    the environment (`store.EnvCtlReachers`) whose `reaches` names it,
    TCP on the entry's port (an addon's: its type's) from that pod's
    group, entries resolved in the target; for one whose `reaches` is
    `"all"`, any protocol from its group, on every workload of the
    environment, sandboxes' and jobs' too. A peer's ports are one rule.
  - Out: its egress, the object's in the target (else in the deployed
    one), the row's for a sandbox or a job: `internet` the egress
    table's two blocks, `none` nothing, restricted its blocks with their
    exceptions, any protocol; its domains are the pod's (above). An
    addon's is the internet; a workload neither spec knows (an object whose pods
    are going) is reached by the `"all"` pods alone and reaches the
    internet.

  Its members are the addresses of the environment's rows whose template
  names it (`store.EnvCtlGroupMembers`); its version is a hash of its
  content; the groups its rules name are put with it. A deployment that
  changes a reference, or a sandbox's `PUT …/reaches`, changes the rules,
  which reach every node that holds the group within a pass of
  `env-groups` (woken by the hint); the pods stay.
- **A legacy group** `sg-<uuid>`, which a pod made before ADR 0034's
  revision still names until it is replaced or restored (migration
  `0033` keeps it in the template beside the workload's), is built from
  the row's environment: in any protocol from `env-<env>`, out the
  egress table, no members, as the first version's migrated rule had it.
- **The ing group** of an image service's pod of an environment whose
  `ingress_group` is set ([Public environments](#public-environments))
  is the pod's own: the controller adds `ing-<sandbox id>` to the row's
  groups at its insert. While the environment is public it allows TCP
  in on the pod's routed ports from the group `ferun-ingress`: the
  numbers, in the pod's own deployment, of the ports that the routes of the
  deployed and the latest deployment give its service. Otherwise, or
  without routed ports, it has no rules; it never has members. Addons,
  jobs, sandboxes and projects' jobs' pods name none.
- **`ferun-ingress`** has no rules; its members are the mesh addresses of
  the ingress instances that are not removed. It is never deleted.
- **Versions.** An env group's is `environments.gen`, counted up when a
  node holds the group at that version with other content; a
  workload's, a legacy or an ing group's is a hash of its content; `ferun-ingress`'s is
  `pod_network.ingress_group_version`, counted up under that row's lock
  in the transaction that changes the members, so that its versions
  follow commit order. Put ignores versions, so a group is put again
  whenever version or content differ from the node's.
- **What a node holds of the ingress's groups** is recorded after every
  put, and on every pass from the node's list when it has the wanted
  content already: an `ing-` group's ports in
  `env_instances.ingress_ports`, the version of `ferun-ingress` in
  `nodes.ingress_group_version`. The
  ingress sends to an instance only on those ports and only when that
  version admits it ([ingress.md](ingress.md#groups-and-admission)). Two
  puts that race (the prepare hook's and a pass's) can leave a record
  wrong for one pass; the next one records again. An `ing-` group a node
  holds that none of its rows wants is deleted when its sandbox is gone
  or placed on another node, once no pod there names it; an env group
  when its environment is gone; a workload's or a legacy group when no
  row's template names it (`store.EnvCtlNamedGroups`), so that a group
  the prepare hook put before its pod's create stays; an `sbx-` group of
  before ADR 0035 always, once no pod names it.

**A sandbox's template.** Every sandbox (ADR 0035) has the template
`sleep infinity`, no env, its groups (`env-<env>`, `wl-s-<id>`), the
name table `env-<env>` and its egress by name. The begin of a create or
restore drops the first version's `sg-` groups from a row's template
(`store.DropLegacyGroups`), so that a restored pod comes back in its
environment's and its workload's alone (every restore sends the
template's groups and tables). Nothing moves a sandbox: what it reaches
is its targets' rules.

**The prepare hook** (`Engine.SetPrepareHook`) runs for a row with a
template once its op has the node's connection and its pod spec (a
secret that does not resolve fails first), before CreatePod, StartPod,
ResumePod and RestorePod, and inside a repair before its pod calls. The
controller's hook puts the row's groups, and those their rules name, on
the node, whole, recording what it put of the ingress's groups, and its
name tables, and those they include, as
`env-names` does ([Names](#names)). Before a create it also sees to the
volumes: one never
created is created on the node with its size and labels, then recorded
provisioned, with its node, its holder and the row's `pin_node`, in a
transaction of its own; one created is read on the node and passes when
it is AVAILABLE, CHECKPOINTED without a pod, or held by this pod, else
`volume_unavailable` opens. A hook error before the pod call means
nothing was sent: the op rolls back with the error as its cause and
description ("…; nothing was sent"). Only an error wrapping
`sandbox.ErrNodeUnfit`, and not `model.ErrNodeUnavailable`, puts the
node of an unpinned create on `avoid_nodes`: a create of the volume
that the node refuses (`ALREADY_EXISTS`, `FAILED_PRECONDITION`,
`RESOURCE_EXHAUSTED`, `INVALID_ARGUMENT`), a volume the node does not
have, has attached to another pod, or has in another state. A node that is
not connected never reaches the hook. Inside a repair a hook error is a
repair not done: the pod's next observation decides, process holds stay,
and a running pod's description reads "repair not done: <cause>".

### Names

`feosd`'s resolver answers an environment's names (ADR 0010, ADR 0018)
from the name tables the controller puts on the nodes
(`feos.network.v1.NameService`), as it puts the groups:

- **The env table**, `env-<env id>`, which the templates of the
  environment's service and job instances, its sandboxes and its
  projects' jobs' pods name (an addon's names none: it reaches nothing by
  name), names T's addons and image services with the IPv6 addresses of
  their live replicas; while none is live, those of the replicas whose
  row's state is known; only then those of unknown ones, whose node is
  out of touch and whose address may be stale; never a stopping one's.
  It names T's attached services with the IPv6 address of the sandbox
  each runs in, while its row names the sandbox, the service may use it
  and it has an address. In its own sandbox an attached service's name
  is answered with `127.0.0.1` and `::1`: `feosd`'s resolver answers a
  pod a name whose addresses include the pod's own with loopback
  (ADR 0035), so that a service on loopback alone is reached by its
  name beside it. An environment without a
  deployment, or being deleted, has an empty table. The table `sbx-<id>`
  is gone (ADR 0035); a node's is deleted once no pod names it.
- **Versions** are a hash of a table's ID, names and includes, never 0,
  so that equal tables have equal versions on every node and a delta
  means the same wherever it applies.
- **`env-names`** compares, per connected node, the tables its rows'
  templates name, and those they include, with what the node lists: a
  table the node lacks, or has with other includes, is put whole; one
  whose names differ is updated by a delta from the node's version, the
  names to put and those to remove, and put whole when the node refuses
  it (`FAILED_PRECONDITION`); the tables of environments that are gone,
  and `sbx-` tables, are deleted once no pod names them. A replica whose
  phase moves, one that stops or goes, and an attached service
  recorded, moved, failed or dropped send `env-names`. The prepare hook
  puts a row's tables before its pod call.
- **A node without names**: a `feosd` from before the `NameService`
  answers `UNIMPLEMENTED`. `env-names` and the prepare hook leave the
  node without tables and remember it until it answers; its pods start
  without names (it ignores the field), and the reconcile step opens
  `names_unserved` on each object of T with a pod there, an instance or
  an attached service's sandbox ("node <n> does not serve names (its
  feosd predates the NameService): service/web does not resolve the
  environment's names there"), which closes once the object has none
  there. A new leader finds such a node again within a pass.
- **On the node**, a name of one label that a pod's tables hold is
  answered with all its addresses and a TTL of 5 s, nothing to another
  type; every other name goes upstream ([node.md](node.md#dns)). Nothing
  of it is in the guest: a paused, hibernated or moved pod resolves its
  names as soon as it runs.

A pod's tables are in its template, and so in its template hash: the
first ferund with names rolls every image service and gives every job a
new template once.

### Attached services

An attached service is a supervised process in the main container of a
sandbox of its environment, in the sandbox's groups, named
`ferun-env-<env id>-<service>`, of the environment's ID, which a rename
leaves; a ferund before ADR 0037 named it by the environment's name. The
supervisor lists the processes of the service's name and the process
its row records by its ID whatever its name, so that a process of
before runs on under its old name, also after a rename, until it is
replaced; the stop of strays looks for both names, the ID's and the
environment's name of now. The step
records it with the sandbox's incarnation, moves it when the spec names
another sandbox, and wakes a sandbox that does not run (Acquire with an
exec hold) to start its process, holding it up to a minute for the first
readiness, and to clean up after it (below). The supervisor in
`env-probe` looks at it while the sandbox runs, and never wakes a paused
one for that: it starts the process with argv, cwd and the resolved env,
after stopping any other running process of that name that no other
attached service of the sandbox records; a changed template stops the
old process and starts the new; a process that is gone counts as an exit
and is restarted with the backoff above; a cwd that does not exist yet
keeps it `starting` ("cwd <dir> does not exist yet"); readiness is
checked against the sandbox's port, or by exec. It lists only the
processes of the service's name, as compact JSON; a listing cut at the
tools' output cap is an error, never a shorter list. A detached start
first removes the records of the processes of its name that are over
(exited, stopped, or lost with a cold restore) but the newest 3 by start
time; a running process keeps its record, and so does one whose start is
not fully recorded yet. Attached services have no `crash_loop`. A
restart stops and starts the process, never the sandbox's pod; in a
paused sandbox it is 409 "paused". It never counts as an exit: the row
forgets the process before the stop, and a look of the supervisor
writes only onto a row that still records the process it looked at.

The service may use its sandbox while that exists, is the environment
owner's and is no instance row. Otherwise the service is `failed`,
"sandbox <id> is gone or not this project's", and is never started,
checked, routed to or made a group member there; another project's
sandbox under its ID stays refused. A new incarnation of the owner's
sandbox under the same ID is one in which the service starts anew: the
row records the new incarnation and forgets the process, which went with
the old one, its phase is `starting`, and its restarts, next restart,
probe failures and detail are reset; a new sandbox that sleeps is woken
for the start. (A client cannot make a sandbox under an ID of its choice
any more, [ADR 0019](../adr/0019-pod-ids.md): a replaced sandbox has a
new ID, which the environment's spec names in a new deployment.)

**Cleanup.** A service that goes, removed from T, moved to another
sandbox or with its environment deleted, has its process stopped before
its row goes or moves, and its name in the sandbox's table with it. A
running, paused or hibernated sandbox is cleaned in the pool: Acquire
with an exec hold, which wakes a sleeping sandbox and keeps a running
one from pausing meanwhile, then, under the service's supervision lock
and with the row as it is then, the stop (a process that is not there
any more counts as stopped). Only then does the row go, while it still
names the sandbox and process that were cleaned, or, for a move, forget
its process, so that the next round moves it, its counters reset.
Nothing is left to clean when the service never started a process, or
when its sandbox is gone, another project's, an instance row, a new
incarnation (the old process went with the old one), or stopped, failed
or lost (no process outlives a boot). A sandbox in an op, between states
or on a node out of reach is looked at again in a later round. A
cleanup that fails keeps the row and is tried again after the restart
backoff (1 s, doubling up to 5 minutes). Until a move has cleaned the
old sandbox, the row, and the route door and the old sandbox's table
with it, names the old one.

**References** resolve thus: an addon's output (`{addon, key, …}`) to the
blueprint's parts against the addon instance's address (in brackets in a
URL), so that a dependent waits while the addon has none, and gets a new
template when it changes, rolled as a deployment would be; a service's
(`{service, port, key}`) to its name, its port number or
`http://<name>:<port>`, which the env table names; a secret to its
pinned version.

### The route door

`ANY /api/v1/environments/{env}/http/{path...}` has an auth class of its
own, `route`: a route token of the environment and plain-text answers.
The door reads the token from `X-FeRun-Route-Token`, and from
`Authorization: Bearer` only when that header is absent or blank, as
older clients send it. A token that is no route token, a project's
included, is 401 "route token required" in either place, and a wrong
one in `X-FeRun-Route-Token` is never made good by `Authorization`; a
route token of another environment is 404 "no such environment".
`POST /api/v1/environments/{env}/route-tokens` mints one (32 random
bytes, base64url, shown once, only its SHA-256 kept), with `write` on
the environment (ADR 0056: a route token reaches what `write` deploys);
`DELETE` revokes them all. One an integration minted is good while the
integration holds `write` there ([Integrations](#integrations)). The door matches the longest prefix, segment by segment, over
the routes of the deployed deployment (the latest while none is deployed)
that answer on the Host the guest sees, `X-FeRun-Host`'s or else the
request's, canonical: those without a host and those whose host is that
host or its wildcard, of one prefix the closest host first, as the
ingress matches ([ADR 0045](../adr/0045-hosts-domains-and-certificates.md));
no match is 404 "no route for <path>". It forwards with the port door's
`ForwardTo`, naming the headers that carried the token: a forward hold
and a touch, the Host passed on, upgrades and streams kept, a
Kubernetes binding's port refused. `X-FeRun-Route-Token` and
`Proxy-Authorization` stop at the door; with the token from
`X-FeRun-Route-Token` the client's `Authorization` reaches the upstream
unchanged, unless a bearer token in it (in any of its values, the scheme
in any case) is a FeRun credential: a project's token, a sandbox's
(also one its integration's access no longer backs, which may come
back), or an integration's JWT (its `iss` and `sub`, read without the
signature, a registered integration's; any other JWT is the upstream's),
which is 401 "route token required" with nothing forwarded; with the
token from `Authorization` that stops too. A failure
inside ferund (the database, a stored spec that does not parse) is 500
"the route door failed", its cause only in the log, since the door
serves anonymous clients; a refusal below 500 keeps its text.

- An image service's request goes to a ready instance whose sandbox
  runs, round-robin; with none, to a paused or hibernated one, which the
  forward wakes (scale from zero); with none at all, 503 "no ready
  instance of <service>" with `Retry-After: 5`. The port is the one the
  chosen instance's own deployment gives the route's port name.
- An attached service's goes to the sandbox of its `env_attached` row
  while that exists, is the owner's and is no instance row, a new
  incarnation of it too, where the controller starts the service anew.
  The door does not look at the service's phase: a port nothing listens
  on yet is the port door's 502. Else 503 "sandbox <id> of service
  <service> is gone or not this project's", and without a row yet 503
  "no ready instance of <service>", both with `Retry-After: 5`.
- The path loses the route's prefix only with `strip`; the query stays.
  A segment that is, or decodes once or twice to, `.` or `..` is 400
  ("the path has a .. segment"); `%25` passes. Go's mux redirects (307) a
  plain `..` and `/http` without its slash before the door.

FeCode's environment hosts forward to the door with the environment's
route token in `X-FeRun-Route-Token`, and pass the browser's
`Authorization` on to the application. Their hosts are FeCode's, not the
environment's, so such an environment's routes have no host.

The door serves every environment, with its route tokens. Beside it,
`ferun-ingress` serves the routes to image services of the environments
whose project made them public, at their hosts, a route with a host at
that host alone, and without a token, straight to the pods ([Public
environments](#public-environments)); routes to attached services are
the door's alone. A plan's info finding at each route says which doors
serve it, at which host, and whether the environment is served there yet,
and the status names each route's `door`.

### Secrets

A secret of an environment has a kind ([ADR
0055](../adr/0055-a-secret-is-a-value-or-an-http-api.md)), fixed when it
is made: a **value**, which this section describes, handed to the
containers that reference it, or an **HTTP secret**, an HTTP API whose
key only the node uses ([HTTP secrets of an
environment](#http-secrets-of-an-environment)). Both share one name
space per environment (409 `secret_kind`) and the routes
`/api/v1/environments/{env}/secrets[/{name}]`: the list answers both,
`{"secrets": [{name, type, version, createdBy, createdAt, …}]}` by name,
a value's item exactly those five fields with `"type": "value"`, an HTTP
secret's its definition beside them; `GET …/secrets/{name}` answers one
of either kind (404 `no_secret`); a `PUT` of `{"value": …}` (`"type":
"value"` allowed) writes a value and answers `{name, version}`, one of
`{"type": "http", …}` an HTTP secret; a `DELETE` takes either with its
rules.

A value secret is named `^[a-z0-9][a-z0-9._-]{0,62}$`, never beginning
with `addon.`, the system secrets' prefix, and holds at most 64 KiB; a
new value is a new version, the highest ever plus one, also after a
delete. Versions are sealed with `internal/seal` under
`--secret-key-file`'s key, the associated data `env_secrets|<env
id>|<name>|<version>`; without the key the secrets routes answer 503
"secrets need --secret-key-file" and nothing that names a secret or has
an addon is deployed. The controller resolves them (`ResolveSecret`,
also the engine's resolver) into a pod's env at its create, a process's
and a provisioning step's, and writes them nowhere. A delete is refused
(409) while the latest deployment pins the secret, and soft-deletes every
version, so that an older deployment still resolves; once deleted, the
name is free for an HTTP secret.

**Known exposure.** A resolved env reaches feosd's record of the pod,
`GetPod` and `ListPods`, the node's disk and hibernation checkpoints in
the clear ([follow-ups](#follow-ups-for-feosd), item 10), and the nats
addon's password is in its server's argv inside the pod. A value an
application writes to its log reaches the logs answer as it is; the
tails ferund keeps are redacted, but only of the values as they are and
as a URL's userinfo escapes them ([Logs](#probes-exits-and-restarts)).

### Addons

`env/addons` registers a blueprint per type: its versions, its plans and
default plan (`small` for all three), the fields a reference may name
besides its keys, its options' declarations (name, kind `string`,
`list` of strings, `boolean` or `oneOf` its `values`, `required`,
`default`, `description`, and a `pattern`, `reserved` names and
`reservedPrefixes` for a string or a list's elements, `unique` for a
list), which its validation reads (an option it does not declare is an
error) and the catalog answers, its validation of an addon against
the previous one, the keys of its credentials, its pod (image, command,
env with credential parts, port, mount, probe), its outputs, and its
provisioning steps, idempotent. A version is required. A plan change
keeps the volume's size (a warning). An output before the addon has an
address names the addon instead (validation only); a URL's userinfo is
percent-encoded.

| Type | Versions | Plans: vCPUs, memory, volume | Pod | Outputs |
|---|---|---|---|---|
| `postgres` | 16, 17 | `dev` 1, 256 MiB, 1 GiB; `small` 1, 1 GiB, 10 GiB; `medium` 2, 4 GiB, 50 GiB; `large` 4, 16 GiB, 200 GiB | `postgres:<v>-alpine`, `docker-entrypoint.sh postgres -c shared_buffers=<memory/4>MB`, `PGDATA=/var/lib/postgresql/data/pgdata`, `POSTGRES_INITDB_ARGS=--auth-host=scram-sha-256`, `POSTGRES_PASSWORD` for initdb alone (provisioning removes it from the role), the volume at `/var/lib/postgresql/data`; probe `pg_isready` over the socket and `nc -z` on 5432 | `host`, `port` (5432), `user`, `database`, `url` `postgres://<role>@<loopback>:5432/<database>?sslmode=disable`, no password: `host` is the addon's loopback address in the referencing pod, numbered per pod (the addons it binds, by name, get 127.64.0.1, 127.64.0.2, …), where the pod's TLS binding carries the connection to the addon in TLS 1.3 with the pod's certificate (ADR 0036, 0038); field `role` required, `database` |
| `valkey` | 9 (7.2 and 8 retired: they run 9, a warning) | `dev` 1, 128 MiB, 256 MiB; `small` 1, 512 MiB, 2 GiB; `medium` 1, 2 GiB, 8 GiB; `large` 2, 8 GiB, 32 GiB | `valkey/valkey:9-alpine`, `tini -- sh -c` a start that execs `docker-entrypoint.sh valkey-server --port 0 --protected-mode yes --unixsocket /run/valkey/valkey.sock --unixsocketperm 700 --aclfile /data/ferun/users.acl --appendonly yes --maxmemory <70 % of memory>mb --maxmemory-policy <policy>`, with `--tls-port 6379`, the key, chain and trust in `/data/ferun`, `--tls-auth-clients yes --tls-auth-clients-user URI --tls-protocols TLSv1.3` once a step wrote them (else the socket alone and the bootstrap's default user), no env, the volume at `/data`; probe `valkey-cli -s <socket> ping`, `PONG` or `NOAUTH` | `host`, `port` (6379), `url` `redis://<loopback>:6379/0`, no user and no password: the addon's loopback address in the referencing pod, numbered as postgres's, where the pod's TLS binding carries the connection to the addon in TLS 1.3 with no ALPN and the pod's certificate, which the addon takes as the user of the workload's SPIFFE ID (ADR 0039) |
| `nats` | 2 | `dev` 1, 128 MiB, 1 GiB; `small` 1, 512 MiB, 10 GiB | `nats:2-alpine`, `sh -c` writing a config that binds the monitor to loopback, then `nats-server -a :: -p 4222 --user nats --pass "$NATS_PASSWORD"`, with `-js -sd /data` and the volume at `/data` while option `jetstream` (default true) holds; probe `wget -qO- http://127.0.0.1:8222/healthz` | `host`, `port` (4222), `user` (`nats`), `password`, `url` `nats://nats:<password>@[<address>]:4222` |

- **postgres** options: `databases` and `roles`, names
  `^[a-z][a-z0-9_]{0,62}$`; no role `postgres`, `public`, `none`,
  `current_user`, `current_role`, `session_user`, `information_schema` or
  `pg_*`, no database `template0`, `template1` or `postgres`; roles need a
  listed database. A major version change either way is an error.
  It takes no password from anyone (ADR 0038). Provisioning is two
  steps, each `sh -c` with a heredoc into `psql` over the Unix socket
  (peer-authenticated: root in the container is the superuser), with
  `\gexec` and `ON_ERROR_STOP`. `provision`: the superuser's password
  removed, the databases and roles that are missing created, every
  role `PASSWORD NULL`, and each role gets CONNECT and CREATE on every
  listed database and a schema of its name, its own, in each; such a
  schema that another role owns fails the step. `tls`: the server's key
  (the credential `tls.key`, Ed25519), its certificate for the addon's
  workload ID (no DNS or IP name, 24 h, renewed at three quarters) and
  the platform's roots and issuer under `/var/lib/postgresql/data/tls`;
  TLS 1.3 on and a reload; then `pg_hba.conf` (`local all postgres peer
  map=ferun`, `hostssl all all all cert clientname=DN map=feid`, nothing
  else) and `pg_ident.conf` (per reference with a role, its workload's
  `OU` anchored, `"/^CN=[^,]+,OU=<wl-…>$"  <role>`), checked by the
  server's parser before a reload, and the end of every session over the
  network without TLS. PostgreSQL logs every refused connection itself;
  `log_connections` stays off. Nothing is dropped: a database or role no
  longer listed stays (a warning). Every reference names a listed role,
  and a role's output one of the listed databases. A former password
  credential (`addon.<a>.role.<r>.password`, `addon.<a>.password`) is
  deleted by the controller once no instance's template names it.
- **valkey**: option `maxmemoryPolicy`, `noeviction` by default, one of
  the eight policies. A retired version (7.2, 8) runs 9 on its volume
  and is a warning; a downgrade is an error, an upgrade an info. It
  takes no password from anyone (ADR 0039): the credential is `tls.key`
  alone, and the server's certificate, for the addon's workload ID, has
  ClientAuth besides ServerAuth. Provisioning is one step, `tls`
  (`sh -c`): the key, the chain, the platform's roots and issuer and the
  users under `/data/ferun`, each written beside its place and moved over
  it, the users' file of before kept until the step succeeds. The users:
  `default` off, without a password, keys, channels or commands; the
  addon's own ID with everything (`~* &* +@all`); one per reference's
  workload (a service's or job's ID, an attached service's sandbox's),
  `on resetpass ~* &* +@all -@admin -migrate`. While the socket answers
  `PONG` (the bootstrap) the step sets TLS's files and settings, the
  port and `ACL LOAD` over the socket; after, over `127.0.0.1:6379` as
  the addon's own ID (its server certificate as the client's, the server
  unverified), the settings again (a reload) and `ACL LOAD`, which closes
  the sessions of users it drops. Then `ACL WHOAMI` over TLS must be the
  addon's ID.
- **nats**: JetStream turned off is a warning; its volume stays, unused.

`GET /api/v1/addons` (project class, the same for every project) is the
catalog: `{addons: [{type, versions, defaultVersion, plans: [{name,
vcpus, memoryMib, volumeMib}], defaultPlan, outputKeys, outputFields,
byIdentity, identityBy, options: [{name, kind, required, default, description,
values, pattern, reserved, reservedPrefixes, unique}]}]}`, the types this
ferund runs by name, versions oldest first (`defaultVersion` the newest,
what a new addon is offered with: a spec still names its version), plans
smallest first, every list `[]` when empty. `byIdentity` is true for a
type that admits a referencing workload by its pod's certificate (its
blueprint binds TLS, `addons.TLSBinder`: postgres, valkey), so that a
reference hands the container no password, and false for one whose
reference carries one (nats). `identityBy` is the part of the
certificate such a type maps to a user of its own (`addons.IdentityReader`):
`ou`, the subject's OU (postgres: the role the reference names), or
`uri`, the SPIFFE ID (valkey's ACL user); `""` for the others.
`TestOptionsMatchValidation` holds
each declaration to its validation.

`FERUN_ADDON_DOCKER=1 go test -run Docker ./internal/env/addons/` runs
each blueprint against its image in docker, as FeOS would start it.

### Status and incidents

`GET /api/v1/environments/{env}` answers the environment, its rollout
(the latest deployment's state, start and reason), its objects as the
target deployment has them (an image service with desired and ready counts,
the ready ones its live instances, and its instances, an addon with
type, version, plan, phase and `provisioned`, a job with its last run,
an attached service with its sandbox, phase, restarts and last exit;
`starting` before an object has an instance), its routes (of the
deployed deployment, else the latest), each with its `host` (left out
without one) and its `door`, `ingress` for a route to an image service
of a public environment and `route` for every other, an `ingress` route
with its `url` (`https://<host><prefix>`) where it answers its own path:
at its host while the environment is served there, a route without a
host at the first of `hosts` that is no wildcard where no route of that
host has its path, none for a route on a wildcard; `public`, its `hosts`
(while it is public and not being deleted: its served domains in the
order they were bound, else its default host when the platform has an
apps zone; otherwise empty, [ADR 0021](../adr/0021-ingress.md)),
`hostLabel` (its default host's label once it has one, kept while a
domain is its host), and the number of open
incidents. An instance carries its `image`, `registry/repository@sha256:…`
as its deployment resolved it; one whose pod stops is `stopping` and
`running`, its detail the stop's ("stopping: its containers have
SIGTERM and 660 s to exit"). The listing shows `public` and `hosts` too. An
incident has its object, deployment, condition, summary, opening and
closing, and evidence: `exits` (`at`, `code`, and `notStarted` for a
start that failed), `logTail` (redacted and bounded), `diff`
(since the deployed deployment), `placement`, and `pending`, what a deployment
past its deadline still waited for with the details of those objects'
instances, credentials redacted, and `egress` for a binding's
([HTTP bindings](#http-bindings)). A failed deployment's reason is its
incident's summary.

### The environments' REST API

Project class, JSON in camelCase. `{env}` is the environment's UUID or its
name; one the project does not have is 404 "no such environment".

| Method and path | Answers |
|---|---|
| `POST /api/v1/environments` `{name, id?, labels?}` | 201 its status; the same ID and name again 200; 409 `name_taken`, `id_taken` |
| `GET /api/v1/environments?label=k=v` | `{environments: [{id, name, labels, deployment, deployed, state, public, hosts, hostLabel, access, provider, protected, openIncidents, createdAt}]}`, the labels ANDed, those the caller reads; `state` is the latest deployment's, `none` or `deleting`; every environment answer carries `protected` ([Protected environments](#protected-environments)) |
| `GET`, `DELETE /api/v1/environments/{env}` | the status; 202 |
| `PATCH /api/v1/environments/{env}` `{name}` | 200 its status under the new name ([Renaming](#renaming-an-environment)); the name it has again 200, changing nothing; 400 for a name a create refuses; 409 `name_taken` "an environment named X exists"; 409 while it is being deleted |
| `PUT /api/v1/environments/{env}/public` `{public, hostLabel?}` | `{public, hosts, hostLabel, projectAddress, rolling, access, provider}`; 400 without a boolean `public`, or for a `hostLabel` that is neither the project's name nor of the chosen form `<choice>--<project>`, for any `hostLabel` of a project whose name is no label of its own, or without `public: true`; the project's name takes the project's address from the environment that holds it (ADR 0063); 409 `host_label_taken` for a label another project or environment holds; 409 while the platform has no apps zone (publishing) or the environment or its project is being deleted ([Public environments](#public-environments)) |
| `POST /api/v1/environments/plan` `{spec}` | `{valid, findings, images}`; this, `…/{env}/plan`, `…/deployments` and `…/clone` take the spec in YAML too ([A spec in YAML](#a-spec-in-yaml)) |
| `POST …/{env}/plan` `{spec, base?}` | `{valid, findings, diff, base, current, images}`, `images` `{"<as written>": "<registry>/<repository>@sha256:…"}` ([Plan](#plan-apply-revert-clone)) |
| `GET /api/v1/addons` | the addon types' catalog ([Addons](#addons)) |
| `POST …/{env}/deployments` `{spec, base, author?, message?, annotations?}` | 201 the deployment; 200 with `unchanged: true`; 422 `invalid_spec` with `findings`; 409 `base_mismatch` with `current` |
| `GET …/{env}/deployments?limit=50`, `…/deployments/{n}` | newest first, with their tags; one with its spec and its diff against n-1 |
| `POST …/deployments/{n}/revert` `{base, author?, message?}` | as a deployment |
| `PUT`, `DELETE …/{env}/objects/{kind}/{name}` | as a deployment; with `dryRun` a plan; `{kind}` is `service`, `job`, `addon`, `route`, `secret` or `securityGroup` |
| `GET`, `PUT`, `DELETE …/{env}/tags[/{tag}]` | the tags, a tag (`PUT {deployment, author?}`), 204 |
| `POST …/{env}/clone` `{name, id?, deployment?, spec?, labels?, secrets?, author?, data?}` | 201 the new environment's status; 409 `id_taken` before the spec is planned, `name_taken`; 422 findings |
| `GET …/{env}/secrets`, `GET`, `PUT`, `DELETE …/secrets/{name}` | both kinds by name with their latest versions ([Secrets](#secrets)); one, 404 `no_secret`; a value's `{name, version}`, an HTTP secret's item (201 a new version); 204, 409 while pinned or in use; 409 `secret_kind` for the other kind's name ([HTTP secrets of an environment](#http-secrets-of-an-environment)) |
| `POST …/{env}/secrets/{name}/check` `{binding?, probe?}` | an HTTP secret's preflight, while the HTTP bindings are on ([HTTP secrets of an environment](#http-secrets-of-an-environment)) |
| `GET …/{env}/incidents[?open=1]`, `…/incidents/{id}` | newest first; one |
| `GET …/{env}/access-logs[?limit=200&beforeTsNs=&traceId=]` | `{records}`: the newest page of the ingress's access log before `beforeTsNs` (a record's `tsNs`, a string), at most 1000, ascending, of the trace `traceId` (32 lower case hex digits; else 400) when given, read from the sink ([The sink](#the-sink)); 503 `no_log_store` without `--sink-url`, 503 `log_store_unavailable` when the sink fails; each `{tsNs, time, durationNs, ingress, service, instance, host, method, path, proto, status, outcome, attempts, heldNs, bytesIn, bytesOut, clientIp, userAgent, traceId, spanId, parentSpanId}` ([ingress.md](ingress.md#access-log)) |
| `GET …/{env}/traffic[?window=1h]` | the requests of each image service in the window, `1h` (60 steps of `1m`, the default) or `24h` (96 of `15m`), else 400: `{window, since, until, step, services: [{service, source, requests, errors, p50Ms, p95Ms, series: [{t, requests, errors, p95Ms}]}]}`, `until` now truncated to the step, `since` the window before it, a bucket `[t, t+step)`; every image service of the desired and deployed deployments with a request in the window, by name, each with every bucket, oldest first; `source` `app`, counted from its own OpenTelemetry server spans without its readiness check (`errors`: an error status, or a status of 500 to 599), or `ingress` for a routed service that sends none, what the ingress answered (`errors`: a status ≥ 500 or none written, but not aborted); the percentiles in ms to a tenth, `null` without requests; read from the ingress's spans in the sink ([The sink](#the-sink), [traces.md](traces.md#reading-the-traffic)), 503 `no_log_store` and `log_store_unavailable` as `…/access-logs` |
| `GET …/{env}/objects/{kind}/{name}/logs?lines=200&replica=0` | `{lines, source}`, the source `container` or `process`; with `--sink-url` a container's log is the sink's first ([The sink](#the-sink)); 501; 409 "paused" (unless the sink has the instance's lines), `not_running` (also for a replica without an instance yet, or none at all); 404 for a replica beyond the object's ([Logs](#probes-exits-and-restarts)) |
| `POST …/{env}/services/{name}/restart` | 202: an image service's replicas one at a time, each waited for until it is live again, up to 5 minutes after its stop grace (660 s), or an attached service's process |
| `POST …/{env}/jobs/{name}/run` | 202; 409 `busy` "job X runs already (deployment N, attempt M)" with `Retry-After: 30` while a run of the job runs, of any deployment; 409 `not_ready` |
| `POST …/{env}/bindings/{name}/check` `{probe?}` | 200 the preflight's result of the latest deployment's binding, its secrets at their latest versions ([HTTP bindings](#http-bindings)); 404 `no_binding`, `bindings_off` |
| `GET …/{env}/bindings/usage[?window=24h]` | `{window, unavailable?, truncated, bindings: [{name, requests, refused, failing, tokenFailed, blocked, lastAt, lastProblem, users}]}`, `24h` (the default) or `1h`, else 400; read from the sink, 200 with `unavailable` when it cannot be ([HTTP bindings](#http-bindings), Use) |
| `GET …/{env}/identities` | `{trustDomain, workloads: [{kind, name, spiffeId, pods: [{pod, notAfter, node}]}]}` ([The CA](#the-ca), Who a workload is) |
| `POST`, `DELETE …/{env}/route-tokens` | 201 `{token}`; 204 |
| `PUT …/{env}/protected` `{protected}` | `{id, name, protected, changed}`; 400 without `protected`; 409 while it is being deleted |
| `GET …/{env}/principals` | `{principals: [{kind, id, label, projectRole, environmentRole, losesWrite}]}` ([Protected environments](#protected-environments)) |
| `ANY …/{env}/http/{path...}` | the route door |

The deployments' earlier word worked beside the new one for one
version, `0024`'s, while the clients moved (ADR 0018, "The deployments'
word"): `…/{env}/releases[…]` and the keys `release` and `releases`.
They are gone; a deploy job's `on: release` stays accepted.

Other answers: plain 409s "environment X is being deleted", "project X is
being deleted", "deployment N pins secret X: apply a deployment without it
first", "the platform serves no apps zone (--apps-zone); an environment
cannot be public" and "paused"; 409s with a code for states the
controller expects: `busy` (with `Retry-After`) while the object has an
op in flight or, for
a job, a run, `not_running` for an instance that does not run,
`not_ready` for a job whose template cannot render yet ("job X cannot
run yet: …"); 404 "no such deployment", "no such tag", "no such secret",
"no such incident", "no such object: <kind>/<name>" for an object the
target deployment does not have; 503 "secrets need --secret-key-file". An
author has at most 1 KiB, a message 64 KiB, annotations 4 KiB, labels 64
of at most 253 bytes. Not built: MCP tools and grants for environments,
an admin listing, volumes for services, a copy of data on a clone, addon
backups and minor upgrades, a CLI.

#### Renaming an environment

An environment's identity is its ID ([ADR
0037](../adr/0037-environments-can-be-renamed.md)); its name, a DNS label
unique per project, is a handle. `PATCH …/{env} {"name"}` (an
environment admin's or a project writer's, as a deletion) checks the name
as a create does, locks the row FOR UPDATE, refuses a name another
environment of the project has (`UNIQUE (owner, name)` catches a race),
writes `environments.name` alone (`store.RenameEnvironment`) and sends
`ferun_ingress` `env:<id>`, so that the ingress's table carries the new
name. It wakes no controller loop: nothing the controller makes is
named by it. What stays: the ID, labels, deployments, tags, secrets,
grants and tokens, route tokens, domains, the host label (claimed from
the name at the first publish; one never published gets its label from
the name it has then; a zone move keeps a label given under a former
name, `model.GivenHostLabel`), pods, templates, security groups and name
tables (by ID: nothing rolls), attached services' processes (named by
the ID, [Attached services](#attached-services)), and logs, traces,
access logs and the traffic, which the sink keys by the ID. What
changes: the name in every answer, the `{env}` of a path by name, the
route door's too (the old name is 404 and free at once), the console's
URLs, which name it, and the names in messages from then on. It is not recorded in activity,
as no other change of an environment is.

### Projects' jobs

A project's job (ADR 0018, "A project's job") is a job outside its
environment's spec (ADR 0035): one pod run to its end exactly once, its
input in the create, and never retried. It has one run, so the job carries its
status, exit code, result and log under its one ID, where an
environment's job has runs (`env_job_runs`). Its pod is a row of
`sandboxes` under the job's ID with `project_job` set (`0017`), a
template (the job's command, its `env` as literals, its secrets as
secrets of version 0, its image credentials as the secrets
`imageCredentials.username` and `imageCredentials.password`),
`idle_after_s` 0, its environment and the names of its groups
([Sandboxes and jobs in an
environment](#sandboxes-and-jobs-in-an-environment)) and no name tables
in its template yet. It is no sandbox to every query that tells a
project's sandbox from the rest (`store.Sandbox.IsOwn`): absent from the
project's sandboxes, no tokens, 404 on the sandbox routes. The engine's secret
resolver (`RowSecret`) unseals a project job's secrets and image
credentials from `jobs.sealed` (AAD `jobs|<id>`), an environment's from
`env_secrets`; the image is pinned to its digest at the create, asked
with the credentials, and the registry is asked again before the pod's
create (ADR 0025).

| Column of `jobs` | What it is |
|---|---|
| `id` | its pod's sandbox ID, a short one |
| `owner`, `idempotency_key`, `request_hash` | the project; the create's `Idempotency-Key`, unique per project; the body's SHA-256 without the values of its secrets and image credentials, which a caller mints anew for a repeat |
| `environment_id`, `security_groups` | (`0032`) its environment, by its ID, and the names of its pod's groups, fixed; the record goes with the environment |
| `image`, `image_ref`, `vcpus`, `memory_mib`, `result_path`, `labels` | as created, the image pinned |
| `sealed` | the secrets and image credentials, sealed; NULL once the job has ended |
| `phase`, `reason`, `detail`, `exit_code` | `queued`, `running`, `succeeded`, `failed` (`exit`, `image`, `node_lost`, `no_exit_status`), `deadline_exceeded`, `cancelled` |
| `result`, `log_tail` | the result file's first 4 KiB; the log's last 1000 lines within 64 KiB, redacted of the job's secrets |
| `log_retention_days` | the create's `logRetentionDays` (`0019`), the pod's `ferun.retention_days`; NULL: the sink's default |
| `created_at`, `started_at`, `finished_at`, `deadline_at` | `deadline_at` is the create's `now()` plus its deadline (10 minutes when unset, at most 2 hours) |

`env-probe` looks at every project's job that has not ended, on the
database's clock: past its deadline it ends `deadline_exceeded`; a lost
row `failed`/`node_lost`, never run again; a row that is gone
`failed`/`no_exit_status`; a row stopped or failed after the job
started, the same, since a project's job never runs twice; a running pod
is read by `GetPod`, and a main container that runs marks the job
`running`, one that exited ends it (0 `succeeded`, another code
`failed`/`exit`, none `failed`/`no_exit_status`) after its result file
was read through the guest's `Read` tool (the exited container's root
filesystem stays while the pod does). Any other row is brought up by the
Ensure pool, an Ensure that the registry refuses ends the job
`failed`/`image`, and one that leaves the row failed, its container not
started, ends it `failed`/`no_exit_status` ("its container did not
start: …"), as an exit would. An end reads the log's tail from a pod that runs
(before it drops the job's secrets, which redact it), writes the job
once (`finished_at IS NULL`) and deletes the pod; `env-probe` deletes
the pods whose job ended or went (`LeftProjectJobPods`) as well, and
`env-delete` sweeps the jobs that ended 7 days ago. A create, a cancel
and a delete run on the instance that takes the request: a cancel ends
the job `cancelled` with its tail and deletes its pod, a delete cancels
a job that has not ended and removes its record. A project's job is never
paused, suspended or hibernated for want of calls; a drain moves it as
any row, and its deadline counts on.

| Method and path | Answers |
|---|---|
| `POST /api/v1/jobs` `{environment, reaches?, egress?, image, command?, env?, secrets?, imageCredentials?, vcpus?, memoryMib?, deadline?, resultPath?, labels?, logRetentionDays?}` | 201 the job; 400 without `environment`, or for `securityGroups`, `reaches` or `egress` as a sandbox's create; 404 "no such environment"; 409 while it is being deleted; 422 for a `reaches` entry its deployed deployment does not have; with an `Idempotency-Key` a create made with the same body 200 with that job, another body 422 `job_key_conflict`; 422 for an image that does not resolve; 400 for what the body gets wrong (an env or secret name that is no variable's, one in both, a size out of range, a deadline above 2h, a `resultPath` that is not absolute and clean or lies under `/dev`, a `logRetentionDays` outside 1 to 400); 503 "secrets need --secret-key-file" for secrets or image credentials without it; 409 while the project is being deleted |
| `GET /api/v1/jobs?label=k=v&environment=` | `{jobs}`, newest first, the labels ANDed, those of the environments the principal reads (of the one it names) |
| `GET /api/v1/jobs/{id}` | `{id, environment {id, name}, reaches, egress, image, imageRef, phase, reason, detail, exitCode, result, resultPath, vcpus, memoryMib, labels, createdAt, startedAt, finishedAt, deadlineAt, logRetentionDays?}` (`logRetentionDays` only when the create asked) |
| `GET /api/v1/jobs/{id}/logs?lines=200` | `{lines}`: the sink's (with `--sink-url`), else from the pod while it runs, redacted of the job's secrets; none while it is queued; the kept tail once it has ended and the sink has no line |
| `POST /api/v1/jobs/{id}/cancel` | the job, `cancelled` unless it had ended |
| `DELETE /api/v1/jobs/{id}` | 204 |

A job the project does not have is 404 "no such job". Not built (ADR
0018's later steps): `follow` on the log, exits as events, a cancel by
`SIGTERM`, MCP tools and the UI.

## The ingress

`ferun-ingress` ([ADR 0021](../adr/0021-ingress.md),
[ingress.md](ingress.md)) serves public environments' hosts,
`https://<label>.<zone>/…` under the apps zone or the project zone,
straight to their image services' pods:
a program of its own and a peer on the pods' mesh, which connects out to
`ferund` on the nodes' port as a node does and serves from the table
`ferund` streams to it. `ferund` never calls it, carries none of its
traffic, and any instance serves any of its instances. This section is
`ferund`'s part; ingress.md describes the whole.

### Public environments

The route door serves every environment, with its route tokens. The
ingress serves an environment only once its project made it public, `PUT
/api/v1/environments/{env}/public {"public": true}` (project class), and
at its hosts only to whom the environment admits: anyone, or visitors
of one of its project's providers, which the same call sets
([Visitors](#visitors)); the route door asks for no visit:

- **The first publish**, in one transaction under the environment's row
  lock, gives the environment its host label, sets `ingress_group` and
  `public`, sends `ferun_ingress` `env:<id>` and wakes `env-reconcile`
  and `env-groups`. `ingress_group` puts `IngressGroup` into its image
  services' templates, part of the template hash, so the services roll
  once and their pods name `ing-<sandbox id>` ([Security
  groups](#security-groups)); the answer says `rolling: true`.
- **Unpublishing** takes the environment out of the ingress's table
  within about 100 ms; its `ing-` groups lose their rules in the next
  `env-groups` pass. Label and `ingress_group` stay, so publishing again
  rolls nothing.
- **Refusals**: 409 for publishing while `--apps-zone` is empty, the
  platform's switch, or while the project's zone is one the platform does
  not serve, and for either while the environment or its project
  is being deleted. A clone never copies `public`; deploying the ingress
  makes nothing public.
- **The label** (ADR 0063) is `<environment>--<project>` when it names
  that pair alone: the name has no `--` and does not end in a hyphen,
  the project's name is a label of its own (no dot, no `--`, not ending
  in a hyphen and 16 hex characters), and it is a DNS label of at most 63
  characters without `--` as its third and fourth characters (so `qa`
  gets the fallback). Else it is at most 46 characters of the name, a
  hyphen and 16 hex characters of the SHA-256 of the environment's UUID
  ([Host labels](ingress.md#host-labels)), unless the project chose one:
  `{"public": true, "hostLabel": "blue--kino"}` gives the environment
  that label, `<choice>--<project>` with the project's own name (400
  otherwise, and without `public: true`), in place of the one it had,
  which stays the project's; 409 `host_label_taken` when another project
  owns it or another environment holds it. `host_labels` registers every
  label to the project that first claimed it, in one atomic upsert:
  another project never gets it, and its owner may claim it again once
  no environment holds it. It changes only by a chosen label or the
  project's address.
- **The project's address** (ADR 0063) is the project's name as a label,
  `<project>.<zone>`, which one environment holds at a time:
  `{"public": true, "hostLabel": "kino"}` for project `kino` takes it,
  locking the project's row, and the environment that held it gets its
  natural label or its fallback in the same transaction (`ferun_ingress`
  for both). It is given up by the environment's natural label, its
  fallback (where its name gives no natural one) or a chosen label. The status
  and the listing say `projectAddress` (this environment holds it) and
  `projectHost` (the address, whichever holds it; none without a zone or
  for a project whose name is no label). While a domain of its holder is
  served, it answers 404 as every default host does. A project whose
  name another project holds as a label (one from before ADR 0063) gets
  409 `host_label_taken`.
- **Zones** (ADR 0031): a host is `<label>.<zone>` in its project's zone,
  `projects.zone`: NULL for the apps zone (`--apps-zone`), the projects
  operators make; the project zone (`--project-zone`, such as
  `apps.run.example.com`) for the projects people make, set at their
  creation. A label is a name in its zone: `host_labels` registers it
  per zone, so a label taken in the project zone is free in the apps
  zone. The
  status, the listing, the plans' route URLs and the ingress's table all
  use the project's zone; a zone the platform does not serve (any more)
  gives no default host. No domain can be the project zone or a name
  under it ([Domains](#domains)).
- **Moving a project**, `PUT /api/v1/admin/projects/{project}/zone
  {"zone": "<the apps zone's or the project zone's name>"}` (admin
  class): under the project's row lock, `projects.zone` changes and every
  environment that holds a label moves it into the new zone as a
  changed label moves (`store.SetProjectZone`): kept where it is free or
  the project's there, and of one of ADR 0063's forms (a plain label
  from before goes nowhere), else its natural label or its fallback
  there; the
  labels left behind stay the project's in their zone. `ferun_ingress`
  `env:<id>` for each, so the old hosts answer 404 at once. The answer
  is `{project, zone, environments: [{id, name, hostLabel,
  hostLabelBefore, host}]}`; 400 for any other zone, 404 for an unknown
  project, 409 while it is being deleted; an activity row
  `project_zone_set`. `GET /api/v1/admin/projects` shows each project's
  `zone`.

### Visitors

[ADR 0054](../adr/0054-visitors-of-an-environment.md): a public
environment admits `anyone`, or `visitors` of one of its project's
**access providers**, who vouch for them. `ferund` keeps the providers,
the answers to the ingress's challenges and the **visits** they make
(`internal/visits`), and answers the providers on its API and the
ingress on its connection ([ingress.md](ingress.md#visitors)); it serves
no visitor. `ferun-auth` (`cmd/ferun-auth`, `internal/ferunauth`) is the
provider of the kinds `ferun` and `oidc`, a program of its own beside
`ferund` with no database.

**Preconditions.** Visits need `--secret-key-file`: the key that signs
the visits' tokens is kept sealed with it. Without it `ferund` runs no
visits service: every publish that admits visitors is 409
`visits_need_secret_key` "this installation guards no environments:
ferund runs without --secret-key-file", and the routes below answer 404
`no such route`; the installation publishes `anyone` only.
`--visitor-auth-url` names `ferun-auth`; the kinds served are `project`
always, `ferun` with `--visitor-auth-url` and `--oidc-issuer`, `oidc`
with `--visitor-auth-url`.

**The keys** are two cluster secrets, made on first use with `INSERT …
ON CONFLICT DO NOTHING` and read back, so every instance ends with the
winner's: `visit-token`, the 32-byte Ed25519 seed that signs tokens and
codes, sealed with `--secret-key-file` (AAD `cluster_secrets|visit-token`),
so that a copy of the database signs nothing; and `visit-challenge`, the
AES-256 key the ingress seals challenges with, in plaintext, since every
ingress holds it. The ingress gets the token key's public half and the
challenge key in its table (`visitKeys`); `GET /.ferun/keys` on any host
publishes the first as a JWKS, and so does `ferund` at `GET
/api/v1/visit-keys` (public, `Cache-Control: public, max-age=300`, 404
without visits as every visitors route), for the providers that verify
its questions. The token key signs the tokens, the codes and the
questions. They do not rotate yet.

**The access** is `environments.access` (`anyone` | `visitors`) and
`access_provider` (with `visitors` the project's provider; NULL the
built-in `ferun`), written only by a publish. `PUT
/api/v1/environments/{env}/public` (admin on the environment) takes
`{"public": true, "hostLabel"?, "access"?: "anyone" | "visitors",
"provider"?}`:

- `access` other than `anyone` or `visitors` is 400 `invalid_access`
  "access is anyone or visitors"; `provider` with an access other than
  `visitors` is 400 `invalid_access` "a provider goes with access
  visitors"; `{"public": false}` with either is 400 `invalid_access`
  "access goes with public true".
- After the call: a publish of an environment that is not public and
  says nothing admits visitors of `ferun`; a publish of a public one
  that says nothing keeps its access (a new host label alone, an older
  client); `anyone` is anyone; `visitors` with `provider` "" or `ferun`
  is visitors of `ferun`, with a name visitors of that provider.
- Visitors while `ferund` runs no visits service: 409
  `visits_need_secret_key`. Of a provider the project does not have: 422
  `unknown_provider` "no provider %s in this project". Of `ferun`, or of a
  provider of kind `oidc`, where that kind is not served: 409
  `ferun_auth_required` "visitors of %s need ferun-auth, which this
  installation does not run", the default of a first publish included.
- In the publish's transaction: unpublishing ends the environment's open
  visits with `unpublished`, a change of access or provider of a public
  one with `provider_changed`; `ferun_ingress` `env:<id>`. A call that
  changes nothing writes nothing.
- The answer is `{public, hosts, rolling, access, provider}`; the status
  (`GET …/{env}`) and the list carry `access` and `provider` too, after
  `hostLabel`, always: the stored access, whether or not the environment
  is public (a never-published one reads `anyone`, `""`). An answer
  without them is an older `ferund`'s, which serves every public
  environment to anyone.

**Providers** (project class; `access_providers`, at most 50 per project):

| Route | Need | Answer |
|---|---|---|
| `GET /api/v1/providers` | member | `{"providers": [ferun first, then by name], "kinds": [the kinds served]}` |
| `GET /api/v1/providers/{provider}` | member | the provider; 404 `no such provider`; `ferun` always exists |
| `PUT /api/v1/providers/{provider}` | admin on the project | 201 with the provider when made; 200 when changed or unchanged (an unchanged PUT writes nothing) |
| `DELETE /api/v1/providers/{provider}` | admin on the project | 200 `{"deleted": true}`; 404 `no such provider`; 409 `reserved_name` for `ferun`; 409 `provider_in_use` "provider %s is named by %d environments" while an environment names it (the foreign key) |

A provider as answered: `{name, kind, builtIn, url?, issuer?, clientId?,
clientSecret?: {"set": true}, rule?, scopes?, redirectUri?, backchannelUri?,
environments: [{id, name}], createdAt?, updatedAt?}`, `environments` the
project's environments with access `visitors` naming it. A provider of
kind `oidc` names, with `--visitor-auth-url`, the URIs its issuer
registers, its own: `redirectUri` `<--visitor-auth-url>/callback/<project>/<provider>`
and `backchannelUri` `<--visitor-auth-url>/backchannel/<project>/<provider>`
(each provider its own redirect URI: `ferun-auth` finishes a code only at
the one its sign-in began with, so that one issuer's code is never taken
for another's, the OAuth mix-up). The client secret is never
answered here. The PUT's body:

- `{"kind": "project", "url": "https://…"}`: the project's own service, an
  absolute `https` URL with a host, no userinfo, no fragment, at most
  2048 bytes (else 400 `invalid_provider`); its host is resolved and
  judged with `--deny-prefix`'s rule, as a preflight's upstream: 422
  `destination_denied` "the address of %s is not reachable from the
  control plane" for an internal address and for a host that does not
  resolve alike, naming no resolved address.
- `{"kind": "oidc", "issuer", "clientId", "clientSecret", "rule",
  "scopes"?}`, only
  where `oidc` is served (else 409 `ferun_auth_required`): the issuer an
  absolute `https` URL of at most 2048 bytes, compared exactly; the
  client ID 1 to 255 printable characters; the secret a string of 1 to
  4096 bytes, sealed under the AAD `access_providers|<project>|<name>`,
  or `{"set": true}`, which keeps the stored one (400 without one); the
  rule exactly one of `{"anyone": true}`, `{"emails": […]}`,
  `{"domains": […]}`, `{"groups": […]}` (1 to 100 values; addresses and
  domains kept in lower case). With `groups`, `"claim"` names the claim
  that holds them (at most 255 characters; none, or `groups`: `groups`),
  read from userinfo where it has it, else from the ID token, a list or
  one string; a visitor whose tokens lack it is refused, and
  `ferun-auth`'s log says `groups_sent=false`. `scopes`, at most 10 scope
  tokens of RFC 6749, are asked for after `ferun-auth`'s own.
- The name a DNS label of at most 63 characters (400
  `invalid_provider`); `ferun` is 409 `reserved_name` "ferun is every
  project's provider and cannot be made". An unknown field, or one of the
  other kind, is 400 `invalid_provider` naming it; more than 50
  providers 409 `too_many_providers`.
- A change of `kind`, `issuer`, `clientId` or `rule` ends the provider's
  open visits (`provider_changed`); a change of `url`, of the secret or
  of `scopes` alone does not. Every change sends `ferun_ingress` `env:<id>` for each
  environment that names it (`*` past 256).

**Challenges and visits** (class `provider`: a project principal, or
`ferun-auth`'s service token). A sealed challenge travels in POST bodies
only, never in a path, which is logged. A project principal may answer
only for an environment of its project whose provider is of kind
`project`, with admin on that environment; `ferun-auth` only for one whose
provider is of kind `ferun` or `oidc`. Everything else, a forged or
foreign challenge included, is 404 `no such challenge` (`no such
visit`), never 403.

| Route | Body | Answer |
|---|---|---|
| `POST /api/v1/challenges/open` | `{"challenge": "<sealed>"}` | 200 `{environment: {id, name, project, labels}, host, path, expiresAt, expired, answered, restart, provider: {name, kind}, oidc?}`; `oidc` (`{issuer, clientId, clientSecret, rule}`) only for `ferun-auth` and a provider of kind `oidc`. 404 `no such challenge` when it does not open, is longer than 4096, its environment is gone, being deleted, not public, not `visitors`, names another provider now, its host is not one of the environment's hosts, or the caller may not |
| `POST /api/v1/challenges/accept` | `{"challenge", "subject", "email"?, "name"?, "session"?, "groups"?, "endsAt"?}` | 200 `{"redirect": "https://<host>/.ferun/auth?code=<code>", "admitted": true, "visit": "<uuid>"}`; for kind `ferun` without a grant `{"redirect", "admitted": false}`. 400 `invalid_accept`; 404 as for open; 409 `challenge_expired` "the challenge has expired: send the browser to its restart address"; 409 `challenge_answered` |
| `POST /api/v1/challenges/reject` | `{"challenge": "<sealed>"}` | 200 `{"redirect": "https://<host>/.ferun/auth?code=<rejected code>", "admitted": false}`; the same refusals |
| `GET /api/v1/visits/{visit}` | | 200 `{id, environment, host, provider: {name, kind}, subject, email, name, session, groups, createdAt, endsAt, endedAt, endReason}`, an ended visit too until it is swept; 404 `no such visit` unless the caller may. The visit's binding is never answered |

- **Accept.** `subject` 1 to 255 bytes, `email` at most 254, `name` at
  most 200, `session` at most 255, `groups` a list of at most 1024
  bytes as JSON, each of 1 to 255, none with control characters;
  `ferun-auth` sends of a visitor's groups those of the provider's rule,
  in its order, leaves out what does not fit and logs that it did;
  `endsAt` RFC 3339 after now. The visit ends at `least(endsAt, now() +
  12 h)`. Kind `ferun`: the subject is the `sub` of `--oidc-issuer`'s
  person; a person of that issuer and sub who is not disabled, with a
  grant on the project or on the environment, in a project not being
  deleted, is admitted, anyone else recorded rejected; no `people` row
  is ever made here. In one transaction: the environment locked FOR
  SHARE and checked again, `visit_answers` inserted (its primary key
  takes each challenge once), `visits` inserted; the code is signed after
  commit, from the database's `now()`.
- **A code** is a JWT signed with the token key (`typ`
  `ferun-code+jwt`) that says its outcome; it lives 2 minutes. The
  ingress answers a rejected one by itself. An accepted one is redeemed
  once over the ingress's connection, with the challenge cookie's
  secret beside it; a redeem whose answer was lost may be repeated with
  the same binding for 60 s, and the browser that got the last answer
  holds the visit.
- **The provider's call** (kind `project`, at a renewal): `POST <url>`
  with `{"visit": "<id>"}`, `Content-Type` and `Accept`
  `application/json`, `User-Agent: ferund-visit`, `Authorization: Bearer
  <ask>` and no other credential, no cookie; https only, IPv4, every connect judged by `--deny-prefix`'s
  rule, no redirect followed, 3 s for everything, at most 64 KiB read,
  never inside a transaction and on a context of its own. Only status
  200 with `{"admitted": false}` is a no, which ends the visit
  (`provider_no`); `{"admitted": true}` is a yes; anything else is no
  answer, which keeps it. A visit of kind `project` is asked at most once
  in 8 minutes (an autocommit claim of `asked_at` on the database's
  clock, whichever instance renews), and its token never outlives the
  last asking by more than 15 minutes; kind `ferun` has its grant looked
  up at every renewal; kind `oidc` is asked nothing.
- **The ask** is ferund's signature on the question, since a visit's ID
  is no secret (a token and a code name it): a JWT signed with the token
  key, header `{"alg":"EdDSA","typ":"ferun-ask+jwt","kid":"<the token
  key's ID>"}`, claims `{"iss":"ferun","aud":"<the provider's url
  exactly as stored>","vid":"<visit>","iat","exp":iat+60,"jti":"<22
  characters, 16 random bytes>"}`, base64url without padding. The
  provider answers only an ask that verifies against `GET
  /api/v1/visit-keys`: a Bearer of at most 4096 characters, `alg`,
  `typ` and a known `kid`, the signature, `iss` `ferun`, `aud` its own
  address, `vid` the body's visit, `exp` > now − 60 s, `iat` < now +
  60 s and `exp − iat` ≤ 300 s; anything else is 401 before any lookup.
  It caches the keys, refetching them every hour and, at most once a
  minute, when a `kid` is unknown.
  A replay within the minute asks the same question again: no `jti` is
  kept. Its refusal is no answer here, which keeps the visit.
- **A token** is a JWT of 15 minutes (`typ` `ferun-visit+jwt`, `iss`
  `ferun`, `aud` the environment's ID, `vid`, `sub`, `hst`, `prv`,
  `email`, `name`, `groups`, `vbnd`, `vend`), at most to the visit's end. `vbnd` is
  the hash of a secret only the browser's cookie holds (`visits.binding`,
  set at the redeem): a renewal and a sign-out need the secret, so the
  token an application receives renews nothing.
- **A visit ends** at `ends_at` (`expired`), on the provider's no or a
  lost grant (`provider_no`), at a sign-out on its host (`signed_out`),
  when its environment is unpublished (`unpublished`) or admits another
  provider (`provider_changed`), and at an issuer's back-channel logout
  (`backchannel_logout`). The loop `visits-sweep` (the leader, every 10
  minutes) ends the expired ones, deletes visits a day after their end
  and answers an hour after their challenge's.

**`ferun-auth`'s routes** (class `auth`: a service token of kind `auth`
only, else 401 `{"error": "ferun-auth token required"}`):

- `GET /api/v1/oidc-providers/{project}/{provider}` → `{project, name,
  issuer, clientId, clientSecret, rule}`, the secret opened; 404 `no such
  provider` unless it is of kind `oidc`.
- `POST /api/v1/visits/end` `{"project", "provider", "session"}` or
  `{"provider": "ferun", "session"}` → `{"ended": <n>}`: ends with
  `backchannel_logout` every open visit of kind `ferun` with that session
  (any project), or of that project's `oidc` provider with it. 400
  `invalid_request` without a session or of another shape; a provider of
  kind `project` is 404.

`ferun-auth`'s token is minted with `ferund service-token --kind auth
--name ferun-auth` (`feos-auth-<secret>`); it gets no certificate. It is
used in the cluster only: a call with it that carries `X-Forwarded-For`
(it came through the Gateway) is logged at warn, "ferun-auth's token
used from outside the cluster". Whoever holds it can admit anyone to an
environment of kind `oidc`, and any person with a grant to one of kind
`ferun`, and reads every project's `oidc` client secret: it is mounted in
a pod with no other secret.

**Rolling it out** (migration `0034_visitors.sql`, additive: the release
before neither reads nor writes the new columns and tables). An old
`ferund` instance ignores `access` and gives a guarded environment open
to the ingresses on its streams, and an old ingress serves it open. So
the first release ships without `FERUN_VISITOR_AUTH_URL` (no `ferun` or
`oidc` can be named), no provider is made and no environment set
`visitors` until every `ferund` and every ingress instance runs the new
release (`SELECT count(*) FROM access_providers` and `… FROM
environments WHERE access = 'visitors'` both 0 until then), and
`--visitor-auth-url` is set once `ferun-auth` runs, in a second roll of
`ferund`.

### The ingress service

Every instance serves `ferun.ingress.v1.IngressService`, JSON over gRPC
on the nodes' port under ALPN `ferun-ingress/1` ([The nodes'
port](#the-nodes-port), [api.md](api.md#the-ingresss-api)), from
`internal/ingress/service`:

- **Join** turns a one-time join token of kind `ingress`,
  `feos-ingress-join-<secret>`, into the instance's name and first
  certificate, `spiffe://<td>/ingress/<name>`; a token pinned to a name
  joins it again (its certificates revoked, its WireGuard key cleared and
  retired, its /96 kept). **RenewCertificate** renews only the
  instance's newest certificate (the current one, or, while none is, the
  newest not revoked), never one revoked, also from a time ahead, for its
  own key alone, and not before its renew time less 10 minutes, so that a
  copy of a certificate does not outlive the instance's own. **Hello**
  makes the presenting certificate current, superseding the older ones
  10 minutes ahead, and puts the instance on the mesh with its fixed key
  ([The pods' mesh](#the-pods-mesh)); its answer is the ULA, the
  instance's /96 and address, the apps zone, the project zone and the answering instance.
  `ingress_certs` records every certificate.
- **Sync** streams the instance's table: whole, then the environments
  put and removed, the mesh's nodes when their version changes, `Self`
  (its address, the apps zone, the project zone, its admitted version of `ferun-ingress`)
  when its row changes, the ACME challenges, all of them, when they
  change, and an empty table every 10 s that records the instance as
  seen. Once it has sent the challenges it records their tokens as the
  instance's (`ingresses.challenge_tokens`), again at a heartbeat when
  that write failed. A stream ends `UNAVAILABLE` when its instance's
  table builder has not read the database for 30 s.
- **The table builder** (`internal/ingress/table`) runs on every
  instance that has a stream: it builds each public environment's entry
  from the database (routes of the deployed deployment, else the latest;
  endpoints with their admitted ports; asleep, waking and pending
  counts; its served domains with their certificates, the keys opened
  with `--secret-key-file`'s key), rebuilds an environment on
  `ferun_ingress` `env:<id>` or `ferun_sandbox` of one of its instances
  after 50 ms, the mesh on `mesh`, the ACME challenges on `challenges`,
  and everything on `*`, a reconnect and every 5 s. A replica's change
  reaches the ingress about 100 ms after its commit, and so do a
  certificate and a challenge.
- **Wake** wakes exactly the asleep instances of a routed image service
  of a public environment, each once at a time, in the background
  (`Engine.Sync`, then `Engine.Ensure`, within the preparation budget),
  never on the caller's context.
- **Hold** admits, under the sandbox's row lock, a hold of kind
  `forward` with the holder `ingress:<name>` and a lease of 30 s on a
  running service instance of a public environment without an op;
  releases holds; and with `leaving` releases all of the instance's and
  sets `ingresses.left_at`. The holds keep idle services from pausing
  under a request; the [idle fence](ingress.md#the-idle-fence) covers an
  instance cut off from `ferund`.
- **The access log** is not the service's: an instance writes it into
  the sink itself ([ingress.md](ingress.md#access-log)). An ingress of
  before that still calls `PublishAccessLogs` gets `UNIMPLEMENTED`,
  drops what it holds and asks again a minute later.
- **Following the others' writes.** `ferun_ingress` `ingress:<name>`
  re-checks that instance's connections and has its streams read its
  row (a removal ends them with `PERMISSION_DENIED`); `*` and a
  reconnect re-check every connected instance.
- **Stopping** ([Stopping](#stopping), step 1): new ingress connections
  close, the streams end with `UNAVAILABLE` "instance stopping", Wake
  and Hold answer `UNAVAILABLE`.

### Certificates of domains

`ferund` is the ACME client of the domains' certificates ([ADR
0021](../adr/0021-ingress.md#certificates-ferund-is-the-acme-client),
`internal/acme`, `golang.org/x/crypto/acme`). The domains themselves,
their claims, checks and states, are the domains core's; ACME owns
`domain_certs`, `acme_accounts`, `acme_challenges` and the columns
`next_issue_at`, `issue_backoff_s`, `issue_error` and
`issue_failing_since` of `domains`.

- **The account.** One per directory (`--acme-directory`): an ECDSA
  P-256 key, made by the first instance that needs it and sealed in
  `acme_accounts` under `--secret-key-file`'s key with the additional
  data `acme-account:<directory>`. The directory is the row's primary
  key and the lock: an instance that loses the insert takes the
  winner's key, so two instances never register two accounts. It is
  registered once, agreeing to the CA's terms, with the contact
  `mailto:<--acme-email>`, which a changed flag updates. An account that
  cannot be had (the CA unreachable) is tried again after 1 minute,
  doubling to 30.
- **The loop** `acme-orders` (leader, every 30 s, and on `ferun_leader`
  `acme`): expired challenges are deleted; with a directory, the due
  domains are ordered one at a time, at most 25 a run. A domain is due
  when it is verified, bound to a public environment that is not
  deleting (of a project that is not), routed, its TXT record not missing
  (`record_missing_since` NULL), its `next_issue_at` passed or NULL, and
  either `issuing` or `failed` without a valid certificate, or with a
  certificate past its `renew_after`; new domains go before renewals.
  The claim, in a fenced transaction, moves `next_issue_at` 6 minutes
  ahead, past the order's bound of 5, so that neither a new leader nor
  a crash runs an order twice at once. No call to the CA runs in a
  transaction.
- **An order** is for the one name over HTTP-01, in `--acme-profile`'s
  profile (`golang.org/x/crypto/acme` v0.58's
  `WithOrderIssuanceProfile`): a new order, its
  authorization's `http-01` challenge, whose answer is kept in
  `acme_challenges` (`expires_at` 10 minutes ahead), which notifies the
  ingress's table. The challenge is accepted only once **every ingress
  instance connected now** (joined, on the mesh, not left, seen within
  45 s) holds its token (`ingresses.challenge_tokens`, which each Sync
  stream records after it sent the challenges), at most 30 s; with none
  connected, or one that does not take it, the order fails without the
  CA validating anything, so that no failed validation counts against
  the CA's limits. A self-check through the public name instead would
  reach one instance per request through the balancer, and may not
  reach the balancer from inside the cluster at all. Then the
  authorization and the order are awaited, the order finalized with a
  CSR of a new ECDSA P-256 key, and the chain checked: for the name, for
  the key. Requests to the CA are retried 3 times (a bad nonce, a 5xx),
  never on a rate limit.
- **A wildcard's order** ([ADR
  0045](../adr/0045-hosts-domains-and-certificates.md#certificates-ferund-is-the-acme-client))
  is for `*.<name>` alone, over its authorization's `dns-01` challenge:
  the record goes to the claim's target, `<token>.<--acme-zone>`,
  through `--acme-zone-provider` (an UPSERT of one TXT record, TTL 60 s),
  is accepted only once every server of the ACME zone answers it (its NS
  records and their addresses through the recursive resolver, then each
  address, IPv4 ones when there are any, asked itself; every 5 s, at most
  3 minutes), and is deleted when the order ends, however it ends. The
  CA follows the project's CNAME of `_acme-challenge.<name>` there. No
  ingress instance is asked and no `acme_challenges` row kept. Its
  failures: "the platform has no ACME zone (--acme-zone) …", "the CA
  offers no DNS-01 challenge …", "write the DNS-01 record <target> in
  the ACME zone: …", "the servers … of the ACME zone did not answer the
  DNS-01 record <target> within 3m0s", "the CA's DNS-01 challenge for
  <name> failed: …". A wildcard whose delegation is wrong is not routed
  and so not ordered or renewed. A record a crash left behind is
  replaced by the next order of its claim. Pebble accepts DNS-01 without
  asking DNS too, so the tests fake the zone and its servers.
- **Success** keeps the chain (DER, leaf first) and the key (PKCS #8,
  sealed with `domain-cert:<domain id>`) in `domain_certs`, replacing
  the one before, with `renew_after` at half the certificate's lifetime
  (80 hours of a six-day certificate, 45 days of a 90-day one); it clears `issue_error`,
  the backoff, `next_issue_at` and `issue_failing_since`, deletes the
  domain's challenges, closes its `certificate_failing` and notifies
  `ferun_ingress` `env:<its environment>`. A certificate obtained for a
  domain that meanwhile lost its verification or binding is not kept.
- **A failure** records `issue_error`, readable for the domain's owner:
  "a CAA record of <name> forbids the CA to issue a certificate: …",
  "rate limited by the CA: …", "the CA's HTTP-01 challenge for <name>
  failed: <the CA's detail> (<problem>)", "the ingress instances … did
  not get the HTTP-01 challenge within 30s", "no ingress instance is
  connected to answer the HTTP-01 challenge", at most 1 KiB; the backoff
  `issue_backoff_s`, 3600 s doubling to 21600 s; `next_issue_at` that
  backoff ahead, or the CA's `Retry-After` when that is later; and
  `issue_failing_since`, unless set. The domain's challenges are
  deleted.
- After every order, successful or not, the domains core's
  `Refresher.Refresh(ctx, domainID)` (declared in `internal/acme`)
  re-derives the domain's `state` and `reason`, and notifies the table
  when they changed.
- **Renewals.** The loop is their reconciler: a certificate past its
  `renew_after` is due like a new domain. A six-day certificate is
  renewed after 80 hours and leaves 80 for failures, which are tried
  again at least every 6 hours; after 24 of them the incident opens. A
  domain in `dns-moved` is not routed and so not renewed: HTTP-01 could
  not succeed. ARI (RFC 9773) is not asked, since `x/crypto/acme` has no
  client for it; an order per domain every 80 hours stays far below
  Let's Encrypt's limits (five certificates of one name a week). A
  `ferund` (or CA) outage longer than a certificate's remaining life
  leaves the ingress serving an expired certificate from its cache: with
  six-day certificates that is about three days after the last renewal.
- **Incidents.** A domain served (`served` or `dns-moved`, its
  certificate valid) whose orders have failed for 24 hours gets
  `certificate_failing` on its environment, object `domain/<name>`, the
  environment's latest deployment, with the last error and the expiry in
  its summary; once, whatever the deployments; a renewal that succeeds
  closes it.
- **The table** carries a served domain (`served` or `dns-moved`,
  verified, bound to a public environment of its project, its
  certificate's `not_after` ahead) as one more host of its environment
  with its chain and key, and every pending challenge to every
  instance ([ingress.md](ingress.md#what-it-holds)). A wildcard's host
  is `*.<name>`, after the names; it retires no default host. The
  ingress looks a request's host up as it is, then as `*.` and its
  parent, and the certificate by SNI the same way, so that a name's own
  domain wins over a wildcard.
- **Tests** run against Pebble, Let's Encrypt's test CA, in docker
  (`hack/go/with-pebble`), not a CA of the tests' own. Pebble accepts a
  challenge without fetching it, so the tests check that every instance's
  port 80 answers the challenge before it is accepted.

### The ingress's admin API

- `POST /api/v1/admin/join-tokens` takes `kind`, `node` (the default) or
  `ingress`, and `name` (`node` is its older alias; both given and
  different is 400), and answers `{id, token, expiresAt, kind, name,
  node}`, so that an operator sees a node's token issued by an instance
  that knows no kinds; an ingress's token is
  `feos-ingress-join-<secret>.<pin>`. `GET` lists each token's `kind`.
  `ferund join-token --kind ingress [--node <name>]` issues one without
  REST.
- `GET /api/v1/admin/ingresses` lists the instances, removed ones
  included: name, status, joined and removed, mesh prefix, address,
  endpoint and public key, version, last seen and left, `connected` (seen
  within 30 s, on the database clock), `admittedVersion`, the
  certificate's expiry.
- `DELETE /api/v1/admin/ingresses/{name}` removes an instance (204, or
  404): a status, never a deleted row. Its certificates are revoked, its
  streams and connections closed on every instance, and it leaves the
  mesh's peers and `ferun-ingress`; a token pinned to its name joins it
  again.

### Domains

A domain ([ADR 0021](../adr/0021-ingress.md)) is a project's claim on one
name, proven by a TXT record of the claim's token at
`<--domain-challenge-label>.<name>`, bound to at most one environment of
the project, and routed to the ingress by a CNAME to `--edge-name`, an
ALIAS, or A and AAAA records of the edge's addresses. `internal/domains`
holds the claims, their bindings, their checks, the states derived from
them and the incidents of their environments. With `--edge-name` empty,
domains are off: no claim is made, no check runs.

**Certificates** are ACME's ([Certificates of
domains](#certificates-of-domains)): a verified, bound and routed domain
waits in `issuing` until ACME kept its certificate, and is `served` with
it from then on.

**The routes**, project class, JSON in camelCase. `{id}` is the domain's
UUID; a domain of another project, or anything that is no UUID, is 404 "no
such domain". `{env}` resolves as the environments' routes resolve it,
by UUID or name.

| Method and path | Answers |
|---|---|
| `POST /api/v1/domains` `{name, labels?}` | 201 the domain; 400 `invalid_name`; 422 `reserved`; 409 `too_many_unverified`, `domains_off`, `wildcards_off` (a wildcard without `--acme-zone`) |
| `GET /api/v1/domains?environment=<env>&label=k=v` | `{domains: [...]}`, oldest first, the labels ANDed; 404 "no such environment" |
| `GET /api/v1/domains/{id}` | the domain |
| `PUT /api/v1/domains/{id}/environment` `{environment}` | the domain, bound or moved; 400 without `environment`; 404 "no such environment"; 409 "environment X is being deleted"; 409 `superseded` |
| `DELETE /api/v1/domains/{id}/environment` | the domain, unbound |
| `POST /api/v1/domains/{id}/check` | the domain after one check now (its lookups bounded by 15 s, not cut when the caller leaves; a timeout is a failed lookup); 409 `domains_off` |
| `DELETE /api/v1/domains/{id}` | 204 |

- **A claim.** The name is trimmed, lowercased, loses one trailing dot,
  and must be a host name of ASCII letters, digits and hyphens of at
  least two labels whose last begins with a letter: no address; an
  internationalized name is given as its A-label, and one in Unicode is
  refused with that hint. A **wildcard** is `*.<name>`, the `*` the whole
  first label and `<name>` such a name ([ADR
  0045](../adr/0045-hosts-domains-and-certificates.md#a-wildcard-is-a-domain-of-its-own)):
  it serves every name one label below `<name>`, not `<name>`, which is a
  claim of its own; its TXT record stands at
  `<--domain-challenge-label>.<name>`, beside those of claims of
  `<name>`. It needs `--acme-zone`. The apps zone, the project zone,
  `--edge-name`, `--acme-zone` and every `--domain-reserved` zone, and
  every name under them, are reserved, and so is a wildcard whose
  `<name>` is or whose `*` would stand for one of them. Any number of claims may name one name, of one project or of
  several; a project holds at most `--domain-unverified-max` claims that
  are not verified (unverified, lapsed or superseded), counted under its
  row's lock. The token is 32 characters of lowercase base32 from 160
  random bits.
- **A binding** is allowed before verification. A bind or a move sets
  `bound_at`, clears `was_routed` and `dns_moved_since` (a new binding
  starts no grace), resets the backoff and has the domain checked at
  once; binding where it is bound changes nothing. An environment's
  deletion unbinds its domains (`ON DELETE SET NULL`).
- **The answer**: `id`, `name`, `labels`, `environment` (its UUID or
  null), `verification`, `state`, `reason`, `records` (the TXT record's
  `name` and `value`, the `cname` to set, the edge's `addresses`: what
  `--edge-name` resolves to plus every `--edge-address`; `apex`, always
  null, since ferund does not look up a name's zone and the owner picks
  the CNAME or the addresses; `delegation`, a wildcard's CNAME `{name,
  value}`, `_acme-challenge.<name>` to `<token>.<--acme-zone>`, null for
  a name), `wildcard`, `found` (what the last answer showed:
  `txt`, `cname`, the canonical name when it differs from the name, for
  information only, `addresses`, a wildcard's of a fresh name below it,
  and `delegation`, a wildcard's CNAME chain of its `_acme-challenge`
  name), `warnings` (`recordMissingSince`,
  `dnsMovedSince`, `deactivatesAt`, the earlier of the two plus the grace,
  `checkFailing`, the last lookup's error, and `certificateFailing`, the
  last order's error while the domain has a certificate),
  `certificate` (`notBefore`, `notAfter`, `issuedAt`, `renewAfter`,
  `serial` of its current certificate, or null), `createdAt`, `verifiedAt`, `boundAt`, `checkedAt`,
  `nextCheckAt`. Times are RFC 3339 in seconds; one that is not there is
  null. The answer's state is derived when it is read; the stored one may
  lag behind an environment's deletion by a settle.

**The state** is derived in one place (`domains.Derive`), the first rule
that matches: not verified, its verification (`unverified`, `lapsed`,
`superseded`); `unbound`; its environment not public or being deleted,
`unpublished`; its routing grace run out, `inactive`; a routing grace
runs and it has a valid certificate, `dns-moved` (served on, not
renewed); not routed, `waiting-for-dns` (also while a routing grace runs
without a valid certificate); a valid certificate, `served`; its last
order failed, `failed`, the order's error the reason; else `issuing`,
"waiting for its certificate". A certificate that expires changes the
state without a write: `domains-settle` catches it.

**The checks.**

- **The lookups** use Go's own resolver (`net.Resolver` with
  `PreferGo`), with absolute names, so that no search domain is tried,
  and ask the servers of the zone that holds a name, so that a record
  just set counts at once, also for `POST …/check`, and no cached
  negative answer delays it. The zone is the nearest of the name and its
  parents that has NS records and owns no CNAME (an NS query for a
  CNAME's owner answers with its target's NS records); its NS records
  and their addresses come from the recursive resolver, `--dns-resolver`
  or else the system's, and a resolver whose dial goes to those servers
  (IPv4 ones when there are any, the next one at every dial) asks
  `LookupTXT` of the TXT record's name and `LookupCNAME` of the name. A
  CNAME is followed at its target's zone (at most 8); where the chain
  ends, `LookupIPAddr` gives the addresses, and the chain is
  `found.cname`. The edge's own addresses come from the recursive
  resolver. `TestResolverLive` (`FERUN_TEST_LIVE_DNS=1`) runs it against
  the internet.
- **When.** The loop `domains-check` takes up to 64 due domains
  (`next_check_at <= now()`, never a superseded one) `FOR UPDATE SKIP
  LOCKED`, moves their next check 5 minutes ahead as a lease, and checks 8
  at once; the lookups run outside any transaction, and each result is
  written in a short transaction that locks every claim of the name,
  oldest first. An unverified or lapsed claim is checked after a backoff
  from 60 s, doubling up to 3600 s, which `POST …/check` and a bind reset;
  a verified one every hour, and every 15 minutes while a grace runs, the
  last check at the grace's end.
- **What counts.** Only an answer counts as wrong: NXDOMAIN or no TXT
  record without the token, addresses that are not all the edge's. A
  lookup that fails (a timeout, SERVFAIL or another error that is not
  NotFound, no edge address known for comparing addresses) sets
  `check_error` and `check_failing_since` and changes nothing else; what
  it found before stays. A grace that ran out deactivates the domain at
  its end all the same, since the state follows the time.
- **The proof.** A claim whose token the TXT record shows is proven.
  While no claim of the name is verified, or the verified one's token is
  gone, the oldest unverified or lapsed claim shown becomes verified, and
  the verified one, if any, `superseded` at once: its binding ends, its
  environment gets `domain_superseded`. If the record shows the verified
  claim's token beside others, it stays verified. A verified claim whose
  token is gone and no other's shown starts its TXT grace
  (`record_missing_since`); the token back ends it; at the grace's end
  the claim lapses. A lapsed claim keeps its binding and is verified
  again by its token unless another claim was verified meanwhile. A
  superseded claim is not checked and cannot be bound; it is deleted and
  claimed anew.
- **The routing** is looked up for every claim but a superseded one: it
  is routed when its name resolves to at least one address and every one
  is an edge address, which covers a CNAME, an ALIAS and A records alike.
  A bound domain routed once since its bind (`was_routed`) that is not
  routed now starts its routing grace (`dns_moved_since`) when it is
  verified; routed again ends it; at the grace's end it is `inactive`,
  and stays verified and bound.
- **A wildcard's routing** is two records: a fresh name below it, 16
  random characters of lowercase base32 and a check's own, resolves to
  the edge alone, and the CNAME chain of `_acme-challenge.<name>`, each
  link asked at its zone's servers, reaches `<token>.<--acme-zone>`
  (`delegated`). Both right is `routed`, and the grace and the states are
  a name's; either lookup failing changes nothing. The reasons and the
  incidents name the record that is wrong: the delegation while the last
  answer did not show it, else the names below.
- **Incidents** on the bound environment, object `domain/<name>`, on its
  latest deployment: `domain_record_wrong` when a grace starts (which record
  since when, and `deactivatesAt`; one incident for both records, its
  summary rewritten), closed when no grace runs; `domain_deactivated`
  when a grace ran out, closed when the domain is active again;
  `domain_superseded`. A domain that leaves an environment closes its
  open `domain_record_wrong` and `domain_deactivated` there.

**Every write** of a domain goes through one step (settle): a TXT grace
that ran out lapses the claim, the state is derived, a checked domain is
rescheduled, the incidents follow, and the row is written. A change of
the binding or the state sends `ferun_ingress` `env:<id>` for the
environment before and after. The environments service runs the domains'
hook in the transaction that changes an environment's publicity or marks
it deleting, so that its domains' states follow at once. The loop
`domains-settle` (30 s) settles what changed without a write of the
domain's own, an environment's deletion or a publicity changed by
another writer; it leaves a grace's end to the check due then, which
first looks whether the record is right again.

## The sink

`ferun-sink` keeps the platform's logs ([ADR 0026](../adr/0026-the-sink.md),
[sink.md](sink.md)): a program of its own, which `ferund` neither carries
nor waits for. `ferund`'s part:

- **Labels.** The insert of an environment's instance or job run, of a
  project's job's pod and of a sandbox writes `sandboxes.log_labels`
  (`model.Log*`): `ferun.project`, `ferun.instance` (the row's ID),
  `ferun.environment` (every row's since `0032`, ADR 0035); an
  instance's `ferun.kind`, `ferun.object`, `ferun.replica`,
  `ferun.deployment` (the deployment the instance was inserted for: a
  kept instance's later deployment does not change it; a pod made before
  `0025`'s version may carry it under its earlier word `ferun.release`,
  which the sink reads too), a job run's
  `ferun.attempt`; a project's job's `ferun.job` (its ID), `ferun.attempt`
  `1` and, when it asked, `ferun.retention_days`; a sandbox's
  `ferun.kind` `sandbox` and `ferun.object` its ID. The engine sends them
  as `CreatePodRequest.log_labels`, beside the spec: a create delivered
  again finds its pod whatever the labels, and a restore sends none
  (`feosd` keeps the pod's record). A sandbox made before `0032` got its
  labels from the migration, which its pod takes at its next restore.
  A create with labels also names `log_redact`, the values its node
  replaces with `[redacted]` in the lines it ships: asked of the
  controller at each create (`LogRedact`, the engine's `LogRedactor`)
  and stored nowhere, the secret values a stored tail is redacted of
  ([Logs](#probes-exits-and-restarts); a project's job's secrets and image
  credentials) with their userinfo escaping. A failure there fails the
  create before any pod call. Every restore (`RestorePodRequest`, also
  a repair's) sends the labels and the redactions too, with the same
  failure: a node without the pod's record, where a hibernated pod is
  restored, takes them from there.
- **Parts.** A tail read from the node or the sink joins a partial
  entry (a 64 KiB part of a longer line, or one the guest left
  unfinished for a second) with the next entries of its source up to one
  that is not partial, cut to the line budget.
- **The nodes.** Every `TelemetryResponse` names `--sink-endpoint`
  (`sink_endpoint`), a name as one of its addresses per node, looked up
  every 10 s (`fleet/sink.go`); empty, the nodes ship nothing.
- **Reads.** With `--sink-url`, the objects' logs call (a replica's or an
  addon's instance, a job's latest run) and a running project's job's logs
  ask the sink first: `GET <sink-url>/api/v1/logs?instance=<sandbox ID>`
  (`job=<ID>` for a project's job) `&container=main&direction=backward&since=<the row's creation, the run's
  start>&limit=500`, paged by its `cursor` up to `lines` and the answer's
  budget (8 KiB a line, 4 MiB), with the caller's own credentials
  (`auth.Project.PassOn`: its bearer, or a session's cookie
  `__Host-ferun_session` and `FeRun-Project`), so that the sink answers what the
  caller may read only (ADR 0031). A sink that fails or has no
  line leaves the read to the node, as before; a paused instance whose
  lines the sink has is answered, not 409 "paused". A project's job's log
  is the sink's also once it has ended (its node redacted the lines),
  its kept tail when the sink has none; a running job's sink lines are
  redacted of its secrets again. An attached service's process log is
  the node's.
- **The access log.** `…/access-logs` reads the ingress's lines of the
  environment from the sink alone (ADR 0026 §8), with the caller's
  credentials as the logs calls: `GET <sink-url>/api/v1/logs?environment=<ID>&source=ingress&direction=backward&since=0&until=<beforeTsNs − 1>&trace=<traceId>&limit=<the rest>`,
  paged by its `cursor` (at most 8 pages) until `limit` records, each
  line's JSON an `AccessLogRecord`. Without `--sink-url` (or a bearer or
  session: a caller within the process) it answers 503 `no_log_store`; when the sink fails, 503
  `log_store_unavailable` with `Retry-After: 5`, and the error is
  logged. `ferund` keeps no copy: its table `access_logs` (`0016`) was
  dropped on 2026-10-31 by `0020`, its records not moved, by Malte's
  decision that no history is needed. A previous version beside `0020`
  in a rolling deploy fails its partitions' run, its `PublishAccessLogs`
  and the table part of its `…/access-logs` until it is replaced.
- **The traffic.** `…/traffic` (FeCode ADR 0009 §4) is aggregated by
  the sink from server spans ([traces.md](traces.md#reading-the-traffic)),
  with the caller's credentials as the logs calls, in two reads:
  `GET <sink-url>/api/v1/traffic?environment=<ID>&service=<name>…&since=<ns>&until=<ns>&step=60s|900s&source=app&skip=<service>:<path>…`
  for the image services of the desired and deployed deployments, their
  own spans without those of an HTTP readiness check's path, and the
  same with `source=ingress` for the services that their routes send
  the ingress to (an attached service's routes only the route door
  serves). A service's own count is its traffic, wherever its requests
  came from; a routed service that sends no spans gets the ingress's
  (`source` says which). Without an image service the sink is not asked
  and `services` is empty. `ferund` fills the steps the sink leaves out
  with zeros and `null`, leaves out the services without requests and
  turns ns into ms to a tenth. A sink older than `source` answers the
  ingress's count to both reads, so it is rolled out first. The 503s are those of `…/access-logs`; a sink without the
  route (older than `ferund`) answers 404, which is a 503
  `log_store_unavailable` too.
- **The bindings' use.** `…/bindings/usage` is counted by the sink from
  the pods' egress spans ([traces.md](traces.md#reading-the-bindings-requests)),
  with the caller's credentials as the logs calls, in one read:
  `GET <sink-url>/api/v1/egress?environment=<ID>&since=<ns>&until=<ns>`,
  the window that ends now. `ferund` adds the latest deployment's
  bindings that had no request and turns ns into RFC 3339. Without
  `--sink-url`, a credential, or with the sink failing or without the
  route (404), it answers the bindings with zeros and `unavailable`, not
  a 503, and logs the sink's error.
- **`GET /api/v1/project`** (project class, member), which the sink asks
  for its readers: `{"project": "<name>", "createdAt": "<RFC 3339>",
  "role": "read"|"write"|"admin"|"", "environments": ["<ID>", …]}`
  (`api.Project`) for any principal, a token or a session with
  `FeRun-Project`: when the project was made (a project made under a
  name again is another, ADR 0056, and the sink reads a project's streams
  and spans from then on), its role on the project (`""`: none, an operator's
  `admin`) and the IDs of the environments it holds a grant on, sorted.
  A principal of environments only (`role` `""`) is answered only with
  `?filter=environments`, which a sink that filters by environment
  sends; without it 403 `role_required` (read on the project), since a
  sink of before people reads any answer as the whole project's. 401 for
  no principal, 404 for a project it holds nothing in.
- **Reads for a session.** The sink trusts no one but ferund's answer:
  `ferund`'s own reads for a person pass the session's cookie and
  `FeRun-Project` on, as the browser does where the sink is served under
  `ferund`'s host, and the sink asks `/api/v1/project` with them. No
  service credential reads the sink for a project. A sink of before
  people takes tokens only: there a session's `…/access-logs` and
  `…/traffic` answer 503 `log_store_unavailable` and its logs calls read
  the node, so the sink is deployed first.
- **Service tokens.** `ferund service-token --kind sink --name <name>`
  prints `feos-sink-<secret>` once, `--kind auth` (`ferun-auth`'s,
  [Visitors](#visitors)) `feos-auth-<secret>`, which gets no
  certificate; `service_tokens` keeps its SHA-256,
  kind, name, creator, creation and last use, and an activity row
  (`service_token_created`) says who made it. `GET
  /api/v1/admin/service-tokens` lists them (never the token), `DELETE
  /api/v1/admin/service-tokens/{id}` revokes one (`{revoked}`, an
  activity row `service_token_revoked`); the certificates issued under it
  live on until their end.
- **`POST /api/v1/service-certificates`** (service class: `Authorization:
  Bearer feos-sink-…`) `{"csr": "<PEM CERTIFICATE REQUEST>"}` →
  `{"certificate": "<PEM leaf and issuer>", "bundle": "<PEM roots>",
  "notAfter": "<RFC 3339>"}`: a server certificate (ServerAuth) for the
  CSR's key (Ed25519 or ECDSA P-256), valid 24 h, its one URI
  `spiffe://<td>/sink/<name>` (`pki.SinkID`, `pki.ParseSinkID`) and no
  DNS name or address, which no pod's certificate may name. An unknown or
  revoked token is 401 "unknown service token", a CSR that is not one
  400, and more than 10 requests of a token within an hour (counted on
  the token's row, on the database's clock) 429; each certificate is an
  activity row (`service_cert`, credential).

## The activity log

`activity` holds ferund's own rows (tool calls, ops, runs, state changes,
placements, credentials, sign-ins) and the nodes' (pod events, `feosd`
starts and stops, `feos-authn`'s audit records), as events and spans:
runs (`run-<uuid>`) are roots, an op is a child of its run. ferund's rows
are written in batches from a bounded queue that never blocks a request
and counts what it drops; rows that must commit with a lifecycle write go
in that transaction. `activity` and `traffic_records` are partitioned by
day and dropped after `--activity-retention` and `--traffic-retention`.

## The test node

`internal/testnode` speaks feosd's side of the wire: it joins with a
token after checking the pin, keeps a node connection and an uplink to
every listed instance, reports telemetry with the inventory hash,
publishes events with acknowledgements, renews its certificate, and asks
for pods' credentials. Its pods live in memory under feosd's rules (short
IDs and UUIDs, their TAP devices named as feosd names them, so that two
pods whose UUIDs begin alike collide), hibernate into an object store in
memory or in a directory that several test nodes share, and have a fake
guest: commands run in a directory per pod, the tools work on it, watches
answer from a script, ports dial local addresses. It can restart, crash and be partitioned, and its mutating pod
calls can stop where today's feosd stops when their request is cancelled,
which proves that ferund never cancels them. Its hibernations run as
feosd's do: in a task of their own, which further calls join and a resume
abandons until the head is put; the script points `HibernateUpload` and
`HibernateHead` hold one in its upload or right after its point of no
return. With `ResumeWaitsForHibernation` it plays a feosd that does not
report its hibernations, whose resume waits for one. With `Mesh` it is on
the pods' mesh: it asks `JoinMesh` with a random key and its endpoint on
every new uplink and whenever its endpoint changes, and keeps the peers
that `MeshService` gets in memory; without, `MeshService` answers
`FAILED_PRECONDITION`. For the environments it serves `VolumeService`
(a create idempotent by ID with the same size and labels,
`ALREADY_EXISTS` otherwise; a pod claims its volumes at its create, all
or none, `FAILED_PRECONDITION` at once for one missing or held;
AVAILABLE, ATTACHED, CHECKPOINTED; a restore takes them over under
feosd's rules and leaves nothing behind when they refuse it; no delete of
a held one), `SecurityGroupService` (members and rules checked as
feosd does; no delete of a group a pod names; with
`CheckSecurityGroups`, a pod naming a group the node lacks goes FAILED
"the node does not have the security groups …") and `NameService`
(names, addresses and includes checked as feosd does, deltas from the
version it has, no delete of a table a pod names; with
`CheckNameTables`, a pod naming a table the node lacks goes FAILED "the
node does not have the name tables …"; `Resolve` answers a pod's name
as feosd's resolver does; with `NoNameService` it serves none, as a
feosd from before), reports a pod's IPv6
address, gives a pod a new microVM pid on every boot and restore, and
its script exits a container with a code (`ExitContainer`), appends to
its log (`AppendLog`, served by `StreamContainerLogs` with `tail_lines`,
capped as the guest's at 10000 lines and 4 MiB from the log's end, a
line that starts further back cut to its last whole 64 KiB parts within
them; it sends each line as one entry, where the guest splits a line
over 64 KiB into parts), sets a pod's exec
and port addresses (`SetPodExec`, `SetPodPortAddr`), and drops a pod's
record without an event (`ForgetPod`), as a node that comes back
without the pod does, its volumes let go; an exec into a pod labelled
`ferun.environment` exits 0 by default, so that addon probes and
provisioning pass. Its `Config` drives an environment end to end:
`ContainerExits` make the main container of an environment's pods exit
a while after each boot, by a glob over their `ferun.object` label (the
first rule that matches counts), so that deploy jobs finish and a
service crash-loops, and a rule `process/<name>` ends a fake process;
`FakeProcesses` answers the control plane's process scripts
(`process_start` and the attached services' start, listing, logs and
stop, the pruning of a detached start, a working directory that is not
in the pod's directory) in memory, without running anything: a process
runs until it is stopped, its pod boots anew or a rule ends it;
`StartLog` appends a line to a container's log at every boot and at an
exit of a rule; `PortAddrs` are where a port forward to a pod's port
dials in place of `127.0.0.1:<port>`. `ferun-testnode` runs one for
development:

    ferun-testnode --join-token feos-join-<secret>.<pin> \
        --server-name ferun.example.com --addr 127.0.0.1:7443 \
        [--name NAME] [--trust-domain feos.local] [--state-dir DIR] \
        [--object-store NAME | --object-store-dir DIR] [--pending-delay 2s] \
        [--mesh [--mesh-endpoint ADDRESS:PORT]] \
        [--fake-exec] [--check-security-groups=false] \
        [--check-name-tables=false] [--no-name-service] \
        [--exit '<object glob>=<code>[@<delay>]' ...] [--fake-processes] \
        [--start-log] [--port-addr <port>=<host:port> ...]

`--fake-exec` makes every exec into a pod exit 0 without running
anything; `--check-security-groups` and `--check-name-tables` (both on
by default) fail a pod whose groups or name tables the node does not
have, as feosd does; `--no-name-service` plays a feosd from before the
`NameService`. `--exit`, repeatable, is a
rule of `ContainerExits`: `job/*=0@3s`, `service/crasher=1`; the delay
is 2 s when it names none, and a negative code exits without a code, as
on a node that reports no exit status. `--fake-processes`, `--start-log`
and `--port-addr` (repeatable) set the fields of those names. Every flag
has a variable `FERUN_TESTNODE_<NAME>`, which the flag overrides. SIGHUP
restarts the node gracefully, as an upgrade of feosd does, and SIGUSR1
logs its pods, volumes, security groups and name tables as one JSON
line. An
environment with addons, deploy jobs, attached services and routes runs
end to end against a ferund with `--secret-key-file` and test nodes with
`--fake-exec --fake-processes --exit 'job/*=0@3s' --start-log
--port-addr 8080=127.0.0.1:18080`, a local server on `127.0.0.1:18080`
answering what the pods would on 8080
([development.md](../development.md#ferun)).

## Operations

### Deployment

One shape at every size: instances of `ferund`, PostgreSQL, and nodes
that dial the instances.

- **One machine.** The package `ferund` ([below](#the-package)), and
  PostgreSQL beside it without replicas; feosd on the same machine dials
  the control plane on the loopback with the same mTLS. Without
  `--node-advertise-address`, nodes reach the instance by the name they
  were configured with.
- **Several instances**, from the container image (`go/Dockerfile`,
  distroless, non-root, ports 8100 and 7443) or the package: an HTTPS
  balancer in front of the front doors, a TCP passthrough or DNS in front
  of the nodes' port, and every instance with a `--node-advertise-address`
  at which nodes reach that very instance. `deploy/k3s/ferun/` is an
  example deployment on k3s; `deploy/gardener/ferun/` runs three
  instances over a CloudNativePG cluster of three, on three workers.
- **The ingress**, beside either: instances of `ferun-ingress` that reach
  the nodes' port and the nodes' mesh endpoints, behind a balancer of
  their own; `deploy/gardener/ferun-ingress/` runs two
  ([ingress.md](ingress.md#kubernetes)).
- **Rollout order.** Roll ferund before the nodes' feosd. A new ferund
  covers an old feosd: its deadlines are longer than the old feosd's
  steps, and the old feosd sends no busy marker, so everything reads as
  before. An old ferund does not cover a new feosd: its pause gives up
  after 2 min and 4 s/GiB while the new feosd's suspend may take 190 s
  and 5 s/GiB ([The suspend's budget](node.md#the-suspends-budget)), it
  records "pause failed" and syncs the late suspend without resetting
  `paused_at` (so hibernate-after fires at once), and it takes the busy
  marker for an ordinary failure, so that a guest marked busy is
  reported unreachable and a repair's busy `StopPod` is followed by a
  `StartPod`.
  The one exception is migration `0011`, the mesh's /96s
  ([The pods' mesh](#the-pods-mesh)): a feosd of before refuses a /96 and
  every list of peers that holds one, so roll feos-node first, where its
  ferund is already of 0011's base, then ferund, then restart feos-node's
  pods, at which each node takes its /96. Until that restart, pods on
  different nodes do not reach each other over the mesh.
- **Labels per zone, `0029`.** `host_labels` gets its zone and the key
  `(zone, label)`, and `environments.host_label` loses its unique index
  (ADR 0031, the project zone). An instance of the previous version beside
  it claims labels with `ON CONFLICT (label)`, which no constraint
  matches any more: its first publishes (`PUT …/public` of an environment
  without a label) and chosen labels (`hostLabel`) fail with 500 until the rolling
  deploy replaces it, and a retry on a new instance succeeds; everything
  else it does, reads of labels included, goes on. No index avoids this
  window (a partial unique index on `label` serves no `ON CONFLICT
  (label)`, and a unique label across zones is what `0029` ends; see the
  migration); to have none, roll ferund with the `Recreate` strategy for
  this one deploy, at the price of a short outage of the API instead. Roll ferun-ingress with the project zone's
  certificate before ferund gets `--project-zone`; an ingress of before
  serves the project zone's hosts with the apps zone's wildcard and keeps
  their cookies' `Domain`.
- **Clients first for `0021`.** From `0021` on, the environments' API
  answers the release states, `deployed` and the stopping phase in
  their new words alone (ADR 0018, "The states' words"): roll a FeCode
  that reads both vocabularies before that ferund.
- **The deployments' word, `0024` then `0025`.** The version of `0024`
  serves the deployments' routes and keys and the releases' beside them,
  and writes the log label `ferun.deployment` beside `ferun.release`; roll
  it (`ferund`, `ferun-sink`, `ferun-ingress`) before FeCode moves to the
  new names. The version of `0025` serves the new names alone and stops
  writing `ferun.release`: roll it once FeCode uses the new names only and
  no `ferund` before `0024` is left (ADR 0018, "The deployments' word").

### Requirements

- **PostgreSQL 17 or newer.** With replicas it must replicate
  synchronously (`synchronous_commit = on` with `synchronous_standby_names`
  naming at least one standby, or `remote_apply`), so that a failover
  never loses a commit that ferund acknowledged: a booking, an op's
  begin, an event's acknowledgement. ferund sees a failover as a
  reconnect, after which it reconciles every node it is connected to.
  Three PostgreSQL instances on three machines keep this through the
  loss of any one: a commit waits for one of the two standbys (`ANY 1`,
  CloudNativePG's `dataDurability: required`), so a lost machine leaves
  a primary and a synchronous standby, writes go on, and a failover
  loses no acknowledged commit (RPO 0); only with both standbys gone
  does every commit wait. A failover must promote only a standby that
  has every acknowledged commit (CloudNativePG's `failoverQuorum`: with
  two standbys and `ANY 1`, while both are ready), and a standby must
  count as ready only while it streams (readiness probe of type
  `streaming`), and for longer than a lost machine takes to be noticed,
  so that both are still ready when the primary's machine is lost.
  Two instances cannot have both: with required durability every write
  waits while the standby is down, and with preferred durability, which
  goes on accepting writes, those are on the primary's volume alone,
  and only `failoverQuorum` keeps a failover from losing them. The
  guarantee holds for replication stalls shorter than
  `statement_timeout` (30 s): PostgreSQL ends a commit's wait for a
  standby when the statement is cancelled and reports the commit done,
  so a primary cut off from its standbys must stop well before that
  (CloudNativePG: liveness every 5 s, 3 failures). The server must
  notice a client that vanished; ferund's sessions ask for it
  ([The database](#the-database), Sessions).
- **Connections.** An instance holds up to 32 pooled connections
  (`pool_max_conns` in the URL changes it) and one for LISTEN. A
  stopping instance keeps them until it ends, up to its termination
  grace, so `max_connections` must cover the revisions alive within
  that grace × instances × 33, plus what else connects: 400 for three
  instances and two deploys within twelve minutes (3 × 3 × 33 = 297).
  Point the URL at the name that follows the primary (CloudNativePG's
  `-rw` service) with `target_session_attrs=read-write`, so that a
  connection that lands on a standby during a switchover is refused at
  once rather than at its first write; the password may come from
  `PGPASSWORD`.
- **Kubernetes.** Roll one instance at a time with a surge
  (`maxSurge: 1`, `maxUnavailable: 0`, `minReadySeconds`), spread the
  instances over the machines (topology spread, not required
  anti-affinity: on three machines a rolling deploy's fourth instance
  would find none), and give them a PodDisruptionBudget of
  `maxUnavailable: 1`. /readyz passes once the nodes have dialled a new
  instance, at the latest 30 s after its start
  (`deploy/k3s/ferun/ferund.yaml`).
- **Termination grace.** A stopping instance finishes its requests, its
  tool calls and its ops for up to `--shutdown-grace` (11 minutes) before
  it closes its node connections. Whatever stops it waits at least that
  plus 60 s ([Stopping](#stopping)): the package's unit has
  `TimeoutStopSec=720`, and a container deployment sets its termination
  grace period (Kubernetes: `terminationGracePeriodSeconds`) to at least
  `--shutdown-grace` plus 60 s, 720 s. The default of 30 s kills ferund
  long before the tool calls in flight end. A longer or shorter
  `--shutdown-grace` moves both; one below 600 s, a keyed `bash`'s
  longest timeout, can cut keyed calls that were sent before the stop,
  and one below 630 s refuses a keyed `bash` of 600 s from the drain's
  start ([Calls that outlive their
  caller](#calls-that-outlive-their-caller)). In a
  rolling deploy, a stopping instance whose calls still run lingers
  beside the new ones for up to the grace and 60 s, 12 minutes by
  default.
- **The front-door balancer:** an idle timeout of at least 60 s (MCP's
  keepalive comes every 25 s), no response buffering (MCP's answers, the
  watches' events and forwarded responses stream; the watches send
  `X-Accel-Buffering: no`, the rest needs the balancer configured so),
  long-lived responses (a tool call may run minutes, an event stream
  days), and no routing by Host for `/fwd/`: FeCode sets the Host of a
  forward to its preview host.
- **The nodes' balancer** passes TCP through; a proxy that terminates TLS
  or reads HTTP/2 breaks the node connection and the client
  certificates. Nodes connect to every instance listed to them, which is
  why every instance sets `--node-advertise-address`. The ingress's
  instances connect through it too, to one instance at a time.
- **For the ingress**: a meshed cluster (`--pod-network mesh`), since the
  ingress reaches pods only over the mesh; `--apps-zone` on every
  instance, its wildcard DNS record at the ingress's balancer and its
  wildcard certificate in the ingress's files; UDP between the ingress's
  endpoints and the nodes' mesh endpoints. In a rolling deploy, issue
  ingress tokens and publish environments only once every instance runs
  a version with the ingress: an older instance issues a node's token
  whatever kind is asked, and its writes send no `ferun_ingress`.
- **For domains**: `--edge-name` on every instance, its A and AAAA
  records at the ingress's balancer (and `--edge-address` for addresses
  it does not resolve to), the platform's own domain in
  `--domain-reserved`; DNS from the instances to `--dns-resolver` (or the
  system's resolvers), a resolver that resolves names on the internet.

### The CA ceremony

1. On a machine kept offline, `ferund init-ca --root-dir ROOT --dir CA
   --dns-domain example.com --trust-domain run.example.com`: the root's key
   stays in `ROOT` and never reaches an instance.
2. `CA` (the issuer, `issuer.json` and `bundle.crt`) goes to every
   instance's `--ca-dir`. `init-ca` writes `issuer.key` with mode 0600 for
   whoever ran it; ferund must read it, and no one else. With the
   package: `chgrp ferun /etc/ferun/ca/issuer.key && chmod 0640
   /etc/ferun/ca/issuer.key`; in the container image, its user 65532 must
   read it, as a Kubernetes secret mounted with `fsGroup: 65532` gives.
3. A join token, from the UI, `POST /api/v1/admin/join-tokens`, or
   `ferund join-token`, goes to the node: feosd's `--join-token-file`, with
   `--control-plane`, `--control-plane-name` (a name of
   `--node-server-names`) and `--trust-domain`.

A node's certificate lives 7 days and is renewed at half of that, so a
node switched off at any time still has at least 3.5 days of it: an
outage of hours, or a node switched off for a weekend, needs nothing. A
node switched off for longer than half of `--node-cert-ttl` may come
back with its certificate expired, which the nodes' port refuses in the
handshake. A node whose certificate expired, that lost its key, or that
was removed joins again with a token pinned to its name. `bundle.crt`
may hold several roots, for a rotation; a join token's pin is always the
root that anchors the issuer.

**Replacing the issuer.** On the offline machine, `ferund new-issuer
--root-dir ROOT --dir NEW --dns-domain example.com --trust-domain
run.example.com` (the domains of `init-ca`); `NEW` replaces every
instance's `--ca-dir`, and a rolling restart of the instances takes it.
Node and pod certificates of the old issuer stay valid until they are
renewed; the instances' certificates on the nodes' port come from the new
issuer from their start. An issuer that constrains URIs must be replaced
this way before nodes of ADR 0024's version roll: they refuse the nodes'
port's certificate under it, and nodes of before accept both.

**Replacing the root**, when its key is lost or it must go: every client
has to trust the new root before an instance serves under it. A join and
a renewal answer carry the whole of `bundle.crt`, and `feosd` and
`ferun-ingress` replace their stored bundle with it; a node reads its
bundle only when it starts.

1. `ferund init-ca` into new directories. The new root and issuer bear
   the same names as the old ones; every verifier tries each root of a
   name, so a bundle may hold both.
2. `bundle.crt` = the old root and the new one, the issuer still the
   old; restart the instances. Nothing else changes yet.
3. The clients take both roots: at their next renewal, with no break,
   or now. A node now: write the bundle of step 2 into its
   `bundle.pem` (write a file beside it and rename it over) and restart
   it gracefully, one node at a time. A node renews as soon as it
   starts when `renew_after` in its `node.json` lies in the past, and
   the control plane renews a node at any time, so the same restart
   with an earlier `renew_after` renews it on demand. An ingress instance now: a token
   pinned to its name in its join file, a graceful restart, then
   `DELETE /api/v1/admin/ingresses/{name}`; it joins again and gets the
   bundle.
4. The new issuer with the bundle of step 2; delete one instance's pod
   and check that the nodes connect to its replacement, then restart
   the rest. Join tokens now pin the new root; spend or revoke any
   token issued before.
5. Once every client presents a certificate of the new issuer (their
   renewals, or on demand as in step 3 and a join again of each ingress
   instance; the old ones are revoked when a newer one is first shown),
   `bundle.crt` = the new root alone, and restart the instances. The
   clients drop the old root at their next renewal; renewing them on
   demand once more finishes the rotation at once.

Until step 5, rolling the instances back to the old issuer is safe only
while every node still runs a version from before ADR 0024; roll such
nodes back first.

### Moving from the sandbox system

- The front doors stay on port 8100, with the same paths and texts;
  FeCode's backend and its MCP client work unchanged.
- Project and sandbox tokens are stored as hashes: a token is shown once,
  when it is made, and projects' tokens are listed by hash.
- The bindings are off by default.
- The SQLite registry is not imported: sandboxes are created again.

## The package

On Debian 13, `ferund` comes as a `.deb`, built by `make ferund-package`
into `target/packages/ferund/`, apart from the node's packages of `make
packages` ([node.md](node.md#packages)), so that a node image never holds
it, and published with them to https://apt.fecode.dev by `make
publish-apt`, which refuses to build while the sources (`crates`,
`proto`, `hack`, `go`, `web`, the Cargo files) have uncommitted changes
or untracked files: a build takes untracked files too (every `.go` file
of a package, every migration), and the version names `HEAD`. `make
test-ferund-package` installs it in a container and checks what it
leaves:

| Path | What it is |
|---|---|
| `/usr/bin/ferund` | static, with the UI embedded |
| `/usr/lib/systemd/system/ferund.service` | the unit |
| `/usr/lib/sysusers.d/ferund.conf` | the user `ferun` |
| `/etc/ferun/ferund.env` | the configuration, `FERUN_*` variables; mode 0640, group `ferun` |
| `/etc/ferun/ca/` | the issuer's directory, mode 0750, group `ferun`; empty |

`ferund.service` runs `ferund serve` as `ferun`, with
`EnvironmentFile=/etc/ferun/ferund.env` and `TimeoutStopSec=720`, the
default `--shutdown-grace` plus 60 s; a longer grace needs a drop-in with
a longer timeout. It starts ferund again 5 s after it exits, without a
start limit (`StartLimitIntervalSec=0`): an instance that cannot reach
its database at its start exits, and keeps being started until the
database is back. The unit has a read-only view of the system: ferund
writes nothing locally. Installing the package creates the user and
neither enables nor starts the unit: an instance needs its database and
the issuer first (`FERUN_DATABASE_URL`, the files from `init-ca` in
`/etc/ferun/ca`, `issuer.key` readable by the group `ferun`), then
`systemctl enable --now ferund`. The group `ferun` on `/etc/ferun/ca` and
`ferund.env` is a `dpkg-statoverride`, which the first install sets once
the user exists, so that dpkg keeps it on a reinstall's directory and on
a new `ferund.env` an upgrade brings. An upgrade restarts a running unit;
removing the package stops it; purging it disables it and drops the
statoverrides, and `/etc/ferun/ca` stays when it holds the issuer.

## Choices ADR 0015 leaves open

- **ALPN names.** `feos-node/1` for the node connection, `h2` for the
  uplink and the join; `ferun-ingress/1` for the ingress's connections
  (ADR 0021).
- **MCP** runs stateless, with signed, self-describing session IDs used
  only for cancellation across instances.
- **Watches** have one owner instance each, which a stream opened
  elsewhere takes over in a new epoch.
- **The at-rest key** of the bindings is a third secret beside the issuer
  and the database's credential.
- **One issuer** signs nodes, pods and the instances' certificates on the
  nodes' port, keeping one CA key per instance; the control plane's
  identity is separated by issuance and by the node's check of its URI
  ([The CA](#the-ca)).
- **Join tokens carry a pin** of the root, so that a fresh node
  authenticates the control plane before it sends its secret.
- **Certificate lineage** supersedes a node's older certificates after a
  grace and treats an older one presented later as a forked identity.

## Follow-ups for feosd

What ferund does against today's feosd is described above; these are the
changes to feosd it relies on or improves with:

1. **The node side of ADR 0015** is built (`crates/fleet-client`,
   [node.md](node.md#the-control-plane)), except the event buffer on disk:
   today it is in memory, and a restart of feosd loses what was not
   acknowledged.
2. **Mutating pod calls in a task of their own**, which the request awaits,
   so that a cancelled call or a dropped connection never cuts them: the
   prerequisite of ADR 0015's "retry on `UNAVAILABLE`". Built for
   `HibernatePod` ([ADR 0008](../adr/0008-suspend-and-restore.md)),
   together with `PodInfo.hibernation` and the abandon by `ResumePod` that
   the preempt relies on; a feosd without it reports no hibernation, and
   Ensure waits for its hibernates as before. The other calls still run in
   their request: ferund never cancels them and repairs stuck pods.
3. **Port forwarding for pods** is built: feosd forwards
   `feos.portforward.v1.PortForwardService` to a pod's guest. The codes
   stay as they are, both "nothing listens" and "the guest is unreachable"
   `UNAVAILABLE`; the texts tell them apart, and `forward.rs` documents
   them as the contract ([Ports](#ports)). Against a feosd from before,
   which answers `UNIMPLEMENTED`, ports answer 502.
4. **Idempotent `SuspendPod` and `ResumePod`**; ferund resolves their
   `FAILED_PRECONDITION` by reading the pod meanwhile.
5. **Bindings for a running pod**: an RPC that sets a running pod's sealed
   bindings, and `feos-authn` itself; then `--bindings` can default to on.
6. **The pod's ID and HPKE key in its signing request**, checked by ferund
   against the request, and by `feos-authn` against its own pod; today a
   signing request's names are ignored.
7. **An exec's timeout and output limit** in `ExecRequest`.
8. **The node's key across a reboot under `feos-host-init`**, whose
   `/var/lib/feos` is a tmpfs; until then such a node needs a pinned
   re-join after every boot.
9. **fleet.proto's comment of `IssuePodCredentials`** gains "A request
   repeated with the same key, whose answer was lost, is answered again.
   Too many requests for one pod fail with RESOURCE_EXHAUSTED.", and
   `feos-authn` retries `RESOURCE_EXHAUSTED` with backoff.
10. **A sealed pod record.** An environment's pod gets its env with the
    secrets resolved, which feosd keeps in the pod's record and answers
    in `GetPod` and `ListPods`, on the node's disk and in hibernation
    checkpoints in the clear ([Secrets](#secrets)).
11. **Restarts and probes in the guest** ([ADR 0004](../adr/0004-pods.md)):
    until then ferund restarts an environment's exited container by
    restarting its pod, and runs the readiness checks over the node
    connection ([Probes, exits and restarts](#probes-exits-and-restarts)).
    The guest reports a container's exit code and serves its log
    ([guest.md](guest.md#containers)).
12. **HTTP bindings** ([ADR 0028](../adr/0028-http-bindings.md)), what
    `ferund` relies on:
    - `SetPodHttpBindings` sets the record's `PodSpec.http_bindings`
      whole, running or not (an empty part is none), without waiting
      behind a bring-up; `GetPod` answers the part in the spec;
    - a `CreatePod` delivered again compares the spec without
      `http_bindings` and takes the create's part when it differs: the
      part changes by `SetPodHttpBindings`, and a create's retry carries
      the newer one;
    - a restore keeps the checkpoint's part until `ferund` sends its own
      after `RestorePod`;
    - when the part's `version` moves, the pod's `feos-authn` fetches its
      bindings again (`IssuePodCredentials`), whose version is the same;
    - each request's `http` record of `feos-authn` is published as the
      pod's audit record, kind `http_request` (or `http`), `detail_json`
      the record, and shipped to the sink as the pod's egress stream and,
      with its `http_end`, a client span
      ([sink.md](sink.md#a-pods-egress-records-adr-0028),
      [traces.md](traces.md#a-pods-egress)); `ferund`'s incidents read
      the audit records.

## Development

[development.md](../development.md#ferun) has the commands. The tests use
the standard library's `testing`; those that need PostgreSQL make a
database of their own per test in the server `FERUN_TEST_DATABASE_URL`
names, and skip without it. `make go-test` runs them against a throwaway
PostgreSQL 17 in docker. `internal/e2e` runs several instances in one
process against one database, with test nodes, and `ferun-ingress` in
the same process for the ingress's tests ([ingress.md](ingress.md#tests)).
