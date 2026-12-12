// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package sandbox reconciles Sandbox objects against FeOS's nodes: it
// resolves a sandbox's spec, places it, has its node make the pod, pauses,
// hibernates and expires it by its idle times, wakes it for a call and
// deletes it (ADR 0070). Its state is the sandboxes' statuses;
// the last use is held in memory and written with the transition it
// leads to (ADR 0070).
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/time/rate"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	podv1 "github.com/gardenlinux/feos/go/gen/feos/pod/v1"
	"github.com/gardenlinux/feos/go/pki"
	"github.com/gardenlinux/feos/go/podid"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"github.com/gardenlinux/feos/kubernetes/internal/fleet"
	"github.com/gardenlinux/feos/kubernetes/internal/metrics"
	"github.com/gardenlinux/feos/kubernetes/internal/peers"
)

// Finalizer holds a sandbox until its pod is gone from its node.
const Finalizer = "sandbox.feos.neonephos.org/pod"

// PodIDIndex indexes sandboxes by their pod's ID.
const PodIDIndex = "status.podID"

// Conns reaches the nodes: nodelink's server.
type Conns interface {
	Conn(ctx context.Context, node string) (grpc.ClientConnInterface, error)
	Connected(node string) bool
}

// Reconciler is the sandboxes' controller.
type Reconciler struct {
	C client.Client
	// API reads without a cache: HTTP credentials and Secrets.
	API   client.Reader
	Conns Conns
	Fleet *fleet.Service
	// SandboxAPIURL is the sandbox API's address inside the cluster, for the
	// sandboxes' endpoints.
	SandboxAPIURL string
	// ExternalURL is the sandbox API's address outside the cluster, if any.
	ExternalURL string
	Log         *slog.Logger
	// Events records a sandbox's transitions and failures as Kubernetes
	// Events of the sandbox (ADR 0070).
	Events record.EventRecorder
	// Records gets a line per certificate issued (ADR 0070).
	Records *slog.Logger
	// Issuer is the installation's CA, which issues the sandboxes'
	// certificates (ADR 0071).
	Issuer *pki.Issuer
	// IdentityKeyType is the type of the identity key of the sandboxes
	// made from now on, sandboxv1.IdentityKeyEd25519 or IdentityKeyP256;
	// empty: Ed25519. A sandbox keeps the type it was made with (ADR 0071).
	IdentityKeyType string
	// PeerRoots are the roots of a mesh's workloads the installation was
	// given, by which a sandbox's node verifies a Service of the mesh
	// (ADR 0071); nil: none, and no credential with a service is served.
	PeerRoots *peers.Roots
	// Retention is how long an expired sandbox's object stays (ADR 0070).
	Retention time.Duration
	// Namespace is the installation's, where the sandboxes' interception
	// CAs are kept.
	Namespace string
	// PortDomain is the domain under which the sandboxes' ports are
	// served, as <port>--<sandbox>--<namespace>.<domain>; empty: none.
	PortDomain string
	// PortScheme is the scheme of those ports' URLs: https behind a
	// Gateway that terminates TLS (the default, when empty), or http
	// for an installation that serves them inside the cluster as plain
	// HTTP. The entrance's ports are https whatever it says (ADR 0071).
	PortScheme string
	// EntranceDomain is the domain under which the ports that name their
	// clients are served at the entrance, inside the cluster (ADR 0071);
	// empty: there is no entrance, and such ports are not served.
	EntranceDomain string
	// DefaultIdle are the installation's idle times for a sandbox that
	// states none (ADR 0070).
	DefaultIdle sandboxv1.Idle
	// ClusterDomain is the cluster's DNS domain, such as cluster.local,
	// whose names a sandbox with restricted egress resolves too (ADR
	// 0070); empty: none.
	ClusterDomain string
	// Workers is how many sandboxes are reconciled at once, each by one
	// worker at a time. With more than one, the calls that change a pod
	// on its node run beside the workers (nodecalls.go). One, or zero: one
	// worker, which waits in each such call for the node's answer, as the
	// controller did before it had several.
	Workers int

	events  chan event.GenericEvent
	locks   keyed
	pullers pullers
	answers answers
	changes changes
	// placing is the placement lock: placements and the bookings they
	// count are one at a time (place). It guards bookings.
	placing  sync.Mutex
	bookings bookings
	// sums are the memory the cache's sandboxes book on each node, kept
	// from the informer's events (bookings.go).
	sums sums

	mu       sync.Mutex
	activity map[types.NamespacedName]*activity
}

type activity struct {
	last     time.Time
	inflight int
	// hibernating: a hibernation was asked of the node.
	hibernating bool
	// restoreFrom is the node a hibernated sandbox's record was on,
	// deleted once it runs elsewhere.
	restoreFrom string
	// callLimit is the rate of its calls' events (calls.go),
	// callsDropped the calls past it.
	callLimit    *rate.Limiter
	callsDropped int
	// upHow is how it is coming up (started, resumed, restored), since
	// upSince; upNote says more, e.g. whether the memory came back.
	upHow, upNote string
	upSince       time.Time
	// hibernateSince is when the hibernation was asked; hibernateMemory
	// and hibernateDisk what the node said it uploaded.
	hibernateSince                 time.Time
	hibernateMemory, hibernateDisk uint64
	// suspended: the reconciler paused the pod and wrote Paused. Until the
	// cache shows a phase other than Running, its Running is stale, and a
	// call waits rather than reach a suspended pod.
	suspended bool
	// calls are its pod's node calls that run beside the workers, by
	// kind, node and pod (nodecalls.go).
	calls map[string]*nodeCall
	// finalized is the sandbox whose finalizer the reconciler removed: a
	// pass on a cache that still shows it is stale, and does nothing.
	finalized types.UID
	// wrote is the resourceVersion of the reconciler's last write of it:
	// a cache that shows it older is behind (behind).
	wrote uint64
	// retryAt is when the new pod after a failed start may be created;
	// failedPod is the failed pod's ID, failedReason why (retryStart).
	retryAt                 time.Time
	failedPod, failedReason string
}

// observe notes the phase the cache shows: once it is no longer Running,
// a pause the reconciler made has reached the cache.
func (r *Reconciler) observe(s *sandboxv1.Sandbox) {
	if s.Status.Phase == sandboxv1.PhaseRunning {
		return
	}
	a := r.act(client.ObjectKeyFromObject(s))
	r.mu.Lock()
	a.suspended = false
	r.mu.Unlock()
}

// SetupWithManager registers the controller and its index.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.events = make(chan event.GenericEvent, 1024)
	r.activity = map[types.NamespacedName]*activity{}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &sandboxv1.Sandbox{}, PodIDIndex,
		func(o client.Object) []string {
			if id := o.(*sandboxv1.Sandbox).Status.PodID; id != "" {
				return []string{id}
			}
			return nil
		}); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &sandboxv1.Sandbox{}, HostIndex, hostsOf); err != nil {
		return err
	}
	// The calls that wait for a sandbox hear of its changes from the
	// informer, whose cache runs on every replica; the controller runs at
	// the leader alone.
	if err := r.changes.listen(context.Background(), mgr.GetCache()); err != nil {
		return err
	}
	if err := r.sums.listen(context.Background(), mgr.GetCache()); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&sandboxv1.Sandbox{}).
		WatchesRawSource(source.Channel(r.events, &handler.EnqueueRequestForObject{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: r.workers(),
			// Per sandbox, as controller-runtime's default, without its
			// bucket of 10 a second for all sandboxes after a burst of 100:
			// errors that come in bulk (an API server that refuses writes
			// for a while) would otherwise hold every sandbox's retry
			// behind the others'.
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](5*time.Millisecond, 1000*time.Second)}).
		Complete(r)
}

// workers is the number of workers, at least one.
func (r *Reconciler) workers() int { return max(1, r.Workers) }

// PodChanged is the fleet's news of a pod's change: its sandbox is
// reconciled.
func (r *Reconciler) PodChanged(_ string, podID string) {
	var list sandboxv1.SandboxList
	if err := r.C.List(context.Background(), &list, client.MatchingFields{PodIDIndex: podID}); err != nil {
		return
	}
	for i := range list.Items {
		r.trigger(&list.Items[i])
	}
}

func (r *Reconciler) trigger(s *sandboxv1.Sandbox) {
	select {
	case r.events <- event.GenericEvent{Object: s}:
	default:
	}
}

func (r *Reconciler) act(key types.NamespacedName) *activity {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.activity == nil {
		r.activity = map[types.NamespacedName]*activity{}
	}
	a, ok := r.activity[key]
	if !ok {
		a = &activity{}
		r.activity[key] = a
	}
	return a
}

// Begin marks a call to a sandbox as running: it keeps the sandbox awake.
func (r *Reconciler) Begin(key types.NamespacedName) {
	a := r.act(key)
	r.mu.Lock()
	a.inflight++
	a.last = time.Now()
	r.mu.Unlock()
}

// End marks a call as ended: the idle times start again.
func (r *Reconciler) End(key types.NamespacedName) {
	a := r.act(key)
	r.mu.Lock()
	a.inflight--
	a.last = time.Now()
	r.mu.Unlock()
}

// idle is how long a sandbox has had no call; zero while one runs.
func (r *Reconciler) idle(s *sandboxv1.Sandbox) time.Duration {
	a := r.act(client.ObjectKeyFromObject(s))
	r.mu.Lock()
	defer r.mu.Unlock()
	if a.inflight > 0 {
		return 0
	}
	last := a.last
	if s.Status.LastActiveTime != nil && s.Status.LastActiveTime.After(last) {
		last = s.Status.LastActiveTime.Time
	}
	if last.IsZero() {
		last = s.CreationTimestamp.Time
	}
	return time.Since(last)
}

func (r *Reconciler) lastActive(s *sandboxv1.Sandbox) *metav1.Time {
	a := r.act(client.ObjectKeyFromObject(s))
	r.mu.Lock()
	defer r.mu.Unlock()
	t := a.last
	if s.Status.LastActiveTime != nil && s.Status.LastActiveTime.After(t) {
		t = s.Status.LastActiveTime.Time
	}
	if t.IsZero() {
		t = time.Now()
	}
	return &metav1.Time{Time: t}
}

// resync is how often a sandbox is looked at without news.
const resync = 15 * time.Second

// staleLook is when a pass put off because the cache did not hold the
// reconciler's own last write of the sandbox looks again, should the
// write's event not bring the sandbox back before; conflictLook the same
// for a pass whose write conflicted with a newer version.
const (
	staleLook    = time.Second
	conflictLook = time.Second
)

// Reconcile brings a sandbox one step towards what its spec, its idle
// times and its calls ask. A pass whose write conflicted with a newer
// version of the sandbox is tried again, without an error: the newer
// version's event brings it back, or conflictLook.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	res, err := r.pass(ctx, req)
	if apierrors.IsConflict(err) {
		metrics.Conflicts.Inc()
		r.Log.Debug("sandbox written on a version that is no longer the API's: tried again", "namespace", req.Namespace,
			"name", req.Name, "err", err)
		return ctrl.Result{RequeueAfter: conflictLook}, nil
	}
	return res, err
}

// wrote notes the resourceVersion of the reconciler's own write of s.
func (r *Reconciler) wrote(s *sandboxv1.Sandbox) {
	n, ok := parseRV(s.ResourceVersion)
	if !ok {
		return
	}
	a := r.act(client.ObjectKeyFromObject(s))
	r.mu.Lock()
	a.wrote = max(a.wrote, n)
	r.mu.Unlock()
}

// behind reports whether the cache's s is older than the reconciler's own
// last write of it. With several workers a sandbox's next pass, brought by
// its node's answer, often came before the cache held the write of the
// pass before, and its own write then failed on the conflict.
func (r *Reconciler) behind(s *sandboxv1.Sandbox) bool {
	n, ok := parseRV(s.ResourceVersion)
	if !ok {
		return false
	}
	a := r.act(client.ObjectKeyFromObject(s))
	r.mu.Lock()
	defer r.mu.Unlock()
	return n < a.wrote
}

func (r *Reconciler) pass(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	unlock := r.locks.lock(req.NamespacedName)
	defer unlock()
	var s sandboxv1.Sandbox
	if err := r.C.Get(ctx, req.NamespacedName, &s); err != nil {
		if apierrors.IsNotFound(err) {
			r.mu.Lock()
			delete(r.activity, req.NamespacedName)
			r.mu.Unlock()
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if r.behind(&s) {
		// The write's event brings it back once the cache holds it.
		metrics.Stale.Inc()
		return ctrl.Result{RequeueAfter: staleLook}, nil
	}
	r.observe(&s)
	if !s.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &s)
	}
	fresh := false
	if !controllerutil.ContainsFinalizer(&s, Finalizer) {
		controllerutil.AddFinalizer(&s, Finalizer)
		if err := r.C.Update(ctx, &s); err != nil {
			return ctrl.Result{}, err
		}
		r.wrote(&s)
		fresh = true
	}
	if s.Status.Resolved == nil && !fresh {
		// The cache may not hold yet the resolve written a moment ago, which
		// the finalizer's event brings the sandbox back before: it was
		// resolved again, a question to the registry more, and its write
		// failed on the conflict. The API says.
		if err := r.API.Get(ctx, req.NamespacedName, &s); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		if !s.DeletionTimestamp.IsZero() {
			return r.finalize(ctx, &s)
		}
	}
	if s.Status.Resolved == nil {
		res, err := r.resolve(ctx, &s)
		if err != nil || s.Status.Node == "" {
			return res, err
		}
		// Resolved and placed by one write: the pass goes on to the node
		// with the sandbox as the write returned it, rather than wait for
		// the next, which comes through the queue and a cache that may
		// not hold the write yet.
	}
	if err := r.changeInPlace(ctx, &s); err != nil {
		return ctrl.Result{}, err
	}
	switch s.Status.Phase {
	case sandboxv1.PhasePending:
		return r.bringUp(ctx, &s)
	case sandboxv1.PhaseRunning:
		return r.running(ctx, &s)
	case sandboxv1.PhasePaused:
		return r.paused(ctx, &s)
	case sandboxv1.PhaseHibernated:
		return r.hibernated(ctx, &s)
	case sandboxv1.PhaseLost:
		return r.found(ctx, &s)
	case sandboxv1.PhaseExpired:
		return r.expired(ctx, &s)
	}
	return ctrl.Result{}, nil
}

// idleDefaults fills the idle times a sandbox leaves out with the
// installation's.
func (r *Reconciler) idleDefaults(p *sandboxv1.SandboxSpec) {
	d := r.DefaultIdle
	if d.PauseAfter == nil && d.HibernateAfter == nil && d.ExpireAfter == nil {
		return
	}
	if p.Idle == nil {
		p.Idle = &sandboxv1.Idle{}
	}
	if p.Idle.PauseAfter == nil {
		p.Idle.PauseAfter = d.PauseAfter
	}
	if p.Idle.HibernateAfter == nil {
		p.Idle.HibernateAfter = d.HibernateAfter
	}
	if p.Idle.ExpireAfter == nil {
		p.Idle.ExpireAfter = d.ExpireAfter
	}
}

// changeInPlace takes what may change of a made sandbox from its spec
// (ADR 0070): its HTTP credentials, idle times, ports and exposeByCall,
// each as the spec states it now, the idle times with the installation's
// defaults for those it leaves out. What the spec leaves out is gone: a
// credential or port removed from the spec is no longer the sandbox's. Its
// image, resources, workdir,
// environment, command and identity stay as made. A running sandbox's pod
// gets its credentials with the next pass. Egress stays as made: FeOS takes
// a pod's names at its making.
func (r *Reconciler) changeInPlace(ctx context.Context, s *sandboxv1.Sandbox) error {
	res := s.Status.Resolved.DeepCopy()
	res.Credentials = s.Spec.Credentials
	res.Ports = s.Spec.Ports
	res.ExposeByCall = s.Spec.ExposeByCall
	res.Idle = s.Spec.Idle.DeepCopy()
	r.idleDefaults(res)
	probe := s.Status.DeepCopy()
	r.setEndpoints(s, probe, res)
	// A sandbox made before sandboxes had an identity shows the one it has.
	id := r.idOf(s)
	if equality.Semantic.DeepEqual(res, s.Status.Resolved) && equality.Semantic.DeepEqual(probe.Endpoints, s.Status.Endpoints) &&
		equality.Semantic.DeepEqual(probe.ExposedPorts, s.Status.ExposedPorts) && id == s.Status.Identity {
		return nil
	}
	r.Log.Info("sandbox changed in place", "namespace", s.Namespace, "name", s.Name)
	return r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) {
		st.Resolved = res
		st.Identity = id
		r.setEndpoints(s, st, res)
		if res.Idle != nil && res.Idle.ExpireAfter != nil && st.ExpiresAt != nil {
			st.ExpiresAt = &metav1.Time{Time: r.lastActive(s).Add(res.Idle.ExpireAfter.Duration)}
		}
	})
}

// found takes back a lost sandbox whose node is back with its pod.
func (r *Reconciler) found(ctx context.Context, s *sandboxv1.Sandbox) (ctrl.Result, error) {
	if s.Status.Node == "" || !r.usable(s.Status.Node) {
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}
	c, err := r.conn(ctx, s.Status.Node)
	if err != nil {
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}
	info, err := pods(c).GetPod(ctx, &podv1.GetPodRequest{PodId: s.Status.PodID})
	if err != nil || info.GetSpec().GetLabels()["sandbox.uid"] != s.Status.Incarnation {
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}
	phase := sandboxv1.PhaseRunning
	switch info.GetState() {
	case podv1.PodState_POD_STATE_RUNNING:
	case podv1.PodState_POD_STATE_SUSPENDED:
		phase = sandboxv1.PhasePaused
	default:
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}
	r.Log.Info("lost sandbox found on its node", "namespace", s.Namespace, "name", s.Name, "node", s.Status.Node)
	// It books its node's memory again, beside the placements.
	unlock := r.lockPlacement()
	r.book(s, s.Status.Node, memoryOf(s.Status.Resolved))
	unlock()
	return ctrl.Result{RequeueAfter: resync}, r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) {
		st.Phase = phase
		setCondition(st, "Ready", phase == sandboxv1.PhaseRunning, "Found", "its node is back with its pod")
	})
}

// setStatus writes the sandbox's status as f changes it, under its
// resourceVersion; s holds the result.
func (r *Reconciler) setStatus(ctx context.Context, s *sandboxv1.Sandbox, f func(st *sandboxv1.SandboxStatus)) error {
	before := s.Status.Phase
	f(&s.Status)
	s.Status.ObservedGeneration = s.Generation
	if err := r.C.Status().Update(ctx, s); err != nil {
		return err
	}
	r.wrote(s)
	if after := s.Status.Phase; after != before {
		metrics.Transitions.WithLabelValues(string(after)).Inc()
		if before == sandboxv1.PhaseRunning {
			r.flushDropped(s)
		}
		{
			kind, msg := corev1.EventTypeNormal, string(after)
			if c := meta.FindStatusCondition(s.Status.Conditions, "Ready"); c != nil && c.Message != "" {
				msg += ": " + c.Message
			}
			if after == sandboxv1.PhaseFailed || after == sandboxv1.PhaseLost {
				kind = corev1.EventTypeWarning
			}
			if s.Status.Node != "" {
				msg += " (node " + s.Status.Node + ")"
			}
			r.note(s, kind, string(after), msg)
		}
	}
	return nil
}

// setStatusAfter writes a transition from one phase to another that the
// node has made already, as a resume. The node does not wait for the
// write, so a conflict with another write of the object fails no caller:
// the status is written again on the object as the API has it now, while
// it is still in the phase the transition leaves. One already in the phase
// it leads to is left as it is; one in any other phase keeps the conflict.
func (r *Reconciler) setStatusAfter(ctx context.Context, s *sandboxv1.Sandbox, from, to sandboxv1.SandboxPhase, f func(st *sandboxv1.SandboxStatus)) error {
	err := r.setStatus(ctx, s, f)
	for try := 0; try < 5 && apierrors.IsConflict(err); try++ {
		var now sandboxv1.Sandbox
		if gerr := r.API.Get(ctx, client.ObjectKeyFromObject(s), &now); gerr != nil {
			return gerr
		}
		switch now.Status.Phase {
		case to:
			*s = now
			return nil
		case from:
			*s = now
			err = r.setStatus(ctx, s, f)
		default:
			return err
		}
	}
	return err
}

func setCondition(st *sandboxv1.SandboxStatus, typ string, ok bool, reason, msg string) {
	c := metav1.Condition{Type: typ, Status: metav1.ConditionFalse, Reason: reason, Message: msg}
	if ok {
		c.Status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&st.Conditions, c)
}

func (r *Reconciler) fail(ctx context.Context, s *sandboxv1.Sandbox, reason, msg string) (ctrl.Result, error) {
	r.Log.Warn("sandbox failed", "namespace", s.Namespace, "name", s.Name, "reason", reason, "msg", msg)
	return ctrl.Result{}, r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) {
		st.Phase = sandboxv1.PhaseFailed
		setCondition(st, "Ready", false, reason, msg)
	})
}

func (r *Reconciler) waiting(ctx context.Context, s *sandboxv1.Sandbox, reason, msg string, after time.Duration) (ctrl.Result, error) {
	c := meta.FindStatusCondition(s.Status.Conditions, "Ready")
	if c == nil || c.Reason != reason || c.Message != msg {
		// A status that changed meanwhile is written with the next pass.
		_ = r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) {
			setCondition(st, "Ready", false, reason, msg)
		})
	}
	return ctrl.Result{RequeueAfter: after}, nil
}

// lostAfter is how long a node may be silent before its sandboxes are
// given up on it (ADR 0070).
const lostAfter = 2 * time.Minute

// lost reports whether a sandbox's node is gone: its object is, or it has
// not reported for lostAfter.
func (r *Reconciler) lost(ctx context.Context, node string) bool {
	if node == "" {
		return false
	}
	var n sandboxv1.SandboxNode
	if err := r.C.Get(ctx, client.ObjectKey{Name: node}, &n); err != nil {
		return apierrors.IsNotFound(err)
	}
	return r.Fleet.Silent(node, lostAfter)
}

// giveUp takes a sandbox off a node that is gone: from its last
// checkpoint onto another node if it has one, which costs what it did
// since; Lost if it has none.
func (r *Reconciler) giveUp(ctx context.Context, s *sandboxv1.Sandbox) (ctrl.Result, error) {
	if s.Status.Checkpoint == nil {
		r.Log.Warn("sandbox lost with its node", "namespace", s.Namespace, "name", s.Name, "node", s.Status.Node)
		return ctrl.Result{}, r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) {
			st.Phase = sandboxv1.PhaseLost
			setCondition(st, "Ready", false, "NodeLost", "node "+st.Node+" is gone, and the sandbox has no checkpoint")
		})
	}
	r.Log.Warn("sandbox restored from its checkpoint: its node is gone", "namespace", s.Namespace, "name", s.Name,
		"node", s.Status.Node, "checkpoint", s.Status.Checkpoint.Time)
	return ctrl.Result{Requeue: true}, r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) {
		lostNode := st.Node
		st.Phase = sandboxv1.PhasePending
		st.Node = ""
		setCondition(st, "Ready", false, "NodeLost", "node "+lostNode+" is gone: restored from the checkpoint of "+
			st.Checkpoint.Time.UTC().Format(time.RFC3339)+"; what ran since is gone")
	})
}

// conn is the connection to a node, waited for a few seconds.
func (r *Reconciler) conn(ctx context.Context, node string) (grpc.ClientConnInterface, error) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return r.Conns.Conn(cctx, node)
}

func pods(c grpc.ClientConnInterface) podv1.PodServiceClient { return podv1.NewPodServiceClient(c) }

func notFound(err error) bool { return status.Code(err) == codes.NotFound }

// resolve fixes the sandbox's spec at its creation: the installation's
// defaults where it leaves fields out, the image by digest, a pod ID (ADR
// 0070); and places it, with the same write. A sandbox it leaves with a
// node, without an error, is resolved and placed, and s holds it as the
// write returned it; one that no node has room for waits resolved, and
// bringUp places it.
func (r *Reconciler) resolve(ctx context.Context, s *sandboxv1.Sandbox) (ctrl.Result, error) {
	p := s.Spec.DeepCopy()
	defaults(p)
	r.idleDefaults(p)
	withIdentity(p, s.Name)
	if p.Image == "" {
		return r.fail(ctx, s, "NoImage", "the sandbox names no image")
	}
	auth, err := r.registryAuth(ctx, s.Namespace, p)
	if err != nil {
		return r.waiting(ctx, s, "PullSecretUnavailable", err.Error(), resync)
	}
	creds, err := credentialsKey(auth)
	if err != nil {
		return r.waiting(ctx, s, "PullSecretUnavailable", err.Error(), resync)
	}
	q := question{credentials: creds, image: p.Image}
	digest, answered := r.answers.get(q, time.Now())
	if !answered {
		puller, err := r.pullers.get(creds, auth)
		if err != nil {
			return r.waiting(ctx, s, "PullSecretUnavailable", err.Error(), resync)
		}
		asked := time.Now()
		digest, err = resolveImage(ctx, puller, p.Image)
		if err != nil {
			if errors.Is(err, errImageRefused) {
				return r.fail(ctx, s, "ImageRefused", err.Error())
			}
			return r.waiting(ctx, s, "RegistryUnavailable", err.Error(), resync)
		}
		r.answers.put(q, digest, asked, time.Now())
	}
	// The placement books the memory the resolve fixes: the sandbox counts
	// on its node from its first write, and for the placements after it
	// from the moment it is placed.
	placing := s.DeepCopy()
	placing.Status.Resolved = p
	unlock := r.lockPlacement()
	node, perr := r.place(ctx, placing)
	if perr == nil {
		r.book(s, node, memoryOf(p))
	}
	unlock()
	err = r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) {
		st.Resolved = p
		st.Image = digest
		st.PodID = podid.Mint().String()
		st.Identity = spiffeID(r.Issuer.TrustDomain(), s.Namespace, p.Identity)
		st.IdentityKeyType = r.newKeyType()
		st.Incarnation = string(s.UID)
		st.Phase = sandboxv1.PhasePending
		st.Node = node
		st.LastActiveTime = &metav1.Time{Time: time.Now()}
		r.setEndpoints(s, st, p)
		if perr != nil {
			setCondition(st, "Ready", false, "NoCapacity", perr.Error())
		} else {
			setCondition(st, "Ready", false, "Placing", "the sandbox is placed and comes up")
		}
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	if perr != nil {
		return ctrl.Result{RequeueAfter: resync}, nil
	}
	r.Log.Info("sandbox placed", "namespace", s.Namespace, "name", s.Name, "node", node, "pod", s.Status.PodID)
	return ctrl.Result{}, nil
}

func (r *Reconciler) endpoints(s *sandboxv1.Sandbox) *sandboxv1.Endpoints {
	path := "/v1/namespaces/" + s.Namespace + "/sandboxes/" + s.Name
	e := &sandboxv1.Endpoints{Cluster: r.SandboxAPIURL + path}
	if r.ExternalURL != "" {
		e.External = r.ExternalURL + path
	}
	return e
}

// bringUp places a pending sandbox and has its node make, or restore,
// its pod.
func (r *Reconciler) bringUp(ctx context.Context, s *sandboxv1.Sandbox) (ctrl.Result, error) {
	key := client.ObjectKeyFromObject(s)
	if s.Status.Node == "" {
		unlock := r.lockPlacement()
		node, err := r.place(ctx, s)
		if err != nil {
			unlock()
			return r.waiting(ctx, s, "NoCapacity", err.Error(), resync)
		}
		r.book(s, node, memoryOf(s.Status.Resolved))
		unlock()
		if err := r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) { st.Node = node }); err != nil {
			return ctrl.Result{}, err
		}
		r.Log.Info("sandbox placed", "namespace", s.Namespace, "name", s.Name, "node", node, "pod", s.Status.PodID)
	}
	if reason, ok := r.retrying(key, s); ok {
		// Its pod failed at its start, and goes before the next.
		return r.retryStart(ctx, s, reason)
	}
	if r.deleteRuns(key, s.Status.Node, s.Status.PodID) {
		// Its pod is being deleted there, left by an earlier restore
		// elsewhere: nothing else is asked of it on that node until then.
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	c, err := r.conn(ctx, s.Status.Node)
	if err != nil {
		if r.lost(ctx, s.Status.Node) {
			r.Log.Warn("sandbox placed again: its node is gone", "namespace", s.Namespace, "name", s.Name, "node", s.Status.Node)
			return ctrl.Result{Requeue: true}, r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) { st.Node = "" })
		}
		return r.waiting(ctx, s, "NodeUnavailable", fmt.Sprintf("node %s: %v", s.Status.Node, err), 5*time.Second)
	}
	// A create, restore or resume of the pod that runs beside the workers
	// is waited for; one that ended is taken.
	if call, ended := r.called(key, callUp, s.Status.Node, s.Status.PodID); call != nil {
		if !ended {
			return ctrl.Result{RequeueAfter: callLook}, nil
		}
		return r.tookUp(ctx, s, call)
	}
	info, err := pods(c).GetPod(ctx, &podv1.GetPodRequest{PodId: s.Status.PodID})
	switch {
	case notFound(err) && s.Status.Checkpoint != nil:
		req := &podv1.RestorePodRequest{
			PodId: s.Status.PodID, HeadKey: s.Status.Checkpoint.HeadKey, LogLabels: logLabels(s),
			SecurityGroups: securityGroups(s),
		}
		return r.up(ctx, s, c, "restore", "", func(ctx context.Context) (any, error) { return pods(c).RestorePod(ctx, req) })
	case notFound(err):
		if wait := r.retryWait(key); wait > 0 {
			// A new pod after one that failed at its start: not before its
			// backoff.
			return ctrl.Result{RequeueAfter: wait}, nil
		}
		b, version, berr := r.credentials(ctx, s)
		if berr != nil {
			return r.waiting(ctx, s, "CredentialsUnavailable", berr.Error(), resync)
		}
		auth, err := r.registryAuth(ctx, s.Namespace, s.Status.Resolved)
		if err != nil {
			return r.waiting(ctx, s, "PullSecretUnavailable", err.Error(), resync)
		}
		token, err := pullToken(ctx, s.Status.Image, auth)
		if err != nil {
			return r.waiting(ctx, s, "RegistryUnavailable", err.Error(), resync)
		}
		req := createRequest(s, clearPart(b, version), r.ClusterDomain, r.idOf(s))
		req.PullToken = token
		req.ImageLayers = r.imageLayers(ctx, s.Status.Image)
		return r.up(ctx, s, c, "create", version, func(ctx context.Context) (any, error) { return pods(c).CreatePod(ctx, req) })
	case err != nil:
		return r.waiting(ctx, s, "NodeUnavailable", err.Error(), 5*time.Second)
	}
	r.recordBake(ctx, s.Status.Node, info)
	switch info.GetState() {
	case podv1.PodState_POD_STATE_RUNNING:
		a := r.act(key)
		r.mu.Lock()
		from := a.restoreFrom
		a.restoreFrom = ""
		r.mu.Unlock()
		if from != "" && from != s.Status.Node {
			// Not waited for with several workers, as its outcome is not
			// either.
			r.deletePod(ctx, s, from, s.Status.PodID, false)
		}
		r.Log.Info("sandbox running", "namespace", s.Namespace, "name", s.Name, "node", s.Status.Node)
		how := r.cameUp(key)
		return ctrl.Result{RequeueAfter: resync}, r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) {
			st.Phase = sandboxv1.PhaseRunning
			st.LastActiveTime = r.lastActive(s)
			st.ExpiresAt = nil
			setCondition(st, "Ready", true, "Running", how)
		})
	case podv1.PodState_POD_STATE_SUSPENDED:
		req := &podv1.ResumePodRequest{PodId: s.Status.PodID}
		return r.up(ctx, s, c, "resume", "", func(ctx context.Context) (any, error) { return pods(c).ResumePod(ctx, req) })
	case podv1.PodState_POD_STATE_HIBERNATED:
		if s.Status.Checkpoint == nil {
			return r.fail(ctx, s, "NoCheckpoint", "the pod is hibernated and the sandbox knows no checkpoint")
		}
		req := &podv1.RestorePodRequest{
			PodId: s.Status.PodID, HeadKey: s.Status.Checkpoint.HeadKey, LogLabels: logLabels(s),
			SecurityGroups: securityGroups(s),
		}
		return r.up(ctx, s, c, "restore", "", func(ctx context.Context) (any, error) { return pods(c).RestorePod(ctx, req) })
	case podv1.PodState_POD_STATE_FAILED:
		if s.Status.Checkpoint == nil && s.Status.StartRetries < maxStartRetries {
			return r.retryStart(ctx, s, info.GetReason())
		}
		return r.fail(ctx, s, "PodFailed", info.GetReason())
	case podv1.PodState_POD_STATE_STOPPED:
		return r.fail(ctx, s, "PodFailed", info.GetReason())
	}
	return r.waiting(ctx, s, "Starting", info.GetReason(), time.Second)
}

// groupError is the failure of a sandbox's security group's put, before
// the call that needs it.
type groupError struct{ err error }

func (e groupError) Error() string { return "put the sandbox's security group: " + e.err.Error() }

// up has the node create, restore or resume the sandbox's pod, beside the
// workers (nodecalls.go): what names the call, note is kept for the pass
// that takes its outcome (tookUp). The sandbox's security group, if it
// has one, is put first, as the pod needs it.
func (r *Reconciler) up(ctx context.Context, s *sandboxv1.Sandbox, c grpc.ClientConnInterface, what, note string,
	call func(ctx context.Context) (any, error)) (ctrl.Result, error) {
	o := s.DeepCopy()
	nc, done := r.beside(ctx, s, callUp, s.Status.Node, s.Status.PodID, what, note, true, func(ctx context.Context) (any, error) {
		ctx, cancel := context.WithTimeout(ctx, callTimeout)
		defer cancel()
		if err := putGroup(ctx, c, o); err != nil {
			return nil, groupError{err}
		}
		return call(ctx)
	})
	if !done {
		return ctrl.Result{RequeueAfter: callLook}, nil
	}
	return r.tookUp(ctx, s, nc)
}

// tookUp goes on from the outcome of a create, restore or resume of the
// sandbox's pod, as the pass that waited for it would have.
func (r *Reconciler) tookUp(ctx context.Context, s *sandboxv1.Sandbox, c *nodeCall) (ctrl.Result, error) {
	key := client.ObjectKeyFromObject(s)
	var ge groupError
	if errors.As(c.err, &ge) {
		return r.waiting(ctx, s, "NetworkFailed", ge.Error(), 5*time.Second)
	}
	switch c.what {
	case "create":
		if c.err != nil {
			if status.Code(c.err) == codes.InvalidArgument || status.Code(c.err) == codes.AlreadyExists {
				return r.fail(ctx, s, "Refused", c.err.Error())
			}
			r.warn(s, ReasonCreateFailed, c.err)
			return r.waiting(ctx, s, "CreateFailed", c.err.Error(), 5*time.Second)
		}
		r.noteAt(s, corev1.EventTypeNormal, ReasonStarting, fmt.Sprintf("its pod of %s (node %s)", s.Status.Image, s.Status.Node), c.begin)
		r.comingUp(key, "started")
		r.Log.Info("sandbox creating", "namespace", s.Namespace, "name", s.Name, "node", s.Status.Node, "pod", s.Status.PodID)
		if c.note != s.Status.CredentialsVersion {
			_ = r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) { st.CredentialsVersion = c.note })
		}
	case "restore":
		if c.err != nil {
			r.warn(s, ReasonRestoreFailed, c.err)
			return r.waiting(ctx, s, "RestoreFailed", c.err.Error(), 5*time.Second)
		}
		resp, _ := c.res.(*podv1.RestorePodResponse)
		r.noteAt(s, corev1.EventTypeNormal, ReasonRestoring, restoringMessage(s), c.begin)
		r.comingUp(key, "restored")
		a := r.act(key)
		r.mu.Lock()
		if resp.GetMemoryRestored() {
			a.upNote = "with its memory"
		} else {
			a.upNote = "cold boot: " + resp.GetReason()
		}
		r.mu.Unlock()
		if !resp.GetMemoryRestored() {
			if err := r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) {
				setCondition(st, "MemoryRestored", false, "ColdBoot", resp.GetReason())
			}); err != nil {
				return ctrl.Result{}, err
			}
		}
		r.Log.Info("sandbox restoring", "namespace", s.Namespace, "name", s.Name, "node", s.Status.Node,
			"memory", resp.GetMemoryRestored(), "reason", resp.GetReason())
	case "resume":
		if c.err != nil {
			r.warn(s, ReasonResumeFailed, c.err)
			return r.waiting(ctx, s, "ResumeFailed", c.err.Error(), 5*time.Second)
		}
		r.noteAt(s, corev1.EventTypeNormal, ReasonResuming, "node "+s.Status.Node, c.begin)
		r.comingUp(key, "resumed")
	}
	return ctrl.Result{RequeueAfter: time.Second}, nil
}

// maxStartRetries is how many new pods a sandbox that never ran gets after
// one failed at its start, three attempts in all; startBackoff the wait
// before the first new pod, doubled for the next.
const (
	maxStartRetries = 2
	startBackoff    = time.Second
)

// retryStart gives a sandbox that never ran a new pod after its pod
// failed at its start, a fault of the node's that the next attempt may
// not meet (feosd's TAP device busy, its VMM killed at its start): the
// failed pod is deleted, and once the node confirmed it the sandbox gets
// a new pod ID, which the pass after its backoff creates (retryWait). A
// sandbox that ran fails as before; so does the last attempt.
func (r *Reconciler) retryStart(ctx context.Context, s *sandboxv1.Sandbox, reason string) (ctrl.Result, error) {
	key := client.ObjectKeyFromObject(s)
	failed := s.Status.PodID
	a := r.act(key)
	r.mu.Lock()
	// Until the new pod ID is written, the pod's ID is the failed one's,
	// which no pass creates again (retrying), whatever the node says of it.
	a.failedPod, a.failedReason = failed, reason
	r.mu.Unlock()
	done, err := r.deletePod(ctx, s, s.Status.Node, failed, true)
	if !done {
		return ctrl.Result{RequeueAfter: deleteLook}, nil
	}
	if err != nil {
		r.Log.Warn("delete a pod that failed at its start", "namespace", s.Namespace, "name", s.Name, "node", s.Status.Node, "err", err)
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	n := s.Status.StartRetries + 1
	wait := startBackoff << (n - 1)
	r.mu.Lock()
	a.retryAt = time.Now().Add(wait)
	r.mu.Unlock()
	msg := fmt.Sprintf("attempt %d of %d in %v: pod %s failed at its start: %s (node %s)", n+1, maxStartRetries+1, wait,
		failed, reason, s.Status.Node)
	r.Log.Warn("sandbox's start tried again", "namespace", s.Namespace, "name", s.Name, "node", s.Status.Node,
		"pod", failed, "attempt", n+1, "reason", reason)
	r.note(s, corev1.EventTypeWarning, ReasonStartRetried, msg)
	if err := r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) {
		st.PodID = podid.Mint().String()
		st.StartRetries = n
		setCondition(st, "Ready", false, "StartRetried", msg)
	}); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: wait}, nil
}

// retrying reports whether the sandbox's pod is one that failed at its
// start, which retryStart replaces, and why it failed.
func (r *Reconciler) retrying(key types.NamespacedName, s *sandboxv1.Sandbox) (string, bool) {
	a := r.act(key)
	r.mu.Lock()
	defer r.mu.Unlock()
	return a.failedReason, a.failedPod != "" && a.failedPod == s.Status.PodID
}

// retryWait is how long a sandbox that got a new pod after a failed start
// still waits before it is created.
func (r *Reconciler) retryWait(key types.NamespacedName) time.Duration {
	a := r.act(key)
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Until(a.retryAt)
}

func (r *Reconciler) running(ctx context.Context, s *sandboxv1.Sandbox) (ctrl.Result, error) {
	// A pause that runs beside the workers is waited for; one that ended is
	// taken.
	if call, ended := r.called(client.ObjectKeyFromObject(s), callSuspend, s.Status.Node, s.Status.PodID); call != nil {
		if !ended {
			return ctrl.Result{RequeueAfter: callLook}, nil
		}
		return r.pauseTaken(ctx, s, call, r.draining(ctx, s.Status.Node))
	}
	c, err := r.conn(ctx, s.Status.Node)
	if err != nil {
		if r.lost(ctx, s.Status.Node) {
			return r.giveUp(ctx, s)
		}
		return r.waiting(ctx, s, "NodeUnavailable", err.Error(), resync)
	}
	info, err := pods(c).GetPod(ctx, &podv1.GetPodRequest{PodId: s.Status.PodID})
	if notFound(err) {
		return ctrl.Result{}, r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) {
			st.Phase = sandboxv1.PhaseLost
			setCondition(st, "Ready", false, "PodGone", "the node has no pod of the sandbox")
		})
	}
	if err != nil {
		return ctrl.Result{RequeueAfter: resync}, nil
	}
	r.recordBake(ctx, s.Status.Node, info)
	switch info.GetState() {
	case podv1.PodState_POD_STATE_FAILED, podv1.PodState_POD_STATE_STOPPED:
		return r.fail(ctx, s, "PodFailed", info.GetReason())
	case podv1.PodState_POD_STATE_SUSPENDED:
		return ctrl.Result{RequeueAfter: resync}, r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) {
			st.Phase = sandboxv1.PhasePaused
			st.LastActiveTime = r.lastActive(s)
		})
	}
	if err := r.pushCredentials(ctx, pods(c), s); err != nil {
		_ = r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) {
			setCondition(st, "CredentialsServed", false, "CredentialsUnavailable", err.Error())
		})
	} else if len(s.Status.Resolved.Credentials) > 0 {
		if c := meta.FindStatusCondition(s.Status.Conditions, "CredentialsServed"); c == nil || c.Status != metav1.ConditionTrue {
			_ = r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) { setCondition(st, "CredentialsServed", true, "Served", "") })
		}
	}
	if c := meta.FindStatusCondition(s.Status.Conditions, "Ready"); c == nil || c.Status != metav1.ConditionTrue {
		if err := r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) { setCondition(st, "Ready", true, "Running", "") }); err != nil {
			return ctrl.Result{}, err
		}
	}
	idle := s.Status.Resolved.Idle
	drain := r.draining(ctx, s.Status.Node)
	// It pauses after pauseAfter, and on the way to the object store after
	// hibernateAfter even when that comes first.
	if drain || (idle != nil && idle.PauseAfter != nil && r.idle(s) >= idle.PauseAfter.Duration) ||
		(idle != nil && idle.HibernateAfter != nil && r.idle(s) >= idle.HibernateAfter.Duration) {
		why := "idle for " + roundDuration(r.idle(s)).String()
		if drain {
			why = "its node drains"
		}
		a := r.act(client.ObjectKeyFromObject(s))
		r.mu.Lock()
		// A call meanwhile waits for the pause, and resumes the sandbox then
		// (wakeStep), rather than reach a pod that is being suspended.
		a.suspended = true
		r.mu.Unlock()
		req := &podv1.SuspendPodRequest{PodId: s.Status.PodID}
		nc, done := r.beside(ctx, s, callSuspend, s.Status.Node, s.Status.PodID, "", why, true, func(ctx context.Context) (any, error) {
			ctx, cancel := context.WithTimeout(ctx, callTimeout)
			defer cancel()
			return pods(c).SuspendPod(ctx, req)
		})
		if !done {
			return ctrl.Result{RequeueAfter: callLook}, nil
		}
		return r.pauseTaken(ctx, s, nc, drain)
	}
	return ctrl.Result{RequeueAfter: nextLook(r.idle(s), idle)}, nil
}

// pauseTaken goes on from the outcome of a running sandbox's pause, as the
// pass that waited for it would have: Paused, or the pause tried again.
func (r *Reconciler) pauseTaken(ctx context.Context, s *sandboxv1.Sandbox, c *nodeCall, drain bool) (ctrl.Result, error) {
	a := r.act(client.ObjectKeyFromObject(s))
	if c.err != nil {
		r.mu.Lock()
		a.suspended = false
		r.mu.Unlock()
		if drain {
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
		r.Log.Warn("pause a sandbox", "namespace", s.Namespace, "name", s.Name, "err", c.err)
		r.warn(s, ReasonPauseFailed, c.err)
		return ctrl.Result{RequeueAfter: resync}, nil
	}
	r.Log.Info("sandbox paused", "namespace", s.Namespace, "name", s.Name, "idle", r.idle(s).Round(time.Second).String(), "drain", drain)
	r.noteAt(s, corev1.EventTypeNormal, ReasonPausing, c.note+" (node "+s.Status.Node+")", c.begin)
	after := resync
	if drain {
		after = time.Second
	}
	return ctrl.Result{RequeueAfter: after}, r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) {
		st.Phase = sandboxv1.PhasePaused
		st.LastActiveTime = r.lastActive(s)
		setCondition(st, "Ready", false, "Paused", "idle; the next call resumes it")
	})
}

// nextLook is when to look at a running sandbox again: after resync, or
// when its pauseAfter or hibernateAfter is up if that comes first, so that
// an idle time shorter than resync is kept to the second.
func nextLook(idleFor time.Duration, idle *sandboxv1.Idle) time.Duration {
	after := resync
	if idle == nil {
		return after
	}
	for _, d := range []*metav1.Duration{idle.PauseAfter, idle.HibernateAfter} {
		if d == nil {
			continue
		}
		if left := d.Duration - idleFor + 100*time.Millisecond; left < after {
			after = max(left, 100*time.Millisecond)
		}
	}
	return after
}

func (r *Reconciler) paused(ctx context.Context, s *sandboxv1.Sandbox) (ctrl.Result, error) {
	if r.lost(ctx, s.Status.Node) {
		return r.giveUp(ctx, s)
	}
	key := client.ObjectKeyFromObject(s)
	idle := s.Status.Resolved.Idle
	a := r.act(key)
	r.mu.Lock()
	hibernating := a.hibernating
	r.mu.Unlock()
	drain := r.draining(ctx, s.Status.Node)
	if !hibernating && !drain && (idle == nil || idle.HibernateAfter == nil || r.idle(s) < idle.HibernateAfter.Duration) {
		return ctrl.Result{RequeueAfter: resync}, nil
	}
	// The start of a hibernation that runs beside the workers is waited
	// for; one that ended is taken.
	if call, ended := r.called(key, callHibernate, s.Status.Node, s.Status.PodID); call != nil {
		if !ended {
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
		return r.hibernateTaken(ctx, s, call)
	}
	c, err := r.conn(ctx, s.Status.Node)
	if err != nil {
		if r.lost(ctx, s.Status.Node) {
			return r.giveUp(ctx, s)
		}
		return r.waiting(ctx, s, "NodeUnavailable", err.Error(), resync)
	}
	info, err := pods(c).GetPod(ctx, &podv1.GetPodRequest{PodId: s.Status.PodID})
	if err != nil {
		return ctrl.Result{RequeueAfter: resync}, nil
	}
	switch info.GetState() {
	case podv1.PodState_POD_STATE_HIBERNATED:
		ck := info.GetCheckpoint()
		if ck.GetHeadKey() == "" {
			return r.fail(ctx, s, "NoCheckpoint", "the node hibernated the pod without a checkpoint")
		}
		store := ""
		if rep, ok := r.Fleet.Fresh(s.Status.Node); ok {
			store = rep.Telemetry.GetObjectStoreId()
		}
		r.mu.Lock()
		a.hibernating = false
		since, memBytes, diskBytes := a.hibernateSince, a.hibernateMemory, a.hibernateDisk
		a.hibernateSince, a.hibernateMemory, a.hibernateDisk = time.Time{}, 0, 0
		r.mu.Unlock()
		r.Log.Info("sandbox hibernated", "namespace", s.Namespace, "name", s.Name, "head", ck.GetHeadKey(), "memory", ck.GetMemory())
		msg := hibernatedMessage(ck.GetHeadKey(), ck.GetMemory(), store, memBytes, diskBytes, since)
		return ctrl.Result{RequeueAfter: resync}, r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) {
			now := metav1.Now()
			st.Phase = sandboxv1.PhaseHibernated
			st.Checkpoint = &sandboxv1.Checkpoint{HeadKey: ck.GetHeadKey(), Epoch: ck.GetEpoch(), Memory: ck.GetMemory(), ObjectStore: store, Time: &now}
			if idle != nil && idle.ExpireAfter != nil {
				st.ExpiresAt = &metav1.Time{Time: r.lastActive(s).Add(idle.ExpireAfter.Duration)}
			}
			setCondition(st, "Ready", false, "Hibernated", msg)
		})
	case podv1.PodState_POD_STATE_SUSPENDED:
		if hibernating {
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
		r.mu.Lock()
		// Asked: a call meanwhile waits for its restore (wakeStep).
		a.hibernating = true
		r.mu.Unlock()
		req := &podv1.HibernatePodRequest{PodId: s.Status.PodID, NoAbandon: drain,
			RequestId: string(s.UID) + "-" + fmt.Sprint(time.Now().Unix())}
		note := ""
		if drain {
			note = "drain"
		}
		nc, done := r.beside(ctx, s, callHibernate, s.Status.Node, s.Status.PodID, "", note, true, func(ctx context.Context) (any, error) {
			ctx, cancel := context.WithTimeout(ctx, callTimeout)
			defer cancel()
			return pods(c).HibernatePod(ctx, req)
		})
		if !done {
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
		return r.hibernateTaken(ctx, s, nc)
	case podv1.PodState_POD_STATE_RUNNING:
		return ctrl.Result{RequeueAfter: resync}, r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) { st.Phase = sandboxv1.PhaseRunning })
	}
	return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
}

// hibernateTaken goes on from the outcome of the start of a paused
// sandbox's hibernation, as the pass that waited for it would have.
func (r *Reconciler) hibernateTaken(ctx context.Context, s *sandboxv1.Sandbox, c *nodeCall) (ctrl.Result, error) {
	a := r.act(client.ObjectKeyFromObject(s))
	if c.err != nil {
		r.mu.Lock()
		a.hibernating = false
		r.mu.Unlock()
		r.Log.Warn("hibernate a sandbox", "namespace", s.Namespace, "name", s.Name, "err", c.err)
		r.warn(s, ReasonHibernateFailed, c.err)
		return ctrl.Result{RequeueAfter: resync}, nil
	}
	resp, _ := c.res.(*podv1.HibernatePodResponse)
	drain := c.note == "drain"
	r.mu.Lock()
	a.hibernating = true
	a.hibernateSince, a.hibernateMemory, a.hibernateDisk = c.begin, resp.GetMemoryBytes(), resp.GetDiskBytes()
	r.mu.Unlock()
	r.noteAt(s, corev1.EventTypeNormal, ReasonHibernating, hibernatingMessage(resp.GetMemoryBytes(), resp.GetDiskBytes(), drain), c.begin)
	r.Log.Info("sandbox hibernating", "namespace", s.Namespace, "name", s.Name, "drain", drain)
	return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
}

// expired deletes an expired sandbox's object after the retention.
func (r *Reconciler) expired(ctx context.Context, s *sandboxv1.Sandbox) (ctrl.Result, error) {
	if r.Retention <= 0 {
		return ctrl.Result{}, nil
	}
	since := s.CreationTimestamp.Time
	if c := meta.FindStatusCondition(s.Status.Conditions, "Ready"); c != nil {
		since = c.LastTransitionTime.Time
	}
	if left := r.Retention - time.Since(since); left > 0 {
		return ctrl.Result{RequeueAfter: left}, nil
	}
	r.Log.Info("expired sandbox deleted after its retention", "namespace", s.Namespace, "name", s.Name)
	return ctrl.Result{}, client.IgnoreNotFound(r.C.Delete(ctx, s))
}

func (r *Reconciler) hibernated(ctx context.Context, s *sandboxv1.Sandbox) (ctrl.Result, error) {
	if s.Status.ExpiresAt == nil || time.Now().Before(s.Status.ExpiresAt.Time) {
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}
	// Its record goes from its node first, whatever the node answers; a
	// call meanwhile waits (wakeStep), and finds it expired.
	if done, _ := r.deletePod(ctx, s, s.Status.Node, s.Status.PodID, true); !done {
		return ctrl.Result{RequeueAfter: deleteLook}, nil
	}
	r.Log.Info("sandbox expired", "namespace", s.Namespace, "name", s.Name)
	return ctrl.Result{}, r.setStatus(ctx, s, func(st *sandboxv1.SandboxStatus) {
		st.Phase = sandboxv1.PhaseExpired
		setCondition(st, "Ready", false, "Expired", "idle for longer than its expiry")
	})
}

// deleteTimeout bounds a pod's deletion on its node. With one worker, a
// deletion that hung on its node, behind a disk whose reads never ended,
// held every sandbox of the cluster until the controller restarted; with
// several it holds a goroutine (deletes.go). One that runs out is tried
// again, as a deletion that failed.
const deleteTimeout = time.Minute

// deleteOn deletes a pod from a node, if the node is there to ask.
func (r *Reconciler) deleteOn(ctx context.Context, node, podID string, s *sandboxv1.Sandbox) error {
	if node == "" || podID == "" {
		return nil
	}
	c, err := r.conn(ctx, node)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, deleteTimeout)
	defer cancel()
	if _, err := pods(c).DeletePod(ctx, &podv1.DeletePodRequest{PodId: podID}); err != nil && !notFound(err) {
		return fmt.Errorf("delete pod %s on %s: %w", podID, node, err)
	}
	if s != nil {
		deleteGroup(ctx, c, s)
	}
	return nil
}

// finalize deletes a deleted sandbox's pod from its node and lets the
// sandbox go once the node confirmed it (a pod the node does not have
// counts), or once the node is gone.
func (r *Reconciler) finalize(ctx context.Context, s *sandboxv1.Sandbox) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(s, Finalizer) {
		return ctrl.Result{}, nil
	}
	a := r.act(client.ObjectKeyFromObject(s))
	r.mu.Lock()
	stale := a.finalized == s.UID
	r.mu.Unlock()
	if stale {
		// Its finalizer is gone already; the cache has not seen it yet.
		return ctrl.Result{}, nil
	}
	if r.changing(client.ObjectKeyFromObject(s), s.Status.Node, s.Status.PodID) {
		// A create, restore, resume, pause or hibernation of its pod runs
		// beside the workers: its deletion comes after it, or a create that
		// ends after the deletion would leave the pod on its node.
		return ctrl.Result{RequeueAfter: callLook}, nil
	}
	done, err := r.deletePod(ctx, s, s.Status.Node, s.Status.PodID, true)
	if !done {
		return ctrl.Result{RequeueAfter: deleteLook}, nil
	}
	if err != nil {
		// A node that is gone takes its pods with it; one that is there
		// and does not answer is asked again.
		var n sandboxv1.SandboxNode
		if gerr := r.C.Get(ctx, client.ObjectKey{Name: s.Status.Node}, &n); gerr == nil && n.Status.Ready {
			r.Log.Warn("delete a sandbox's pod", "namespace", s.Namespace, "name", s.Name, "err", err)
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
	}
	r.deleteInterceptCA(ctx, s)
	r.Log.Info("sandbox deleted", "namespace", s.Namespace, "name", s.Name)
	controllerutil.RemoveFinalizer(s, Finalizer)
	if err := r.C.Update(ctx, s); err != nil {
		return ctrl.Result{}, err
	}
	r.mu.Lock()
	a.finalized = s.UID
	r.mu.Unlock()
	return ctrl.Result{}, nil
}

// ErrGone is a sandbox that cannot be woken: expired, failed or lost.
var ErrGone = errors.New("the sandbox cannot be called")

// wakeTick is how often a call that waits for its sandbox looks again
// without news of it. The cache's change of the sandbox wakes it at once;
// what it waits for is not always the sandbox's own, as its node's
// connection or drain.
var wakeTick = 500 * time.Millisecond

// Wake brings a sandbox to running for a call and returns it then: a
// paused one is resumed here, a hibernated one restored by its
// reconciler, a pending one waited for (ADR 0070).
func (r *Reconciler) Wake(ctx context.Context, key types.NamespacedName) (*sandboxv1.Sandbox, error) {
	start := time.Now()
	for {
		// Subscribed before the look: a change between the two is not lost.
		changed, stop := r.changes.next(key)
		s, done, err := r.wakeStep(ctx, key)
		// A sandbox made a moment ago may not be in the cache yet: the API
		// is asked before the call is refused.
		if apierrors.IsNotFound(err) && time.Since(start) < 5*time.Second {
			var o sandboxv1.Sandbox
			if gerr := r.API.Get(ctx, key, &o); gerr == nil {
				err = nil
			}
		}
		if done || err != nil {
			stop()
			return s, err
		}
		ok := awaitChange(ctx, changed)
		stop()
		if !ok {
			return nil, fmt.Errorf("the sandbox did not come up in time: %w", ctx.Err())
		}
	}
}

// awaitChange waits for the sandbox's change, the tick or the caller's
// end, whichever comes first; false: the caller's end.
func awaitChange(ctx context.Context, changed <-chan struct{}) bool {
	tick := time.NewTimer(wakeTick)
	defer tick.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-changed:
	case <-tick.C:
	}
	return true
}

func (r *Reconciler) wakeStep(ctx context.Context, key types.NamespacedName) (*sandboxv1.Sandbox, bool, error) {
	unlock := r.locks.lock(key)
	defer unlock()
	var s sandboxv1.Sandbox
	if err := r.C.Get(ctx, key, &s); err != nil {
		return nil, false, err
	}
	r.observe(&s)
	switch s.Status.Phase {
	case sandboxv1.PhaseRunning:
		// A pause the reconciler made a moment ago, before the call
		// counted, may not be in the cache yet: the call waits for it and
		// resumes the sandbox then, rather than reach a suspended pod.
		a := r.act(key)
		r.mu.Lock()
		stale := a.suspended
		r.mu.Unlock()
		if stale {
			return &s, false, nil
		}
		return &s, true, nil
	case sandboxv1.PhaseExpired, sandboxv1.PhaseFailed, sandboxv1.PhaseLost:
		msg := string(s.Status.Phase)
		if c := meta.FindStatusCondition(s.Status.Conditions, "Ready"); c != nil && c.Message != "" {
			msg += ": " + c.Message
		}
		return &s, true, fmt.Errorf("%w: %s", ErrGone, msg)
	case sandboxv1.PhasePaused:
		a := r.act(key)
		r.mu.Lock()
		hibernating := a.hibernating
		r.mu.Unlock()
		if hibernating || r.draining(ctx, s.Status.Node) {
			// It leaves its node: the call waits for its restore elsewhere.
			r.trigger(&s)
			return &s, false, nil
		}
		c, err := r.conn(ctx, s.Status.Node)
		if err != nil {
			return &s, false, nil
		}
		if err := putGroup(ctx, c, &s); err != nil {
			return &s, false, nil
		}
		start := time.Now()
		if _, err := pods(c).ResumePod(ctx, &podv1.ResumePodRequest{PodId: s.Status.PodID}); err != nil && status.Code(err) != codes.FailedPrecondition {
			r.warn(&s, ReasonResumeFailed, err)
			return &s, true, fmt.Errorf("resume: %w", err)
		}
		r.Log.Info("sandbox resumed", "namespace", s.Namespace, "name", s.Name)
		r.noteAt(&s, corev1.EventTypeNormal, ReasonResuming, "for a call (node "+s.Status.Node+")", start)
		err = r.setStatusAfter(ctx, &s, sandboxv1.PhasePaused, sandboxv1.PhaseRunning, func(st *sandboxv1.SandboxStatus) {
			st.Phase = sandboxv1.PhaseRunning
			st.LastActiveTime = &metav1.Time{Time: time.Now()}
			setCondition(st, "Ready", true, "Running", "resumed for a call in "+roundDuration(time.Since(start)).String())
		})
		return &s, err == nil, err
	case sandboxv1.PhaseHibernated:
		if r.deleting(key, s.Status.Node, s.Status.PodID) {
			// It expires: its record is being deleted from its node, and the
			// call finds it expired then.
			r.trigger(&s)
			return &s, false, nil
		}
		a := r.act(key)
		r.mu.Lock()
		a.restoreFrom = s.Status.Node
		if a.upHow == "" {
			a.upHow, a.upSince = "restored", time.Now()
		}
		r.mu.Unlock()
		// The same node if it can, which keeps the record; another one
		// otherwise (place). Kept on its node, it books that node's memory
		// again, beside the placements.
		node := s.Status.Node
		if !r.usable(node) {
			node = ""
		} else {
			unlock := r.lockPlacement()
			r.book(&s, node, memoryOf(s.Status.Resolved))
			unlock()
		}
		if err := r.setStatus(ctx, &s, func(st *sandboxv1.SandboxStatus) {
			st.Phase = sandboxv1.PhasePending
			st.Node = node
			setCondition(st, "Ready", false, "Restoring", "restored from the object store for a call")
		}); err != nil {
			return &s, false, nil
		}
		r.trigger(&s)
		return &s, false, nil
	default:
		r.trigger(&s)
		return &s, false, nil
	}
}

// Target returns the node's connection and the pod of a running sandbox.
func (r *Reconciler) Target(ctx context.Context, s *sandboxv1.Sandbox) (grpc.ClientConnInterface, error) {
	return r.conn(ctx, s.Status.Node)
}

func logLabels(s *sandboxv1.Sandbox) map[string]string {
	return map[string]string{"namespace": s.Namespace, "sandbox": s.Name, "kind": "sandbox"}
}
