// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// A step of a sandbox's life that repeats is an event of its own each
// time, at the time it began, not a count on the first.
func TestNoteKeepsEachStep(t *testing.T) {
	s := &sandboxv1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "ns", UID: "u1"}}
	c := testClient(t, s)
	r := &Reconciler{C: c, Events: record.NewFakeRecorder(10)}
	at := time.Date(2026, 12, 3, 13, 46, 35, 209_000_000, time.UTC)
	r.noteAt(s, corev1.EventTypeNormal, ReasonPausing, "idle for 15s (node n)", at)
	r.noteAt(s, corev1.EventTypeNormal, ReasonPausing, "idle for 15s (node n)", at.Add(time.Minute))
	var l corev1.EventList
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if err := c.List(context.Background(), &l); err != nil {
			t.Fatal(err)
		}
		if len(l.Items) == 2 {
			break
		}
	}
	if len(l.Items) != 2 {
		t.Fatalf("events: %d, want 2", len(l.Items))
	}
	seen := map[time.Time]bool{}
	for _, e := range l.Items {
		if e.Reason != ReasonPausing || e.Count != 1 || e.InvolvedObject.UID != "u1" || e.InvolvedObject.Kind != "Sandbox" {
			t.Errorf("event: %+v", e)
		}
		seen[e.EventTime.Time.UTC()] = true
	}
	if !seen[at] || !seen[at.Add(time.Minute)] {
		t.Errorf("times: %v", seen)
	}
}

// Without a recorder, as in tests of the reconciler, nothing is written.
func TestNoteWithoutRecorder(t *testing.T) {
	s := &sandboxv1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "ns"}}
	c := testClient(t, s)
	(&Reconciler{C: c}).note(s, corev1.EventTypeNormal, ReasonStarting, "x")
	time.Sleep(50 * time.Millisecond)
	var l corev1.EventList
	if err := c.List(context.Background(), &l); err != nil || len(l.Items) != 0 {
		t.Fatalf("events: %v %v", len(l.Items), err)
	}
}

func TestOperationMessages(t *testing.T) {
	s := &sandboxv1.Sandbox{Status: sandboxv1.SandboxStatus{Node: "n1", Checkpoint: &sandboxv1.Checkpoint{HeadKey: "snapshots/abc/17/head.json"}}}
	if got := restoringMessage(s); got != "from checkpoint snapshots/abc/17 (node n1)" {
		t.Errorf("restoring: %q", got)
	}
	if got := hibernatingMessage(212<<20, 0, false); got != "212.0 MiB memory to the object store" {
		t.Errorf("hibernating: %q", got)
	}
	if got := hibernatingMessage(0, 0, true); got != "its checkpoint to the object store: its node drains" {
		t.Errorf("hibernating, drain: %q", got)
	}
}
