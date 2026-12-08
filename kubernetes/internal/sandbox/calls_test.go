// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"strings"
	"testing"
	"time"
)

func TestHibernatedMessage(t *testing.T) {
	got := hibernatedMessage("snapshots/tyybemd6gn9/1796247317/head.json", true,
		"0941557a65d90a9e544110ed1c6d2cb09195b161b153a2188da9971c85047aa4", 412<<20, 3<<29, time.Now().Add(-8300*time.Millisecond))
	if !strings.HasPrefix(got, "uploaded in 8.") || !strings.HasSuffix(got, ": checkpoint snapshots/tyybemd6gn9/1796247317 with its memory in the object store 0941557a65d9, 412.0 MiB memory, 1.5 GiB disk; the next call restores it") {
		t.Fatalf("%q", got)
	}
	if got := hibernatedMessage("k", false, "", 0, 0, time.Time{}); got != "checkpoint k of its disk in the object store; the next call restores it" {
		t.Fatalf("%q", got)
	}
}

func TestCallMessage(t *testing.T) {
	for _, c := range []struct {
		call Call
		want string
	}{
		{Call{Tool: "bash", What: "go test ./...", ExitCode: 1, Duration: 4210 * time.Millisecond, Caller: "system:serviceaccount:ns:agent"},
			"bash: go test ./... → exit 1 in 4.2s, by system:serviceaccount:ns:agent"},
		{Call{Tool: "process_list", Duration: 12 * time.Millisecond}, "process_list → exit 0 in 12ms"},
		{Call{Tool: "read", What: "/etc/hosts", Failed: true, Err: "no such file", Duration: 3 * time.Millisecond},
			"read: /etc/hosts → failed in 3ms: no such file"},
	} {
		if got := c.call.message(); got != c.want {
			t.Errorf("\n got %q\nwant %q", got, c.want)
		}
	}
	if got := cutRunes("äöü", 2); got != "äö…" {
		t.Errorf("cutRunes: %q", got)
	}
}
