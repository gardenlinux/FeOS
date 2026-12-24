// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package api is ferund's front door over HTTP: the REST API, human sign-in
// (OIDC), the mounts of the other doors (MCP, the ports, the watches, the
// bindings) and the management UI. It owns the route table and the auth
// class of every route, stated at the route and nowhere else:
//
//	admin     /api/v1/admin/…            an operator's UI session, or Basic (--admin-users)
//	person    /api/v1/projects, /api/v1/invitations/{token}[/accept]
//	                                     a signed-in person's session, no project (ADR 0031)
//	project    /api/v1/sandboxes[/{id}]   a project's token, or a person's session that
//	                                     names its project (FeRun-Project), with
//	                                     the role and scope each route states
//	                                     (ADR 0031, 0035): create, list, delete,
//	          /api/v1/tools              pause, resume, groups, tokens, access; the
//	          /api/v1/environments[/…]   environments (ADR 0018) but their door;
//	          /api/v1/domains[/…]        the domains (ADR 0021)
//	          /api/v1/providers[/…]      the project's access providers (ADR 0054)
//	          /api/v1/jobs[/…]           the projects' jobs (ADR 0018)
//	          /api/v1/project             the token's project (the sink asks, ADR 0026)
//	          /api/v1/project/…           leaving it, its members and their grants,
//	                                     invitations, tokens (ADR 0031)
//	sandbox   /api/v1/sandboxes/{id}/…   the sandbox's own token: everything that
//	                                     acts inside the sandbox
//	mcp       /mcp                       the MCP door's own class (internal/mcpsrv)
//	forward   /fwd/…, …/ports/…          the port door's own class (internal/ports)
//	service   /api/v1/service-certificates
//	                                     a service token (ADR 0026): the sink's
//	                                     certificates
//	provider  /api/v1/challenges/…,      a provider of visitors (ADR 0054):
//	          /api/v1/visits/{visit}     ferun-auth's service token, or a project's
//	                                     principal as in the project class; the
//	                                     visits service decides which
//	                                     environments it answers for
//	auth      /api/v1/visits/end,        ferun-auth's service token only (ADR
//	          /api/v1/oidc-providers/…   0054)
//	route     /api/v1/environments/{env}/http/…
//	                                     the route door's own class: a route token
//	                                     of the environment (internal/env)
//	public    /healthz, /readyz, /auth/…, the UI, /api/v1/visit-keys
//	                                     (the key of ferund's questions to a
//	                                     provider, ADR 0054)
//
// The two token classes stay apart: a project's token is not accepted on a
// sandbox route, not even for a sandbox the project owns (the forward class
// answers it 401 "forwarding needs a sandbox token"), and a sandbox's
// token is unknown on a project route. Whoever names something they may not
// see gets the answer of an absent thing (404); a principal that sees it
// but lacks the role gets 403 role_required. Every
// unknown route under /api/ is a 404 {"error": "no such route: METHOD
// PATH"}, never a 405: clients match that text.
//
// The bodies, statuses and texts are those of the sandbox system's API,
// which FeCode's backend and the UI were built against: camelCase fields,
// int64 values as JSON strings, errors as {"error", "code"?}, any error
// that is not an *apierr.Error a 500 with its text.
package api

import (
	"context"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/gardenlinux/feos/go/internal/apierr"
	"github.com/gardenlinux/feos/go/internal/auth"
	"github.com/gardenlinux/feos/go/internal/bindings"
	"github.com/gardenlinux/feos/go/internal/config"
	"github.com/gardenlinux/feos/go/internal/db"
	envs "github.com/gardenlinux/feos/go/internal/env"
	"github.com/gardenlinux/feos/go/internal/env/spec"
	ingresssvc "github.com/gardenlinux/feos/go/internal/ingress/service"
	"github.com/gardenlinux/feos/go/internal/leader"
	"github.com/gardenlinux/feos/go/internal/model"
	"github.com/gardenlinux/feos/go/internal/nodelink"
	"github.com/gardenlinux/feos/go/internal/oidc"
	"github.com/gardenlinux/feos/go/internal/pki"
	"github.com/gardenlinux/feos/go/internal/podid"
	"github.com/gardenlinux/feos/go/internal/store"
	"github.com/gardenlinux/feos/go/internal/tools"
	"github.com/gardenlinux/feos/go/internal/visits"
)

// Engine is what the API needs of the sandbox engine (*sandbox.Engine).
type Engine interface {
	Ensure(ctx context.Context, id podid.ID) (model.Lease, error)
	Pause(ctx context.Context, id podid.ID) error
	Resume(ctx context.Context, id podid.ID) error
	Delete(ctx context.Context, owner string, id podid.ID) (store.Sandbox, bool, error)
	DeleteProject(ctx context.Context, project string) (bool, error)
	Touch(id podid.ID)
}

// Watches are the watch handlers (*watch.Service), sandbox class.
type Watches interface {
	Create(http.ResponseWriter, *http.Request)
	Update(http.ResponseWriter, *http.Request)
	Events(http.ResponseWriter, *http.Request)
	Delete(http.ResponseWriter, *http.Request)
}

// Bindings are the Kubernetes, SSH and HTTP binding handlers
// (*bindings.Service). Off (Enabled false), their routes are not
// registered, and the access route answers the empty object.
type Bindings interface {
	Enabled() bool
	PutKube(http.ResponseWriter, *http.Request)
	GetKube(http.ResponseWriter, *http.Request)
	DeleteKube(http.ResponseWriter, *http.Request)
	PutSSH(http.ResponseWriter, *http.Request)
	GetSSH(http.ResponseWriter, *http.Request)
	DeleteSSH(http.ResponseWriter, *http.Request)
	CheckSSH(http.ResponseWriter, *http.Request)
	KubePreflight(http.ResponseWriter, *http.Request)
	SSHPreflight(http.ResponseWriter, *http.Request)
	PutHTTP(http.ResponseWriter, *http.Request)
	GetHTTP(http.ResponseWriter, *http.Request)
	DeleteHTTP(http.ResponseWriter, *http.Request)
	HTTPPreflight(http.ResponseWriter, *http.Request)
	Access(http.ResponseWriter, *http.Request)
	// The environments' credentials (ADR 0033), in the environment api
	// resolved from the path.
	ListCredentials(http.ResponseWriter, *http.Request, bindings.Env)
	GetCredential(http.ResponseWriter, *http.Request, bindings.Env)
	PutCredential(http.ResponseWriter, *http.Request, bindings.Env)
	DeleteCredential(http.ResponseWriter, *http.Request, bindings.Env)
	CheckCredential(http.ResponseWriter, *http.Request, bindings.Env)
	SandboxCredentialNames(ctx context.Context, id podid.ID) ([]string, error)
	CheckSandboxCredentials(ctx context.Context, env uuid.UUID, names []string) error
	SetSandboxCredentials(ctx context.Context, project string, env uuid.UUID, id podid.ID, names []string) error
	// The HTTP secrets (ADR 0055): an environment's check of one, and
	// those a sandbox names, with the secrets' codes.
	CheckSecret(http.ResponseWriter, *http.Request, bindings.Env)
	CheckSandboxSecrets(ctx context.Context, env uuid.UUID, names []string) error
	SetSandboxSecrets(ctx context.Context, project string, env uuid.UUID, id podid.ID, names []string) error
}

// Environments is the environments service (*env.Service, ADR 0018):
// one method per environment route, project class, and the route door, a
// class of its own. nil: no environment route is registered.
type Environments interface {
	CreateEnv(ctx context.Context, project string, req envs.CreateEnvRequest) (envs.EnvStatus, bool, error)
	ListEnvs(ctx context.Context, project string, labels map[string]string) (envs.EnvList, error)
	GetEnv(ctx context.Context, project, envRef string) (envs.EnvStatus, error)
	RenameEnv(ctx context.Context, project, envRef string, req envs.RenameEnvRequest) (envs.EnvStatus, error)
	DeleteEnv(ctx context.Context, project, envRef string) error
	PlanSpec(ctx context.Context, project string, req envs.PlanSpecRequest, format spec.Format) (envs.PlanSpecAnswer, error)
	Addons(ctx context.Context, project string) (envs.AddonCatalog, error)
	Plan(ctx context.Context, project, envRef string, req envs.PlanRequest, format spec.Format) (envs.PlanAnswer, error)
	Apply(ctx context.Context, project, envRef string, req envs.ApplyRequest, format spec.Format) (envs.ApplyAnswer, error)
	Deployments(ctx context.Context, project, envRef string, limit int) (envs.DeploymentList, error)
	Deployment(ctx context.Context, project, envRef string, number int) (envs.DeploymentDetail, error)
	Revert(ctx context.Context, project, envRef string, number int, req envs.RevertRequest) (envs.ApplyAnswer, error)
	PutObject(ctx context.Context, project, envRef, kind, name string, req envs.PutObjectRequest) (envs.ObjectAnswer, error)
	DeleteObject(ctx context.Context, project, envRef, kind, name string, req envs.DeleteObjectRequest) (envs.ObjectAnswer, error)
	Clone(ctx context.Context, project, envRef string, req envs.CloneRequest, format spec.Format) (envs.EnvStatus, error)
	Tags(ctx context.Context, project, envRef string) (envs.TagList, error)
	Tag(ctx context.Context, project, envRef, tag string) (envs.Tag, error)
	PutTag(ctx context.Context, project, envRef, tag string, req envs.PutTagRequest) (envs.Tag, error)
	DeleteTag(ctx context.Context, project, envRef, tag string) error
	Secrets(ctx context.Context, project, envRef string) (envs.SecretList, error)
	Secret(ctx context.Context, project, envRef, name string) (envs.SecretInfo, error)
	PutSecret(ctx context.Context, project, envRef, name string, req envs.PutSecretRequest) (envs.SecretVersion, error)
	DeleteSecret(ctx context.Context, project, envRef, name string) error
	Incidents(ctx context.Context, project, envRef string, openOnly bool) (envs.IncidentList, error)
	Incident(ctx context.Context, project, envRef string, id int64) (envs.Incident, error)
	AccessLogs(ctx context.Context, project, envRef string, q envs.AccessLogQuery) (envs.AccessLogList, error)
	Traffic(ctx context.Context, project, envRef, window string) (envs.Traffic, error)
	BindingUsage(ctx context.Context, project, envRef, window string) (envs.BindingUsage, error)
	Identities(ctx context.Context, project, envRef string) (envs.Identities, error)
	Logs(ctx context.Context, project, envRef, kind, name string, lines, replica int) (envs.LogsAnswer, error)
	RestartService(ctx context.Context, project, envRef, name string) error
	RunJob(ctx context.Context, project, envRef, name string) error
	CheckBinding(ctx context.Context, project, envRef, name string, req envs.BindingCheckRequest) (
		*bindings.HTTPPreflightResult, error)
	CreateRouteToken(ctx context.Context, project, envRef string) (envs.RouteToken, error)
	RevokeRouteTokens(ctx context.Context, project, envRef string) error
	SetPublic(ctx context.Context, project, envRef string, req envs.PublicRequest) (envs.PublicAnswer, error)
	ServeRoute(w http.ResponseWriter, r *http.Request)
}

// Visitors is the visits service (*visits.Service, ADR 0054): a project's
// access providers, the challenges providers answer, the visits they
// read, and ferun-auth's routes. Its answers are written as they come;
// every refusal is an *apierr.Error of its own. nil (ferund without
// --secret-key-file): none of its routes is registered.
type Visitors interface {
	Kinds() []string
	ListProviders(ctx context.Context, project string) (visits.ProviderList, error)
	GetProvider(ctx context.Context, project, name string) (visits.Provider, error)
	PutProvider(ctx context.Context, project, name string, in visits.ProviderIn, madeBy string) (visits.Provider, bool, error)
	DeleteProvider(ctx context.Context, project, name string) error
	OpenChallenge(ctx context.Context, c visits.Caller, sealed string) (visits.Challenge, error)
	AcceptChallenge(ctx context.Context, c visits.Caller, in visits.Accept) (visits.Answer, error)
	RejectChallenge(ctx context.Context, c visits.Caller, sealed string) (visits.Answer, error)
	GetVisit(ctx context.Context, c visits.Caller, id string) (visits.Visit, error)
	EndBySession(ctx context.Context, in visits.EndSession) (int, error)
	OIDCProvider(ctx context.Context, project, name string) (visits.OIDCProvider, error)
	JWKS(ctx context.Context) ([]byte, error)
}

// Ingress is the ingress's identity service (*ingress/service.Service,
// ADR 0021) as the admin API uses it: join tokens of kind ingress, the
// ingress instances, their removal. nil: those answer 503.
type Ingress interface {
	IssueJoinToken(ctx context.Context, createdBy, name string, ttl time.Duration) (uuid.UUID, string, time.Time, error)
	ListIngresses(ctx context.Context) ([]ingresssvc.IngressInfo, error)
	RemoveIngress(ctx context.Context, name string) (bool, error)
}

// Config is the API's part of the instance's configuration.
type Config struct {
	// Mailer sends the invitations to an address (ADR 0067); nil: ferund
	// sends no mail.
	Mailer Mailer
	// Signup is the provider's door for an invited address without an
	// account (ADR 0067); nil: none.
	Signup *Signup
	// AdminUsers are the Basic credentials of the admin class (user →
	// password); none: Basic is off.
	AdminUsers map[string]string
	// DenyPrefixes are the prefixes no pod of the cluster reaches
	// (--deny-prefix): no sandbox's egress block may lie inside one.
	DenyPrefixes []netip.Prefix

	InstanceID string
	// PreparationWaitMs is what GET /api/v1/tools advertises: the longest
	// a tool call waits for its sandbox before the tool starts.
	PreparationWaitMs int64
	// PublicURL is the front door's external URL (no trailing slash): the
	// sign-in's redirect URI is PublicURL/auth/callback, its cookies are
	// Secure when it is https, and the Origin of a request authenticated
	// by a session must be its origin.
	PublicURL string
	// OIDC configures human sign-in; nil: none. Its issuer is also the one
	// whose access tokens an integration signs in with (ADR 0056).
	OIDC *OIDCConfig
	// APIAudience is the audience an integration's access token holds
	// (--api-audience), compared exactly; "": PublicURL.
	APIAudience string
	// SessionTTL is the absolute lifetime of a UI session.
	SessionTTL time.Duration

	DefaultImage                   string
	DefaultVCPUs, DefaultMemoryMiB int
	// SandboxExpiresAfterIdle is the idle time of a sandbox whose create
	// names none (--sandbox-expires-after-idle, ADR 0065).
	SandboxExpiresAfterIdle string
	// DiskBudget is placement's disk budget (--disk-budget), which a
	// node's capacity for disks of their own size leaves free.
	DiskBudget int64
	// JoinTokenTTL is a join token's lifetime when the request names none.
	JoinTokenTTL time.Duration

	// ProjectCreation says whether the account default is open
	// (--project-creation, ADR 0059): ProjectCreationPeople (also ""), to
	// every signed-in person, or ProjectCreationOperators, to its people
	// and the operators.
	ProjectCreation string
	// ProjectsPerPerson bounds the projects one person makes there that are
	// not being deleted (--projects-per-person); 0: no bound. Operators are
	// not bound.
	ProjectsPerPerson int
	// ReservedProjectNames are names no project made there may have, beside
	// operator, admin, api and www: the zone owners' and the platform's
	// host labels.
	ReservedProjectNames []string
	// ProjectDefaults are the limits of the projects people make
	// (--project-default-*, ADR 0031); nil: none.
	ProjectDefaults store.ProjectLimits

	// The fleet's timings, which the nodes view shows (its "defaults"):
	// the interval nodes report telemetry at (zero:
	// config.TelemetryInterval), how long a node may stay silent before it
	// is down (--node-ttl), how long it is down before its sandboxes count
	// as lost (--lost-grace), and how long a drain waits for running execs
	// (--drain-timeout).
	TelemetryInterval, NodeTTL, LostGrace, DrainTimeout time.Duration

	// Zones are the platform's zones of default hosts (ADR 0021, ADR
	// 0031), which an operator moves projects between.
	Zones model.Zones

	Log *slog.Logger
}

// OIDCConfig is the OIDC client of human sign-in.
type OIDCConfig = oidc.Config

// Deps are the parts of the instance the API serves.
type Deps struct {
	DB      *db.DB
	Store   *store.Store
	Engine  Engine
	Elector *leader.Elector
	Conns   nodelink.Conns
	Fleet   interface {
		IssueJoinToken(ctx context.Context, createdBy, node string, ttl time.Duration) (uuid.UUID, string, time.Time, error)
	}
	Tools *tools.REST
	Specs func() []tools.Spec
	// MCP, Ports and Watches answer 503 "not available on this instance"
	// when nil; Bindings nil is off.
	MCP      http.Handler
	Ports    http.Handler
	Watches  Watches
	Bindings Bindings
	// Environments serves the environment routes; nil: none are
	// registered.
	Environments Environments
	// Ingress issues join tokens of kind ingress and serves the ingress
	// instances' admin routes; nil: they answer 503.
	Ingress Ingress
	// Domains serves the domain routes; nil: none are registered.
	Domains Domains
	// ProjectJobs serves the projects' jobs' routes; nil: none are registered.
	ProjectJobs ProjectJobs
	// Visitors serves the routes of access providers, challenges and
	// visits (ADR 0054); nil: none are registered.
	Visitors Visitors
	// UI is the built management UI; nil: none.
	UI fs.FS
	// Ready is /readyz (§11): server's check of the database, stopping,
	// and the nodes the instance should be connected to (nodes,
	// node_telemetry, Conns, start time). nil: always ready.
	Ready func(ctx context.Context) error
	// Sealer seals a sandbox's image credentials (ADR 0025); nil: a
	// create or a PUT with credentials answers 503.
	Sealer Sealer
	// Issuer issues the service certificates (ADR 0026); nil: they
	// answer 503.
	Issuer *pki.Issuer
}

// Sealer seals what the engine opens (internal/seal).
type Sealer interface {
	Seal(plaintext, aad []byte) ([]byte, error)
}

// The fixed limits of the API.
const (
	// maxBody bounds a request body the API reads itself.
	maxBody = 32 << 20
	// defaultJoinTokenTTL is a join token's lifetime when neither the
	// request nor the Config names one.
	defaultJoinTokenTTL = time.Hour
	// authCleanupInterval is how often the leader deletes stale sign-ins
	// and expired sessions.
	authCleanupInterval = 10 * time.Minute
)

// server is the API of one instance.
type server struct {
	cfg  Config
	deps Deps
	st   *store.Store
	log  *slog.Logger
	// oidc is the sign-in provider; nil without OIDC.
	oidc *oidc.Provider
	// secure marks cookies Secure: the public URL is https.
	secure bool
	// origin is the public URL's origin, which a session's requests must
	// come from.
	origin  string
	touches *throttle
	// outside lets the warning of ferun-auth's token arriving through the
	// Gateway through once a minute per token.
	outside *throttle
	mux     *http.ServeMux
}

// New returns the API's handler: every route of the instance.
func New(cfg Config, deps Deps) http.Handler {
	return newServer(cfg, deps).mux
}

// newServer builds the API and registers its routes.
func newServer(cfg Config, deps Deps) *server {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.JoinTokenTTL <= 0 {
		cfg.JoinTokenTTL = defaultJoinTokenTTL
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 12 * time.Hour
	}
	if cfg.TelemetryInterval <= 0 {
		cfg.TelemetryInterval = config.TelemetryInterval
	}
	cfg.PublicURL = strings.TrimSuffix(cfg.PublicURL, "/")
	if cfg.APIAudience == "" {
		cfg.APIAudience = cfg.PublicURL
	}
	st := deps.Store
	if st == nil && deps.DB != nil {
		st = store.New(deps.DB)
	}
	s := &server{
		cfg: cfg, deps: deps, st: st,
		log:     cfg.Log.With("component", "api"),
		touches: newThrottle(time.Minute),
		outside: newThrottle(time.Minute),
		mux:     http.NewServeMux(),
	}
	if u, err := url.Parse(cfg.PublicURL); err == nil && u.Host != "" {
		s.secure = u.Scheme == "https"
		s.origin = strings.ToLower(u.Scheme + "://" + u.Host)
	}
	if cfg.OIDC != nil {
		s.oidc = oidc.New(*cfg.OIDC)
	}
	for _, rt := range s.routes() {
		s.mux.Handle(rt.pattern, rt.handler)
	}
	return s
}

// Loops returns the API's leader loop: every 10 minutes, the sign-ins
// begun more than 10 minutes ago and the expired UI sessions are deleted.
func Loops(deps Deps) []leader.Loop {
	st := deps.Store
	if st == nil {
		st = store.New(deps.DB)
	}
	return []leader.Loop{{
		Name:     "api-auth-cleanup",
		Interval: authCleanupInterval,
		Run: func(ctx context.Context) error {
			if _, err := st.DeleteStaleAuthLogins(ctx); err != nil {
				return err
			}
			_, err := st.DeleteExpiredUISessions(ctx)
			return err
		},
	}}
}

// class is the auth class of a route.
type class string

const (
	classPublic class = "public"
	classAdmin  class = "admin"
	// classPerson is a signed-in person's session without a project (ADR
	// 0031): making a project, taking an invitation.
	classPerson  class = "person"
	classProject class = "project"
	classSandbox class = "sandbox"
	classMCP     class = "mcp"
	classForward class = "forward"
	// classRoute is the route door's (ANY /api/v1/environments/{env}/http/
	// {path...}): a route token of the environment, plain-text answers, a
	// project's token refused; the environments service checks it.
	classRoute class = "route"
	// classService is a platform service's (ADR 0026): a service token
	// (service_tokens), POST /api/v1/service-certificates.
	classService class = "service"
	// classProvider is a provider's of visitors (ADR 0054): ferun-auth's
	// service token (kind auth), or a project's principal as classProject
	// takes it, with no need at the route: the visits service decides
	// what each may answer, and answers everything else 404.
	classProvider class = "provider"
	// classAuth is ferun-auth's own (ADR 0054): its service token only.
	classAuth class = "auth"
)

// route is one line of the route table. need is a project-class route's
// role and scope (ADR 0031); nil for the other classes.
type route struct {
	pattern string
	class   class
	need    *need
	handler http.Handler
}

// The roles, short, for the route table.
const (
	read  = auth.RoleRead
	write = auth.RoleWrite
	admin = auth.RoleAdmin
)

// routes is the route table. Every line names its auth class, so that
// the credential a route takes is read from the line that registers it.
func (s *server) routes() []route {
	var rs []route
	add := func(c class, pattern string, h http.Handler) {
		rs = append(rs, route{pattern: pattern, class: c, handler: h})
	}
	operator := func(pattern string, h apiHandler) { add(classAdmin, pattern, s.admin(h)) }
	project := func(n need, pattern string, h apiHandler) {
		rs = append(rs, route{pattern: pattern, class: classProject, need: &n, handler: s.project(n, h)})
	}
	sandbox := func(pattern string, h apiHandler) { add(classSandbox, pattern, s.sandbox(h)) }
	sandboxHTTP := func(pattern string, h func(http.ResponseWriter, *http.Request)) {
		add(classSandbox, pattern, s.sandbox(serve(h)))
	}
	public := func(pattern string, h http.Handler) { add(classPublic, pattern, h) }
	person := func(pattern string, h apiHandler) { add(classPerson, pattern, s.person(h)) }
	personVia := func(scope, pattern string, h apiHandler) { add(classPerson, pattern, s.personVia(scope, h)) }
	service := func(pattern string, h apiHandler) { add(classService, pattern, s.service(h)) }

	// Operators: projects, the node fleet, join tokens, the ingress's
	// instances, the instances and the activity log of every node and
	// sandbox, whole and a deleted one's too. Nobody's project: a node's
	// activity and a placement's verdicts tell of the whole fleet, and a
	// drain takes capacity from everyone. A project reads its own
	// sandboxes' activity on its route, without the fleet's part.
	operator("GET /api/v1/admin/projects", s.listProjects)
	operator("POST /api/v1/admin/projects", s.createProject)
	operator("DELETE /api/v1/admin/projects/{project}", s.deleteProject)
	operator("GET /api/v1/admin/projects/{project}/tokens", s.listProjectTokens)
	operator("POST /api/v1/admin/projects/{project}/tokens", s.createProjectToken)
	operator("DELETE /api/v1/admin/projects/{project}/tokens/{hash}", s.revokeProjectToken)
	operator("PUT /api/v1/admin/projects/{project}/zone", s.setProjectZone)
	operator("GET /api/v1/admin/nodes", s.listNodes)
	operator("PATCH /api/v1/admin/nodes/{node}", s.patchNode)
	operator("DELETE /api/v1/admin/nodes/{node}", s.removeNode)
	operator("POST /api/v1/admin/nodes/{node}/drain", s.drainNode)
	operator("POST /api/v1/admin/nodes/{node}/undrain", s.undrainNode)
	operator("GET /api/v1/admin/nodes/{node}/certs", s.listNodeCerts)
	operator("GET /api/v1/admin/nodes/{node}/activity", s.nodeActivity)
	operator("GET /api/v1/admin/sandboxes/{id}/activity", s.sandboxActivity)
	operator("POST /api/v1/admin/join-tokens", s.createJoinToken)
	operator("GET /api/v1/admin/join-tokens", s.listJoinTokens)
	operator("DELETE /api/v1/admin/join-tokens/{id}", s.revokeJoinToken)
	operator("GET /api/v1/admin/ingresses", s.listIngresses)
	operator("DELETE /api/v1/admin/ingresses/{name}", s.removeIngress)
	operator("GET /api/v1/admin/instances", s.listInstances)

	// Projects: the sandbox as a thing one owns, and the tokens that reach
	// into it. A foreign sandbox is indistinguishable from an absent one.
	// A sandbox is in an environment (ADR 0035): its routes need the role
	// on it, an environment's grant or the project's; the list shows what
	// the principal reads.
	project(onProject(read), "GET /api/v1/tools", s.listTools)
	project(byHandler(write), "POST /api/v1/sandboxes", s.createSandbox)
	project(member, "GET /api/v1/sandboxes", s.listSandboxes)
	project(onSandbox(read), "GET /api/v1/sandboxes/{id}", s.getSandbox)
	project(onSandbox(write), "DELETE /api/v1/sandboxes/{id}", s.deleteSandbox)
	project(onSandbox(write), "POST /api/v1/sandboxes/{id}/pause", s.pauseSandbox)
	project(onSandbox(write), "POST /api/v1/sandboxes/{id}/resume", s.resumeSandbox)
	project(onSandbox(write), "PUT /api/v1/sandboxes/{id}/reaches", s.putSandboxReaches)
	project(onSandbox(write), "PUT /api/v1/sandboxes/{id}/expiry", s.putSandboxExpiry)
	project(onSandbox(write), "PUT /api/v1/sandboxes/{id}/image-credentials", s.putImageCredentials)
	project(onSandbox(write), "DELETE /api/v1/sandboxes/{id}/image-credentials", s.deleteImageCredentials)
	project(onSandbox(read), "GET /api/v1/sandboxes/{id}/tokens", s.listSandboxTokens)
	project(onSandbox(write), "POST /api/v1/sandboxes/{id}/tokens", s.createSandboxToken)
	project(onSandbox(write), "DELETE /api/v1/sandboxes/{id}/tokens/{hash}", s.revokeSandboxToken)
	project(onSandbox(read), "GET /api/v1/sandboxes/{id}/access", s.access)
	project(onSandbox(read), "GET /api/v1/sandboxes/{id}/activity", s.projectSandboxActivity)

	// The sandbox's own token: the tool baseline over REST. Each route
	// makes the same tools.Runner call that MCP makes, with the call's id
	// from the Idempotency-Key header.
	t := s.deps.Tools
	sandboxHTTP("POST /api/v1/sandboxes/{id}/exec", toolRoute(t, (*tools.REST).Exec))
	sandboxHTTP("GET /api/v1/sandboxes/{id}/files/{path...}", toolRoute(t, (*tools.REST).ReadFile))
	sandboxHTTP("PUT /api/v1/sandboxes/{id}/files/{path...}", toolRoute(t, (*tools.REST).WriteFile))
	sandboxHTTP("PATCH /api/v1/sandboxes/{id}/files/{path...}", toolRoute(t, (*tools.REST).EditFile))
	sandboxHTTP("GET /api/v1/sandboxes/{id}/dirs/{path...}", toolRoute(t, (*tools.REST).Dirs))
	sandboxHTTP("GET /api/v1/sandboxes/{id}/search", toolRoute(t, (*tools.REST).Search))
	sandboxHTTP("POST /api/v1/sandboxes/{id}/fetch", toolRoute(t, (*tools.REST).Fetch))
	sandboxHTTP("GET /api/v1/sandboxes/{id}/processes", toolRoute(t, (*tools.REST).ListProcesses))
	sandboxHTTP("POST /api/v1/sandboxes/{id}/processes", toolRoute(t, (*tools.REST).StartProcess))
	sandboxHTTP("GET /api/v1/sandboxes/{id}/processes/{pid}/logs", toolRoute(t, (*tools.REST).ProcessLogs))
	sandboxHTTP("DELETE /api/v1/sandboxes/{id}/processes/{pid}", toolRoute(t, (*tools.REST).StopProcess))
	// The record of a call with an id, and its cancel (ADR 0023): neither
	// runs anything in the sandbox.
	sandboxHTTP("GET /api/v1/sandboxes/{id}/calls/{key}", toolRoute(t, (*tools.REST).Call))
	sandboxHTTP("DELETE /api/v1/sandboxes/{id}/calls/{key}", toolRoute(t, (*tools.REST).CancelCall))

	// Watches, same class; none of it wakes or holds the sandbox.
	w := s.deps.Watches
	sandbox("POST /api/v1/sandboxes/{id}/watches", watchRoute(w, Watches.Create))
	sandbox("PUT /api/v1/sandboxes/{id}/watches/{wid}", watchRoute(w, Watches.Update))
	sandbox("GET /api/v1/sandboxes/{id}/watches/{wid}/events", watchRoute(w, Watches.Events))
	sandbox("DELETE /api/v1/sandboxes/{id}/watches/{wid}", watchRoute(w, Watches.Delete))

	// The Kubernetes, SSH and HTTP bindings, only while they are on: off,
	// their routes fall to the /api/ catch-all, which a client reads as
	// "this platform has no such surface". The sets are the sandbox's, the
	// preflights the project's (they need no sandbox).
	if b := s.deps.Bindings; b != nil && b.Enabled() {
		sandboxHTTP("PUT /api/v1/sandboxes/{id}/kube", b.PutKube)
		sandboxHTTP("GET /api/v1/sandboxes/{id}/kube", b.GetKube)
		sandboxHTTP("DELETE /api/v1/sandboxes/{id}/kube", b.DeleteKube)
		sandboxHTTP("PUT /api/v1/sandboxes/{id}/ssh", b.PutSSH)
		sandboxHTTP("GET /api/v1/sandboxes/{id}/ssh", b.GetSSH)
		sandboxHTTP("DELETE /api/v1/sandboxes/{id}/ssh", b.DeleteSSH)
		sandboxHTTP("POST /api/v1/sandboxes/{id}/ssh/{name}/check", b.CheckSSH)
		project(onProject(write), "POST /api/v1/kube/preflight", serve(b.KubePreflight))
		project(onProject(write), "POST /api/v1/ssh/preflight", serve(b.SSHPreflight))
		// A sandbox's own HTTP set takes no write (ADR 0055): a sandbox
		// names HTTP secrets of its environment. A set stated before
		// serves until its sandbox ends; it reads and deletes as before.
		sandboxHTTP("PUT /api/v1/sandboxes/{id}/http", goneHTTPSet)
		sandboxHTTP("GET /api/v1/sandboxes/{id}/http", b.GetHTTP)
		sandboxHTTP("DELETE /api/v1/sandboxes/{id}/http", b.DeleteHTTP)
		project(onProject(write), "POST /api/v1/http/preflight", serve(b.HTTPPreflight))

		// The environments' credentials (ADR 0033), and the ones of its
		// environment a sandbox names.
		cred := func(n need, pattern string, h func(http.ResponseWriter, *http.Request, bindings.Env)) {
			project(n, pattern, s.inEnv(h))
		}
		cred(onEnv(read), "GET /api/v1/environments/{env}/credentials", b.ListCredentials)
		cred(onEnv(read), "GET /api/v1/environments/{env}/credentials/{name}", b.GetCredential)
		cred(onEnv(write), "PUT /api/v1/environments/{env}/credentials/{name}", b.PutCredential)
		cred(onEnv(write), "DELETE /api/v1/environments/{env}/credentials/{name}", b.DeleteCredential)
		cred(onEnv(write), "POST /api/v1/environments/{env}/credentials/{name}/check", b.CheckCredential)
		project(onSandbox(read), "GET /api/v1/sandboxes/{id}/credentials", s.getSandboxCredentials)
		project(onSandbox(write), "PUT /api/v1/sandboxes/{id}/credentials", s.putSandboxCredentials)
		// The HTTP secrets (ADR 0055), which the credentials' routes above
		// are aliases of for one release: an environment's check of one,
		// and those of its environment a sandbox names. The environment's
		// list, read, write and delete of its secrets of both kinds are
		// the environments' routes.
		cred(onEnv(write), "POST /api/v1/environments/{env}/secrets/{name}/check", b.CheckSecret)
		project(onSandbox(read), "GET /api/v1/sandboxes/{id}/secrets", s.getSandboxSecrets)
		project(onSandbox(write), "PUT /api/v1/sandboxes/{id}/secrets", s.putSandboxSecrets)
	}

	// The environments (ADR 0018): the project's, and their route door.
	s.envRoutes(project, add)

	// The domains (ADR 0021): the project's claims on names, and their
	// bindings to its environments.
	s.domainRoutes(project)

	// The projects' jobs (ADR 0018): a container run to its end, once.
	s.projectJobRoutes(project)

	// The sink (ADR 0026): a token's project, its instances' certificates
	// and their service tokens.
	s.sinkRoutes(operator, service, project)

	// Visitors (ADR 0054): the project's access providers, the challenges
	// and visits their providers answer and read, and ferun-auth's own
	// routes; only with the visits service (--secret-key-file).
	s.visitorRoutes(project, add, public)

	// People (ADR 0031): the projects they make, the members, their
	// grants, invitations and tokens; the operators' switch of a person.
	s.memberRoutes(operator, person, personVia, project)
	// Integrations (ADR 0056): their registration, and a project's grants
	// to them.
	s.integrationRoutes(operator, person, project)
	s.quotaRoutes(operator, project)
	// Accounts (ADR 0059): whom a project's use is charged to.
	s.accountRoutes(operator, person, project)

	// The doors with classes of their own: their answers are plain text
	// (forward) or the MCP door's, not this API's JSON.
	add(classMCP, "/mcp", orUnavailable(s.deps.MCP))
	ports := orUnavailable(s.deps.Ports)
	add(classForward, "/fwd/{id}/{port}/{rest...}", ports)
	add(classForward, "/fwd/{id}/{port}", ports)
	add(classForward, "/api/v1/sandboxes/{id}/ports/{port}/{rest...}", ports)
	add(classForward, "/api/v1/sandboxes/{id}/ports/{port}", ports)
	add(classForward, "/fwd/", http.HandlerFunc(badForwardPath))

	// Anything else under /api/ is a 404 in JSON, not the UI's index.html:
	// a client that mistypes a route must see it.
	public("/api/", s.wrap(noRoute))

	// Health, sign-in and the UI.
	public("GET /healthz", http.HandlerFunc(healthz))
	public("GET /readyz", http.HandlerFunc(s.readyz))
	s.signInRoutes(public)
	public("/auth/", s.wrap(noRoute))
	public("/", s.ui())
	return rs
}

// toolRoute adapts a tools.REST handler; without the tools the route
// answers 503.
func toolRoute(t *tools.REST, h func(*tools.REST, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	if t == nil {
		return func(w http.ResponseWriter, _ *http.Request) { writeError(w, errUnavailable()) }
	}
	return func(w http.ResponseWriter, r *http.Request) { h(t, w, r) }
}

// watchRoute adapts a watch handler; without the watch service (no
// streams on this instance) the route answers 503.
func watchRoute(ws Watches, h func(Watches, http.ResponseWriter, *http.Request)) apiHandler {
	return func(w http.ResponseWriter, r *http.Request) error {
		if ws == nil {
			return errUnavailable()
		}
		h(ws, w, r)
		return nil
	}
}

// orUnavailable is h, or a plain-text 503 "not available on this
// instance" when nil.
func orUnavailable(h http.Handler) http.Handler {
	if h != nil {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, unavailableText, http.StatusServiceUnavailable)
	})
}

// badForwardPath answers a path under /fwd/ that names no sandbox and
// port.
func badForwardPath(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "expected /fwd/<sandbox>/<port>/<path>", http.StatusNotFound)
}

// noRoute is the catch-all of /api/ and /auth/.
func noRoute(_ http.ResponseWriter, r *http.Request) error {
	return errNoRoute(r)
}

// CodeGone is the code of a 410 for a write a surface no longer takes.
const CodeGone = "gone"

// goneHTTPSet is PUT /api/v1/sandboxes/{id}/http since ADR 0055's
// release 2: 410 gone. The sandbox names HTTP secrets of its environment
// instead (PUT /api/v1/sandboxes/{id}/secrets).
func goneHTTPSet(w http.ResponseWriter, _ *http.Request) {
	apierr.Write(w, apierr.WithCode(http.StatusGone, CodeGone, "a sandbox's own HTTP set is gone (ADR 0055): name "+
		"HTTP secrets of its environment"))
}
