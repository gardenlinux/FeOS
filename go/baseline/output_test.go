// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package baseline

import "testing"

// The audit copy is cut at AuditCap while the client's text goes on, and
// an Output without a cap keeps none.
func TestOutputAudit(t *testing.T) {
	o := &Output{AuditCap: 5}
	o.Emit("abc")
	if text, cut := o.Audit(); text != "abc" || cut {
		t.Errorf("audit copy %q, cut %v", text, cut)
	}
	o.Emit("defg")
	o.Emit("h")
	if text, cut := o.Audit(); text != "abcde" || !cut {
		t.Errorf("audit copy %q, cut %v; want it cut at 5 bytes", text, cut)
	}
	if res := o.Result(ToolBash, 0); res.Text != "abcdefgh" || res.Truncated {
		t.Errorf("result %+v", res)
	}

	var none Output
	none.Emit("abc")
	if text, cut := none.Audit(); text != "" || cut {
		t.Errorf("audit copy without a cap %q, cut %v", text, cut)
	}
	if res := none.Result(ToolBash, 0); res.Text != "abc" {
		t.Errorf("result %+v", res)
	}
}
