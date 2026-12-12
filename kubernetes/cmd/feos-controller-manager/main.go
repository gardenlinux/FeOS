// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Command feos-controller-manager is the integration's control plane
// (ADR 0070): the nodes' port that FeOS's nodes dial (ADR 0070), the
// controllers of the sandboxes, and the sandbox API (ADR 0070) with its
// entrance (ADR 0071).
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	fleetv1 "github.com/gardenlinux/feos/go/gen/feos/fleet/v1"
	"github.com/gardenlinux/feos/go/nodelink"
	"github.com/gardenlinux/feos/go/pki"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"github.com/gardenlinux/feos/kubernetes/internal/ca"
	"github.com/gardenlinux/feos/kubernetes/internal/fleet"
	"github.com/gardenlinux/feos/kubernetes/internal/nodes"
	"github.com/gardenlinux/feos/kubernetes/internal/peers"
	"github.com/gardenlinux/feos/kubernetes/internal/records"
	"github.com/gardenlinux/feos/kubernetes/internal/replicas"
	"github.com/gardenlinux/feos/kubernetes/internal/sandbox"
	"github.com/gardenlinux/feos/kubernetes/internal/sandboxapi"
	"github.com/gardenlinux/feos/kubernetes/internal/sink"
	"github.com/gardenlinux/feos/kubernetes/internal/sweep"
)

type options struct {
	namespace                               string
	trustDomain                             string
	nodeListen                              string
	nodePort                                int
	pool                                    string
	podName                                 string
	podIP                                   string
	metrics                                 string
	health                                  string
	sandboxAPIListen                        string
	podNetwork                              string
	sweep                                   string
	join                                    string
	pauseAfter, hibernateAfter, expireAfter time.Duration
	portDomain                              string
	portScheme                              string
	servedListen                            string
	externalURL                             string
	clusterDomain                           string
	peerRoots                               string
	entranceListen                          string
	entranceDomain                          string
	identityKeyType                         string
	sinkEndpoint                            string
	sinkServiceAccount                      string
	sandboxWorkers                          int
}

func main() {
	var o options
	flag.StringVar(&o.namespace, "namespace", envOr("POD_NAMESPACE", "feos-system"), "the installation's namespace")
	flag.StringVar(&o.trustDomain, "trust-domain", "sandboxes.feos.internal", "the SPIFFE trust domain of nodes and sandboxes")
	flag.StringVar(&o.nodeListen, "node-listen", ":7443", "the nodes' port")
	flag.StringVar(&o.pool, "pool-selector", "sandbox.feos.neonephos.org/pool", "the label selector of the Kubernetes nodes that run sandboxes")
	flag.StringVar(&o.podName, "pod-name", os.Getenv("POD_NAME"), "this replica's name")
	flag.StringVar(&o.podIP, "pod-ip", os.Getenv("POD_IP"), "this replica's address, where nodes reach it")
	flag.StringVar(&o.metrics, "metrics-listen", ":8080", "the metrics' port")
	flag.StringVar(&o.health, "health-listen", ":8081", "the probes' port")
	flag.StringVar(&o.sandboxAPIListen, "sandbox-api-listen", ":8443", "the sandbox API's port")
	flag.StringVar(&o.portDomain, "port-domain", "", "the domain under which sandboxes' ports are served, as <port>--<sandbox>--<namespace>.<domain>; empty: none")
	flag.StringVar(&o.portScheme, "port-scheme", "https", "the scheme of the URLs of the ports under --port-domain: https behind a Gateway that terminates TLS, or http where they are served inside the cluster as plain HTTP")
	flag.StringVar(&o.servedListen, "served-listen", ":8090", "the port of the served sandbox ports, plain HTTP behind the cluster's Gateway")
	flag.DurationVar(&o.pauseAfter, "default-pause-after", 15*time.Second, "a sandbox's pauseAfter when it states none; 0: none")
	flag.DurationVar(&o.hibernateAfter, "default-hibernate-after", 2*time.Minute, "a sandbox's hibernateAfter, the time without a call before it goes to the object store, when it states none; 0: none")
	flag.DurationVar(&o.expireAfter, "default-expire-after", 0, "a sandbox's expireAfter when it states none; 0: none")
	flag.StringVar(&o.join, "join", "token", "how nodes join: token (a join token per node in a Secret) or pod (their pod's service account token, ADR 0070)")
	flag.StringVar(&o.sweep, "sweep", sweep.DryRun, "the object store's sweep: off, dry-run or on")
	flag.StringVar(&o.podNetwork, "pod-network", "fd5a:f305:5b0e::/64", "the installation's ULA /64, a /96 of it per node")
	flag.StringVar(&o.externalURL, "external-url", "", "the sandbox API's address outside the cluster, if it has one")
	flag.StringVar(&o.clusterDomain, "cluster-domain", "", "the cluster's DNS domain, whose names sandboxes with restricted egress resolve too; empty: the one this pod's /etc/resolv.conf names")
	flag.StringVar(&o.peerRoots, "peer-roots", "", "where the cluster keeps the roots of a mesh's workloads, as <namespace>/<configmap>/<key>, a bundle of PEM certificates (ADR 0071); empty: none, and no entrance")
	flag.StringVar(&o.entranceListen, "entrance-listen", ":8444", "the entrance's port: mutual TLS for the ports that name their clients (ADR 0071)")
	flag.StringVar(&o.entranceDomain, "entrance-domain", "", "the domain under which the ports that name their clients are served at the entrance, as <port>--<sandbox>--<namespace>.<domain>; empty: no entrance")
	flag.StringVar(&o.identityKeyType, "identity-key-type", "ed25519", "the type of the identity key of the sandboxes made from now on: ed25519, or p256 for a mesh whose proxies take no Ed25519 key (ADR 0071); a sandbox keeps the type it was made with")
	flag.StringVar(&o.sinkEndpoint, "sink-endpoint", "", "the installation's sink, HOST:PORT, to which the nodes ship the sandboxes' output (ADR 0072); empty: none, nothing is shipped")
	flag.StringVar(&o.sinkServiceAccount, "sink-service-account", "", "the service account, <namespace>/<name>, whose pods the sandbox API issues the sink's certificate, spiffe://<trust domain>/sink/<name> (ADR 0072); empty: none")
	flag.IntVar(&o.sandboxWorkers, "sandbox-workers", 16, "how many sandboxes are reconciled at once; with more than one the calls that change a pod on its node run beside them, while placements stay one at a time; 1: one worker, which waits in each such call for the node's answer, as before")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(log)
	ctrl.SetLogger(logrFrom(log))
	if err := run(o, log); err != nil {
		log.Error("feos-controller-manager", "err", err)
		os.Exit(1)
	}
}

func run(o options, log *slog.Logger) error {
	_, port, err := net.SplitHostPort(o.nodeListen)
	if err != nil {
		return fmt.Errorf("--node-listen: %w", err)
	}
	o.nodePort, _ = strconv.Atoi(port)
	podNet, err := netip.ParsePrefix(o.podNetwork)
	if err != nil || podNet.Bits() != 64 || !podNet.Addr().Is6() {
		return fmt.Errorf("--pod-network: an IPv6 /64, not %q", o.podNetwork)
	}
	pool, err := labels.Parse(o.pool)
	if err != nil {
		return fmt.Errorf("--pool-selector: %w", err)
	}
	keyType, err := sandbox.ParseKeyType(o.identityKeyType)
	if err != nil {
		return fmt.Errorf("--identity-key-type: %w", err)
	}
	var roots *peers.Roots
	if o.peerRoots != "" {
		ref, err := peers.ParseRef(o.peerRoots)
		if err != nil {
			return fmt.Errorf("--peer-roots: %w", err)
		}
		roots = &peers.Roots{Ref: ref, Log: log.With("component", "peers")}
	}
	if o.sinkEndpoint != "" {
		if err := sink.CheckEndpoint(o.sinkEndpoint); err != nil {
			return fmt.Errorf("--sink-endpoint: %w", err)
		}
	}
	var sinkNS, sinkName string
	if o.sinkServiceAccount != "" {
		if sinkNS, sinkName, err = sink.ParseServiceAccount(o.sinkServiceAccount); err != nil {
			return fmt.Errorf("--sink-service-account: %w", err)
		}
	}
	if o.sandboxWorkers < 1 {
		return fmt.Errorf("--sandbox-workers: %d, want 1 or more", o.sandboxWorkers)
	}
	if o.portScheme != "https" && o.portScheme != "http" {
		return fmt.Errorf("--port-scheme: %q, want https or http", o.portScheme)
	}
	if o.entranceDomain != "" {
		if errs := validation.IsDNS1123Subdomain(o.entranceDomain); len(errs) > 0 {
			return fmt.Errorf("--entrance-domain: %s", strings.Join(errs, "; "))
		}
		if o.entranceDomain == o.portDomain {
			return errors.New("--entrance-domain: the entrance has a domain of its own, not --port-domain")
		}
		if roots == nil {
			// The entrance verifies its clients by the roots alone: without
			// them it is off, and the ports that name clients say so.
			log.Warn("no entrance without --peer-roots", "entrance_domain", o.entranceDomain)
			o.entranceDomain = ""
		}
	}
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = sandboxv1.AddToScheme(scheme)

	cfg := ctrl.GetConfigOrDie()
	direct, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	events, stopEvents := sandbox.NewRecorder(kube, scheme)
	defer stopEvents()
	ctx := ctrl.SetupSignalHandler()
	domain := o.namespace + ".svc"
	iss, err := ca.Load(ctx, direct, ca.Options{Namespace: o.namespace, TrustDomain: o.trustDomain, Domain: domain})
	if err != nil {
		return err
	}
	log.Info("CA loaded", "trust_domain", iss.TrustDomain(), "join_pin", iss.JoinPin(), "identity_key_type", keyType)

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                        scheme,
		LeaderElection:                true,
		LeaderElectionID:              "feos-controller-manager",
		LeaderElectionNamespace:       o.namespace,
		LeaderElectionReleaseOnCancel: true,
		Metrics:                       metricsserver.Options{BindAddress: o.metrics},
		HealthProbeBindAddress:        o.health,
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&corev1.Secret{}: {Namespaces: map[string]cache.Config{o.namespace: {}}},
			&corev1.Pod{}:    {Namespaces: map[string]cache.Config{o.namespace: {}}},
		}},
	})
	if err != nil {
		return err
	}
	if roots != nil {
		// From the manager's cache, which watches the ConfigMap: the
		// entrance asks at every handshake, the sandboxes' credentials at
		// every pass.
		roots.C = mgr.GetClient()
	}

	set := &replicas.Set{C: mgr.GetClient(), Namespace: o.namespace,
		Selector: map[string]string{"app": "feos-controller-manager"}, NodePort: o.nodePort,
		Self: o.podName, SelfIP: o.podIP, Log: log.With("component", "replicas")}
	// A replica that starts does not lead: its pod loses a mark of an
	// earlier run, before the sandbox API's Service could send it calls.
	if err := set.Mark(ctx, false); err != nil {
		log.Warn("clear the leader mark", "err", err)
	}
	instances := set.Instances
	recordLog := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	sbx := &sandbox.Reconciler{
		C: mgr.GetClient(), API: mgr.GetAPIReader(), Events: events, Records: recordLog, Issuer: iss,
		Retention: 24 * time.Hour, Namespace: o.namespace, DefaultIdle: idleOf(o), PortDomain: o.portDomain, PortScheme: o.portScheme, EntranceDomain: o.entranceDomain, SandboxAPIURL: "https://feos-sandbox-api." + domain, ExternalURL: o.externalURL,
		ClusterDomain: clusterDomain(o, log), IdentityKeyType: keyType, PeerRoots: roots, Log: log.With("component", "sandboxes"),
		Workers: o.sandboxWorkers,
	}
	svc := fleet.New(fleet.Config{
		Instances: instances,
		Leading: func() bool {
			select {
			case <-mgr.Elected():
				return true
			default:
				return false
			}
		},
		PodNetwork:         podNet,
		JoinAudience:       "feos-join",
		NodeServiceAccount: "system:serviceaccount:" + o.namespace + ":feos-node",
		PodChanged:         func(node, podID string) { sbx.PodChanged(node, podID) },
		Credentials: func(ctx context.Context, node string, req *fleetv1.IssuePodCredentialsRequest) (*fleetv1.IssuePodCredentialsResponse, error) {
			return sbx.Credentials(ctx, node, req)
		},
		Records: func(node string, ev *fleetv1.Event) {
			b, _ := protojson.Marshal(ev)
			recordLog.Info("record", "node", node, "event", rawJSON(b))
		},
		Log:          log.With("component", "fleet"),
		SinkEndpoint: o.sinkEndpoint,
	}, mgr.GetClient(), mgr.GetAPIReader(), iss)

	certs, err := pki.NewServerCertSource(iss, []string{"feos-nodes." + domain}, 24*time.Hour, log)
	if err != nil {
		return err
	}
	nl, err := nodelink.New(nodelink.Config{
		Addr:        o.nodeListen,
		TrustDomain: o.trustDomain,
		InstanceID:  o.podName,
		Bundle:      iss.Bundle(),
		ServerCert:  certs.GetCertificate,
		NodeWait:    10 * time.Second,
		CheckNode:   svc.CheckNode,
		OnNodeConn:  func(node string) { log.Info("node connected", "node", node) },
		Log:         log.With("component", "nodelink"),
	})
	if err != nil {
		return err
	}
	sbx.Conns, sbx.Fleet = nl, svc
	if err := sbx.SetupWithManager(mgr); err != nil {
		return err
	}
	fleetv1.RegisterFleetServiceServer(nl.Uplink(), svc.UplinkServer())
	fleetv1.RegisterFleetServiceServer(nl.Join(), svc.JoinServer())

	// The nodes' port is every replica's: a node keeps a node connection to
	// each, so that a new leader finds its connections there, and a replica
	// that does not lead refuses the uplink (fleet.Config.Leading).
	if err := mgr.Add(everyReplica(func(ctx context.Context) error {
		go func() { _ = certs.Run(ctx) }()
		err := nl.Serve(ctx)
		sctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		nl.Shutdown(sctx)
		return err
	})); err != nil {
		return err
	}
	if err := mgr.Add(&nodes.Keeper{
		C: mgr.GetClient(), Namespace: o.namespace, Pool: pool, Iss: iss, Tokens: o.join != "pod",
		Every: 10 * time.Second, Tick: func(ctx context.Context) { svc.MarkGone(ctx); sbx.Count(ctx) },
		Log: log.With("component", "nodes"),
	}); err != nil {
		return err
	}
	apiCerts, err := pki.NewServerCertSource(iss, []string{"feos-sandbox-api." + domain}, 24*time.Hour, log)
	if err != nil {
		return err
	}
	api := &sandboxapi.Server{Kube: kube, Sandboxes: sbx, Audience: sandboxapi.Audience, Version: version, PortDomain: o.portDomain,
		Log: log.With("component", "sandbox-api"), Records: recordLog}
	if sinkName != "" {
		certs := sink.NewCerts(kube, iss, sinkNS, sinkName, log.With("component", "sink"))
		api.Sink = certs
		log.Info("sink", "endpoint", o.sinkEndpoint, "service_account", o.sinkServiceAccount, "id", certs.ID())
	} else if o.sinkEndpoint != "" {
		log.Info("sink", "endpoint", o.sinkEndpoint, "service_account", "")
	}
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		go func() { _ = apiCerts.Run(ctx) }()
		srv := &http.Server{
			Addr: o.sandboxAPIListen, Handler: api.Handler(), ReadHeaderTimeout: 10 * time.Second,
			TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: apiCerts.GetCertificate,
				// HTTP/1.1 too: a port forward takes the connection over.
				NextProtos: []string{"h2", "http/1.1"}},
		}
		go func() {
			<-ctx.Done()
			sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = srv.Shutdown(sctx)
		}()
		if err := srv.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	})); err != nil {
		return err
	}
	if o.portDomain != "" {
		served := api.Served(o.portDomain)
		if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
			// Plain HTTP behind the Gateway, which terminates TLS; no
			// timeouts of its own, so that a WebSocket lives as long as it
			// is used.
			srv := &http.Server{Addr: o.servedListen, Handler: served, ReadHeaderTimeout: 30 * time.Second}
			go func() {
				<-ctx.Done()
				sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_ = srv.Shutdown(sctx)
			}()
			if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				return err
			}
			return nil
		})); err != nil {
			return err
		}
	}
	if o.entranceDomain != "" {
		if err := addEntrance(mgr, o, api, iss, roots, log); err != nil {
			return err
		}
	}
	if err := mgr.Add(&records.Streamer{Links: nl, C: mgr.GetClient(), Out: recordLog, Log: log.With("component", "records")}); err != nil {
		return err
	}
	if err := mgr.Add(&sweep.Sweeper{C: mgr.GetClient(), Conns: nl, Mode: o.sweep, Every: 6 * time.Hour,
		Log: log.With("component", "sweep")}); err != nil {
		return err
	}
	if err := mgr.Add(replicas.Leader{Set: set}); err != nil {
		return err
	}
	if err := mgr.Add(&ca.Publisher{C: mgr.GetClient(), PEM: iss.TrustPEM(), Log: log}); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("ping", func(*http.Request) error { return nil }); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("ping", func(*http.Request) error { return nil }); err != nil {
		return err
	}
	return mgr.Start(ctx)
}

// addEntrance adds the entrance (ADR 0071): the ports that name their
// clients, over mutual TLS, at the replica that leads, as the sandbox API.
// It presents the sandbox API's own certificate, with the sandbox API's ID.
func addEntrance(mgr manager.Manager, o options, api *sandboxapi.Server, iss *pki.Issuer, roots *peers.Roots, log *slog.Logger) error {
	cert, err := sandboxapi.NewCert(iss, 24*time.Hour, log.With("component", "entrance"))
	if err != nil {
		return fmt.Errorf("the sandbox API's certificate: %w", err)
	}
	log.Info("entrance", "domain", o.entranceDomain, "peer_roots", roots.Ref.String(), "sandbox_api_id", cert.ID())
	h := api.Entrance(o.entranceDomain, cert.ID())
	return mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		go func() { _ = cert.Run(ctx) }()
		srv := sandboxapi.EntranceServer(o.entranceListen, h, cert.GetCertificate, roots.Pool)
		go func() {
			<-ctx.Done()
			sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = srv.Shutdown(sctx)
		}()
		if err := srv.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	}))
}

func idleOf(o options) sandboxv1.Idle {
	d := func(v time.Duration) *metav1.Duration {
		if v <= 0 {
			return nil
		}
		return &metav1.Duration{Duration: v}
	}
	return sandboxv1.Idle{PauseAfter: d(o.pauseAfter), HibernateAfter: d(o.hibernateAfter), ExpireAfter: d(o.expireAfter)}
}

// everyReplica is a runnable that does not wait for the lease: the
// manager starts a plain RunnableFunc on the leader alone.
type everyReplica func(ctx context.Context) error

func (f everyReplica) Start(ctx context.Context) error { return f(ctx) }

// NeedLeaderElection: no, it runs on every replica.
func (everyReplica) NeedLeaderElection() bool { return false }

// version is the build's, set by the linker.
var version = "dev"

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

// clusterDomain is --cluster-domain, or the cluster's DNS domain as this
// pod's resolv.conf names it.
func clusterDomain(o options, log *slog.Logger) string {
	d := o.clusterDomain
	if d == "" {
		if b, err := os.ReadFile("/etc/resolv.conf"); err == nil {
			d = sandbox.ClusterDomain(b)
		}
	}
	if d == "" {
		log.Warn("no cluster domain: sandboxes with restricted egress resolve no name of the cluster")
	} else {
		log.Info("cluster domain", "domain", d)
	}
	return d
}
