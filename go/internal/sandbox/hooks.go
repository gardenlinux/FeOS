// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	podv1 "github.com/gardenlinux/feos/go/gen/feos/pod/v1"
	"github.com/gardenlinux/feos/go/internal/model"
	"github.com/gardenlinux/feos/go/internal/podid"
	"github.com/gardenlinux/feos/go/internal/store"
)

// What the environments (ADR 0018) hook into the engine. An instance row
// of an environment (sandboxes.instance) is a sandbox to the engine; its pod is built from its pod_template, whose secrets the
// SecretResolver unseals, and the PrepareHook puts on the node what the
// pod needs before the pod call (its security groups, its volume).

// SecretResolver returns the value of version version of the secret name
// of the row's environment, or of its job when the row is a project's
// job's pod (ADR 0018), for a pod template's env (model.TemplateValue and
// its parts) and image credentials. An error fails the op before any pod
// call.
type SecretResolver func(ctx context.Context, row store.Sandbox, name string, version int) (string, error)

// PrepareHook prepares node for the op of kind on the row sb, which has a
// pod template: called in execute once the op has its connection to node
// and before the pod call (CreatePod, StartPod, ResumePod, RestorePod),
// and inside callRepair before its pod calls. A node that is not
// connected never reaches the hook: its op rolls back without a cause. An
// error before the pod call means nothing was sent: the op rolls back
// with the error as its cause, and only an error that wraps ErrNodeUnfit
// (and not model.ErrNodeUnavailable) puts the node of an unpinned create
// on avoid_nodes. Inside callRepair it counts as sent and as no call made
// (the observation decides).
type PrepareHook func(ctx context.Context, node string, sb store.Sandbox, kind OpKind) error

// LogRedactor returns the values the node replaces in the lines it ships
// of the pod of row, which has log labels (CreatePodRequest.log_redact,
// ADR 0026): asked before every create, never stored. An error fails the
// create before any pod call.
type LogRedactor func(ctx context.Context, row store.Sandbox) ([]string, error)

// ErrNodeUnfit is what a PrepareHook's error wraps when the node itself
// cannot take the pod (a volume the node refuses to create, one in use by
// another pod or failed there): a fresh unpinned create then avoids the
// node, as a create the node refused does (placementFailure). Any other
// hook error may pass (a node that went away, a transient RPC or database
// error) and is a plain rollback: avoiding the node for it would leave a
// single-node system unplaceable, since only a run clears avoid_nodes.
var ErrNodeUnfit = errors.New("the node cannot take the pod")

// engineHooks are the hooks the server sets after the engine and the
// environments both exist.
type engineHooks struct {
	mu      sync.Mutex
	secrets SecretResolver
	prepare PrepareHook
	redact  LogRedactor
	access  func(ctx context.Context, pinned string, auth model.RegistryCredentials) error
	http    HTTPBindings
}

// SetSecretResolver sets what a pod template's secrets are unsealed with;
// nil: a template that names a secret fails its op.
func (e *Engine) SetSecretResolver(r SecretResolver) {
	e.hooks.mu.Lock()
	defer e.hooks.mu.Unlock()
	e.hooks.secrets = r
}

// SetImageAccess replaces the registries (ADR 0025): the question before
// every create is access's, nil a yes, and no pull token is asked for, so
// the guest pulls anonymously. For tests and test clusters whose images
// name no registry that answers; nil keeps the registries as they are.
func (e *Engine) SetImageAccess(access func(ctx context.Context, pinned string, auth model.RegistryCredentials) error) {
	if access == nil {
		return
	}
	e.hooks.mu.Lock()
	defer e.hooks.mu.Unlock()
	e.hooks.access = access
}

// imagePullToken gets the guest's pull token: none when SetImageAccess
// replaced the registries, else the registry's.
func (e *Engine) imagePullToken() func(ctx context.Context, pinned string, auth model.RegistryCredentials) (string, error) {
	e.hooks.mu.Lock()
	defer e.hooks.mu.Unlock()
	if e.hooks.access != nil {
		return func(context.Context, string, model.RegistryCredentials) (string, error) { return "", nil }
	}
	return e.pullToken
}

// imageAccess is the question before a create: SetImageAccess's, or the
// registry's.
func (e *Engine) imageAccess() func(ctx context.Context, pinned string, auth model.RegistryCredentials) error {
	e.hooks.mu.Lock()
	defer e.hooks.mu.Unlock()
	if e.hooks.access != nil {
		return e.hooks.access
	}
	return e.checkImage
}

// SetPrepareHook sets the hook that prepares a node for an op on a row
// with a pod template; nil: none.
func (e *Engine) SetPrepareHook(h PrepareHook) {
	e.hooks.mu.Lock()
	defer e.hooks.mu.Unlock()
	e.hooks.prepare = h
}

// SetLogRedactor sets what a create with log labels asks for the values
// its node redacts; nil: none are named.
func (e *Engine) SetLogRedactor(r LogRedactor) {
	e.hooks.mu.Lock()
	defer e.hooks.mu.Unlock()
	e.hooks.redact = r
}

// logRedactor is the redactor SetLogRedactor set, or nil.
func (e *Engine) logRedactor() LogRedactor {
	e.hooks.mu.Lock()
	defer e.hooks.mu.Unlock()
	return e.hooks.redact
}

// secretResolver is the resolver SetSecretResolver set, or nil.
func (e *Engine) secretResolver() SecretResolver {
	e.hooks.mu.Lock()
	defer e.hooks.mu.Unlock()
	return e.hooks.secrets
}

// OpHook is a test's hook in an op's begin: it gets the sandbox and the
// op's kind.
type OpHook func(ctx context.Context, id podid.ID, kind OpKind)

// AdmitHook is a test's hook in a hold's admission: it gets the sandbox.
type AdmitHook func(ctx context.Context, id podid.ID)

// testHooks are the hooks the tests set, also while the engine runs.
type testHooks struct {
	mu       sync.Mutex
	preBegin OpHook
	begin    OpHook
	admit    AdmitHook
}

// SetPreBeginHook sets the hook that runs in Start right before an op's
// begin transaction, after Before begin; nil: none. Tests let another
// instance act between a caller's read and its begin there, or see that
// an op begins.
func (e *Engine) SetPreBeginHook(h OpHook) {
	e.testHooks.mu.Lock()
	defer e.testHooks.mu.Unlock()
	e.testHooks.preBegin = h
}

// SetBeginHook sets the hook that runs inside a fresh begin's transaction
// after the row is locked, before its rechecks; nil: none. Tests delay or
// hold the begin there, and the row's lock with it.
func (e *Engine) SetBeginHook(h OpHook) {
	e.testHooks.mu.Lock()
	defer e.testHooks.mu.Unlock()
	e.testHooks.begin = h
}

// SetAdmitHook sets the hook that runs inside a hold's admission
// (Acquire's transaction) after the row is locked; nil: none. Tests delay
// or hold the admission there, and the row's lock with it.
func (e *Engine) SetAdmitHook(h AdmitHook) {
	e.testHooks.mu.Lock()
	defer e.testHooks.mu.Unlock()
	e.testHooks.admit = h
}

// preBeginHook is the hook SetPreBeginHook set, or nil.
func (e *Engine) preBeginHook() OpHook {
	e.testHooks.mu.Lock()
	defer e.testHooks.mu.Unlock()
	return e.testHooks.preBegin
}

// beginHook is the hook SetBeginHook set, or nil.
func (e *Engine) beginHook() OpHook {
	e.testHooks.mu.Lock()
	defer e.testHooks.mu.Unlock()
	return e.testHooks.begin
}

// admitHook is the hook SetAdmitHook set, or nil.
func (e *Engine) admitHook() AdmitHook {
	e.testHooks.mu.Lock()
	defer e.testHooks.mu.Unlock()
	return e.testHooks.admit
}

// prepareHook is the hook SetPrepareHook set, or nil.
func (e *Engine) prepareHook() PrepareHook {
	e.hooks.mu.Lock()
	defer e.hooks.mu.Unlock()
	return e.hooks.prepare
}

// Restart restarts the pod of a running sandbox, for an environment's
// instance whose container exited: a repair op with the trigger "restart",
// which the precheck allows for any running row and which skips the
// repair's recheck (callRepair's StopPod and StartPod; a row with volumes
// never takes the DeletePod and RestorePod branch). reason is the op's
// description. It returns once the op began; the op's outcome arrives as
// the row's state.
func (e *Engine) Restart(ctx context.Context, id podid.ID, reason string) error {
	row, err := e.st.GetSandbox(ctx, id)
	if err != nil {
		return err
	}
	if row.Op != "" {
		return errorf(model.ErrBusy, "an op %s of instance %s is in flight", row.Op, row.OpOwner)
	}
	if row.ClientState != model.StateRunning {
		return errorf(model.ErrPrecondition, "sandbox %s is %s: no restart", id, row.ClientState)
	}
	h, err := e.runner.Start(ctx, id, OpIntent{Kind: OpRepair, Trigger: TriggerRestart, Target: row.Node,
		Incarnation: row.Incarnation, Gen: row.Gen, reason: reason})
	if err != nil {
		return err
	}
	if h.kind != OpRepair || h.trigger != TriggerRestart {
		// This instance's op of another kind, begun after the read.
		return errorf(model.ErrBusy, "an op %s is in flight", h.kind)
	}
	return nil
}

// StopPod stops the pod of a running row for good, for an environment's
// instance that goes once its traffic drained: a stop op (StopPod), whose
// node sends the containers SIGTERM and gives them the pod's stop grace
// (store.Sandbox.StopGrace) before its microVM ends. The row stays
// running, booked and in its groups while the containers drain, and is
// stopped once the pod has ended; the op's deadline covers the grace, and
// a takeover of it waits for the stop feosd runs. It returns once the op
// began (ErrBusy: an op in flight; ErrPrecondition: the row does not run;
// ErrNodeUnavailable: its node is not connected to this instance); the
// op's outcome arrives as the row's state.
func (e *Engine) StopPod(ctx context.Context, id podid.ID) error {
	row, err := e.st.GetSandbox(ctx, id)
	if err != nil {
		return err
	}
	if row.Op != "" {
		return errorf(model.ErrBusy, "an op %s of instance %s is in flight", row.Op, row.OpOwner)
	}
	if row.ClientState != model.StateRunning {
		return errorf(model.ErrPrecondition, "sandbox %s is %s: no stop", id, row.ClientState)
	}
	reason := "stopping: its containers have SIGTERM and the node's 10 s to exit"
	if g := row.StopGrace(); g > 0 {
		reason = fmt.Sprintf("stopping: its containers have SIGTERM and %d s to exit", int(g/time.Second))
	}
	h, err := e.runner.Start(ctx, id, OpIntent{Kind: OpStop, Trigger: TriggerStop, Target: row.Node,
		Incarnation: row.Incarnation, Gen: row.Gen, reason: reason})
	if err != nil {
		return err
	}
	if h.kind != OpStop {
		// This instance's op of another kind, begun after the read.
		return errorf(model.ErrBusy, "an op %s is in flight", h.kind)
	}
	return nil
}

// prepareError is a failure of what an op does before its pod call
// (prepareSpec, prepareNode): the prepare hook's, or the building of a
// create's pod spec. Nothing was sent: the op rolls back with it as its
// cause.
type prepareError struct {
	node string
	kind OpKind
	// hook: the prepare hook failed (the node's side); else the pod spec
	// (a secret that does not resolve).
	hook bool
	err  error
}

func (e *prepareError) Error() string {
	if e.hook {
		return fmt.Sprintf("prepare node %s for %s: %v", e.node, e.kind, e.err)
	}
	if e.kind == OpRestore {
		return fmt.Sprintf("prepare the restore: %v", e.err)
	}
	return fmt.Sprintf("build the pod spec for %s: %v", e.kind, e.err)
}

func (e *prepareError) Unwrap() error { return e.err }

// prepares reports whether the prepare hook runs before an op's pod call:
// the ops that bring a pod up (a repair calls it inside callRepair).
func prepares(k OpKind) bool {
	return k == OpCreate || k == OpStart || k == OpResume || k == OpRestore
}

// What an op does before its pod call, where a failure means that
// nothing was sent: a create builds its pod spec (prepareSpec: a secret
// that does not resolve fails it), the op gets its connection, then a row
// with a pod template has its node prepared by the prepare hook
// (prepareNode: create, start, resume, restore). The spec comes first, so
// that a create that cannot be sent leaves nothing on the node; the
// connection before the hook, so that a node that is not connected is a
// rollback without a cause and never the hook's failure.

// prepareSpec builds a create's pod spec, and the log's redactions of a
// create and a restore.
func (e *Engine) prepareSpec(ctx context.Context, h *OpHandle) error {
	if h.kind == OpRestore {
		if err := e.prepareRedact(ctx, h); err != nil {
			return &prepareError{node: h.target, kind: h.kind, err: err}
		}
		return nil
	}
	if h.kind != OpCreate {
		return nil
	}
	spec, err := e.podSpec(ctx, h.row)
	if err != nil {
		return &prepareError{node: h.target, kind: h.kind, err: err}
	}
	h.spec = spec
	if err := e.prepareHTTP(ctx, h); err != nil {
		return &prepareError{node: h.target, kind: h.kind, err: err}
	}
	if err := e.prepareRedact(ctx, h); err != nil {
		return &prepareError{node: h.target, kind: h.kind, err: err}
	}
	h.layers = e.imageLayers(ctx, h.row.ImageRef)
	// The guest's pull token, for a sandbox with image credentials: asked
	// for now, so that it lives the registry's whole life for the pull.
	auth, err := e.registryAuth(ctx, h.row)
	if err != nil {
		return &prepareError{node: h.target, kind: h.kind, err: err}
	}
	if h.pullToken, err = e.imagePullToken()(ctx, h.row.ImageRef, auth); err != nil {
		return &prepareError{node: h.target, kind: h.kind, err: fmt.Errorf("the image's pull token: %w", err)}
	}
	return nil
}

// prepareRedact asks for the values the node redacts of the lines it
// ships of a row with log labels (ADR 0026), anew at every create and
// restore, as the spec's secrets are.
func (e *Engine) prepareRedact(ctx context.Context, h *OpHandle) error {
	h.logRedact = nil
	r := e.logRedactor()
	if r == nil || len(h.row.LogLabels) == 0 {
		return nil
	}
	var err error
	if h.logRedact, err = r(ctx, h.row); err != nil {
		return fmt.Errorf("the log's redactions: %w", err)
	}
	return nil
}

// prepareNode runs the prepare hook before the pod call of an op that
// brings a pod up, for a row with a pod template.
func (e *Engine) prepareNode(ctx context.Context, h *OpHandle) error {
	if h.row.PodTemplate == nil || !prepares(h.kind) {
		return nil
	}
	return e.runPrepareHook(ctx, h)
}

// prepareRepair runs the prepare hook inside callRepair, before its pod
// calls, for a row with a pod template.
func (e *Engine) prepareRepair(ctx context.Context, h *OpHandle) error {
	if h.row.PodTemplate == nil {
		return nil
	}
	return e.runPrepareHook(ctx, h)
}

func (e *Engine) runPrepareHook(ctx context.Context, h *OpHandle) error {
	hook := e.prepareHook()
	if hook == nil {
		return nil
	}
	if err := hook(ctx, h.target, h.row, h.kind); err != nil {
		return &prepareError{node: h.target, kind: h.kind, hook: true, err: err}
	}
	return nil
}

// hasVolumes reports whether the row's pod has volumes: its repair never
// deletes and restores it, since a volume that a deleted pod released
// does not restore from the checkpoint.
func hasVolumes(sb store.Sandbox) bool {
	return sb.PodTemplate != nil && len(sb.PodTemplate.Volumes) > 0
}

// noteAddress records the address of the op's pod as its call answered it
// (CreatePod, RestorePod: the address is the pod's from its record on,
// before its microVM boots), so that the environments' security groups
// take it as a member while the pod comes up. Best effort: the op's finish
// writes the address it observes.
func (e *Engine) noteAddress(h *OpHandle, info *podv1.PodInfo) {
	if podIncarnation(info) != h.inc {
		return
	}
	addr := info.GetIpv6Address()
	if addr == "" || addr == h.row.Address {
		return
	}
	ctx, cancel := context.WithTimeout(e.bg, 10*time.Second)
	defer cancel()
	err := e.st.InTx(ctx, func(tx *store.Store) error {
		_, err := tx.SetSandboxAddress(ctx, h.id, h.inc, addr)
		return err
	})
	if err != nil {
		e.rl.warn("address", "cannot record a pod's address", "sandbox", h.id, "err", err)
	}
}

// ResolveImage pins an image to its digest as a sandbox's create does:
// "<registry>/<repo>@sha256:<linux/amd64 manifest digest>", asked with
// auth (anonymous when empty), honouring --deny-prefix, a tag cached for
// 60 s per asker. A digest reference is pinned without asking the
// registry.
func (e *Engine) ResolveImage(ctx context.Context, image string, auth model.RegistryCredentials) (string, error) {
	return e.resolveImage(ctx, image, auth)
}
