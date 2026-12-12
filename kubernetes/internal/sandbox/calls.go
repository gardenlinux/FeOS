// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// Event reasons beside the phases', which are the phase's name (setStatus).
const (
	// ReasonToolCall is one call: its tool, what it was called on (never
	// a file's content or a request's body), how it ended and who called.
	ReasonToolCall = "ToolCall"
	// ReasonToolCallsDropped: calls past the rate of ToolCall events, as
	// a count.
	ReasonToolCallsDropped = "ToolCallsDropped"
	// The beginning of an operation; the phase it ends in is its end, an
	// event of its own (setStatus): Starting, Restoring and Resuming end
	// in Running, Pausing in Paused, Hibernating in Hibernated.
	ReasonStarting    = "Starting"
	ReasonRestoring   = "Restoring"
	ReasonResuming    = "Resuming"
	ReasonPausing     = "Pausing"
	ReasonHibernating = "Hibernating"
	// Warnings of a step that failed and is tried again.
	ReasonCreateFailed    = "CreateFailed"
	ReasonPauseFailed     = "PauseFailed"
	ReasonResumeFailed    = "ResumeFailed"
	ReasonHibernateFailed = "HibernateFailed"
	ReasonRestoreFailed   = "RestoreFailed"
	// StartRetried: the pod of a sandbox that never ran failed at its
	// start, and the sandbox gets a new one (bringUp).
	ReasonStartRetried = "StartRetried"
)

// component reports the events of calls, as the EventRecorder of the
// manager does the others.
const component = "feos-controller-manager"

// A sandbox's ToolCall events: a burst of callBurst, then callRate a
// second; past it, calls are counted and dropped visibly.
const (
	callRate  = 2
	callBurst = 120
)

// Call is a call of the sandbox API's, as its event tells it.
type Call struct {
	Tool string
	// What the call was on, as the sandbox API describes it: a command, a
	// path, a pattern; never a file's content or a request's body.
	What     string
	Caller   string
	Failed   bool
	Err      string
	ExitCode int
	Duration time.Duration
}

// message: "bash: go test ./... → exit 1 in 4.2s, by system:serviceaccount:ns:agent".
func (c Call) message() string {
	msg := c.Tool
	if c.What != "" {
		msg += ": " + c.What
	}
	switch {
	case c.Failed:
		msg += " → failed in " + roundDuration(c.Duration).String()
		if c.Err != "" {
			msg += ": " + cutRunes(c.Err, 300)
		}
	default:
		msg += fmt.Sprintf(" → exit %d in %s", c.ExitCode, roundDuration(c.Duration))
	}
	if c.Caller != "" {
		msg += ", by " + c.Caller
	}
	return msg
}

// cutRunes cuts s to n runes at most, marking the cut.
func cutRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// Called records a call of the sandbox API's as a ToolCall event of its own.
func (r *Reconciler) Called(key types.NamespacedName, call Call) {
	a := r.act(key)
	r.mu.Lock()
	if a.callLimit == nil {
		a.callLimit = rate.NewLimiter(callRate, callBurst)
	}
	record := r.C != nil && a.callLimit.Allow()
	dropped := 0
	if record {
		dropped, a.callsDropped = a.callsDropped, 0
	} else if r.C != nil {
		a.callsDropped++
	}
	r.mu.Unlock()
	if !record {
		return
	}
	at := time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if dropped > 0 {
			r.callEvent(ctx, key, corev1.EventTypeWarning, ReasonToolCallsDropped,
				fmt.Sprintf("%d calls not recorded as events, past %d a second", dropped, callRate), at)
		}
		typ := corev1.EventTypeNormal
		if call.Failed {
			typ = corev1.EventTypeWarning
		}
		r.callEvent(ctx, key, typ, ReasonToolCall, call.message(), at)
	}()
}

// flushDropped records the calls dropped since the last ToolCall event,
// when the sandbox stops running.
func (r *Reconciler) flushDropped(s *sandboxv1.Sandbox) {
	a := r.act(client.ObjectKeyFromObject(s))
	r.mu.Lock()
	n := a.callsDropped
	a.callsDropped = 0
	r.mu.Unlock()
	if n > 0 {
		r.event(s, corev1.EventTypeWarning, ReasonToolCallsDropped,
			fmt.Sprintf("%d calls not recorded as events, past %d a second", n, callRate))
	}
}

// callEvent writes an event of a call with the client: one each, under a
// name of its own. The EventRecorder would fold calls of one tool into
// "combined from similar events" and drop them past its own rate without
// a word.
func (r *Reconciler) callEvent(ctx context.Context, key types.NamespacedName, typ, reason, msg string, at time.Time) {
	var s sandboxv1.Sandbox
	if err := r.C.Get(ctx, key, &s); err != nil {
		return
	}
	if err := r.C.Create(ctx, newEvent(&s, ".call.", typ, reason, msg, at)); err != nil && r.Log != nil {
		r.Log.Debug("call event", "sandbox", key.String(), "err", err)
	}
}

// newEvent is an event of the sandbox at the time, under a name of its
// own: the sandbox's, the infix and a random suffix.
func newEvent(s *sandboxv1.Sandbox, infix, typ, reason, msg string, at time.Time) *corev1.Event {
	t := metav1.NewTime(at)
	return &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{GenerateName: s.Name + infix, Namespace: s.Namespace},
		InvolvedObject: corev1.ObjectReference{
			APIVersion: sandboxv1.GroupVersion.String(), Kind: "Sandbox",
			Namespace: s.Namespace, Name: s.Name, UID: s.UID,
		},
		Reason: reason, Message: cutRunes(msg, 1000), Type: typ,
		FirstTimestamp: t, LastTimestamp: t, Count: 1, EventTime: metav1.NewMicroTime(at),
		Source:              corev1.EventSource{Component: component},
		ReportingController: component, ReportingInstance: instance(), Action: reason,
	}
}

// note records a step of the sandbox's life, now, as an event of its own
// written with the client. The recorder would fold an event that repeats
// an earlier one's message into it, with a count, and drop events past its
// rate: a sandbox that pauses and resumes all day repeats itself, and the
// time line of its life (the admin UI) needs each step. The write does not
// hold up the reconcile.
func (r *Reconciler) note(s *sandboxv1.Sandbox, typ, reason, msg string) {
	r.noteAt(s, typ, reason, msg, time.Now())
}

// noteAt is note at the given time, e.g. when the step began.
func (r *Reconciler) noteAt(s *sandboxv1.Sandbox, typ, reason, msg string, at time.Time) {
	if r.Events == nil || r.C == nil {
		return
	}
	ev := newEvent(s, ".", typ, reason, msg, at)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := r.C.Create(ctx, ev); err != nil && r.Log != nil {
			r.Log.Debug("event", "namespace", ev.Namespace, "sandbox", ev.InvolvedObject.Name, "reason", reason, "err", err)
		}
	}()
}

// instance is this replica's name, as its events report it.
func instance() string {
	h, _ := os.Hostname()
	return h
}

// event records an event of the sandbox, if there is a recorder.
func (r *Reconciler) event(s *sandboxv1.Sandbox, typ, reason, msg string) {
	if r.Events != nil {
		r.Events.Event(s, typ, reason, msg)
	}
}

// warn records a step that failed and is tried again. The recorder folds
// repeats into one event with a count.
func (r *Reconciler) warn(s *sandboxv1.Sandbox, reason string, err error) {
	r.event(s, corev1.EventTypeWarning, reason, err.Error())
}

// comingUp notes how a sandbox is coming up and since when: "started",
// "resumed" or "restored", for the message of its Running event.
func (r *Reconciler) comingUp(key types.NamespacedName, how string) {
	a := r.act(key)
	r.mu.Lock()
	defer r.mu.Unlock()
	if a.upHow == "" {
		a.upHow, a.upSince = how, time.Now()
	}
}

// cameUp returns how the sandbox came up and how long it took, e.g.
// "restored in 1.4s", and forgets it; empty when it is not known.
func (r *Reconciler) cameUp(key types.NamespacedName) string {
	a := r.act(key)
	r.mu.Lock()
	defer r.mu.Unlock()
	how, since, note := a.upHow, a.upSince, a.upNote
	a.upHow, a.upNote = "", ""
	if how == "" {
		return ""
	}
	msg := fmt.Sprintf("%s in %s", how, roundDuration(time.Since(since)))
	if note != "" {
		msg += ", " + note
	}
	return msg
}

// roundDuration keeps two significant places: 412ms, 1.4s, 6m12s.
func roundDuration(d time.Duration) time.Duration {
	switch {
	case d < time.Second:
		return d.Round(time.Millisecond)
	case d < time.Minute:
		return d.Round(100 * time.Millisecond)
	default:
		return d.Round(time.Second)
	}
}

// bytes is a size for people: 412 MiB, 1.2 GiB.
func bytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// restoringMessage is the message of a Restoring event: from which checkpoint.
func restoringMessage(s *sandboxv1.Sandbox) string {
	return fmt.Sprintf("from checkpoint %s (node %s)", strings.TrimSuffix(s.Status.Checkpoint.HeadKey, "/head.json"), s.Status.Node)
}

// hibernatingMessage is the message of a Hibernating event: what goes to the
// object store, and why when its node drains.
func hibernatingMessage(memBytes, diskBytes uint64, drain bool) string {
	var what []string
	if memBytes > 0 {
		what = append(what, bytes(memBytes)+" memory")
	}
	if diskBytes > 0 {
		what = append(what, bytes(diskBytes)+" disk")
	}
	msg := "its checkpoint to the object store"
	if len(what) > 0 {
		msg = strings.Join(what, ", ") + " to the object store"
	}
	if drain {
		msg += ": its node drains"
	}
	return msg
}

// hibernatedMessage is what a Hibernated event and the Ready condition
// say: "uploaded in 2.5s: checkpoint snapshots/ywmj2wqyjbc/1796310113 with
// its memory in the object store 0941557a65d9, 211.0 MiB memory, 1.1 MiB
// disk; the next call restores it". The head key without its head.json,
// the store's ID cut to 12 characters; how long the upload took when it
// is known.
func hibernatedMessage(head string, memory bool, store string, memBytes, diskBytes uint64, since time.Time) string {
	head = strings.TrimSuffix(head, "/head.json")
	if len(store) > 12 {
		store = store[:12]
	}
	msg := "checkpoint " + head
	if !since.IsZero() {
		msg = "uploaded in " + roundDuration(time.Since(since)).String() + ": " + msg
	}
	if memory {
		msg += " with its memory"
	} else {
		msg += " of its disk"
	}
	msg += " in the object store"
	if store != "" {
		msg += " " + store
	}
	if memBytes > 0 {
		msg += ", " + bytes(memBytes) + " memory"
	}
	if diskBytes > 0 {
		msg += ", " + bytes(diskBytes) + " disk"
	}
	return msg + "; the next call restores it"
}
