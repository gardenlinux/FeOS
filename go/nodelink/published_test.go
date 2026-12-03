// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package nodelink_test

import (
	"os/exec"
	"strings"
	"testing"
)

// The published packages (ADR 0069) are imported by other modules, which
// compile everything these import. They must stay clear of the control
// plane's own: its model requires the published module go/ferun by a path
// inside this repository, which no other module can follow, and its
// database, leases and activity log are not for an importer to build.
func TestThePublishedPackagesImportNothingOfTheControlPlane(t *testing.T) {
	const module = "github.com/gardenlinux/feos/go/"
	allowed := map[string]bool{
		"nodelink": true, "pki": true, "podid": true, "baseline": true,
		"internal/nodelink": true, "internal/pki": true, "internal/podid": true,
		"internal/ingress/wire": true,
	}
	out, err := exec.Command("go", "list", "-deps",
		module+"nodelink", module+"pki", module+"podid", module+"baseline").Output()
	if err != nil {
		t.Skipf("go list: %v", err)
	}
	for _, pkg := range strings.Fields(string(out)) {
		rel, ok := strings.CutPrefix(pkg, module)
		if !ok || strings.HasPrefix(rel, "gen/") || allowed[rel] {
			continue
		}
		t.Errorf("a published package imports %s", pkg)
	}
}
