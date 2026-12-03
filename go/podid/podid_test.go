// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package podid_test

import (
	"errors"
	"testing"

	"github.com/gardenlinux/feos/go/podid"
)

func TestAMintedIDParses(t *testing.T) {
	id := podid.Mint()
	if len(id) != podid.Len || !podid.Valid(string(id)) {
		t.Fatalf("minted %q", id)
	}
	if got, err := podid.Parse(string(id)); err != nil || got != id {
		t.Fatalf("Parse(%q) = %q, %v", id, got, err)
	}
	if _, err := podid.Parse("not a pod"); !errors.Is(err, podid.ErrInvalid) {
		t.Fatalf("Parse of no ID: %v", err)
	}
}
