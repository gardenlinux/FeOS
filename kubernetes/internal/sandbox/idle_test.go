// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

func TestNextLook(t *testing.T) {
	d := func(x time.Duration) *metav1.Duration { return &metav1.Duration{Duration: x} }
	for _, c := range []struct {
		name    string
		idleFor time.Duration
		idle    *sandboxv1.Idle
		want    time.Duration
	}{
		{"no idle times", 0, nil, resync},
		{"a pause far off", 0, &sandboxv1.Idle{PauseAfter: d(5 * time.Minute)}, resync},
		{"a pause before resync", 4 * time.Second, &sandboxv1.Idle{PauseAfter: d(15 * time.Second)}, 11*time.Second + 100*time.Millisecond},
		{"a hibernation first", 0, &sandboxv1.Idle{PauseAfter: d(time.Hour), HibernateAfter: d(5 * time.Second)}, 5*time.Second + 100*time.Millisecond},
		{"overdue", time.Minute, &sandboxv1.Idle{PauseAfter: d(15 * time.Second)}, 100 * time.Millisecond},
	} {
		if got := nextLook(c.idleFor, c.idle); got != c.want {
			t.Errorf("%s: nextLook = %v, want %v", c.name, got, c.want)
		}
	}
}
