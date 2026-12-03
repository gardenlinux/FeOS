// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package pki_test

import (
	"strings"
	"testing"

	"github.com/gardenlinux/feos/go/pki"
)

func TestAJoinTokenSplitsIntoWhatIsSentAndThePin(t *testing.T) {
	pin := strings.Repeat("ab", 32)
	token, sent, hash, err := pki.NewJoinToken(pin)
	if err != nil {
		t.Fatal(err)
	}
	gotSent, gotPin, err := pki.SplitJoinToken(token)
	if err != nil || gotSent != sent || gotPin != pin {
		t.Fatalf("SplitJoinToken = %q, %q, %v", gotSent, gotPin, err)
	}
	if !strings.HasPrefix(sent, pki.JoinTokenPrefix) || len(sent) != pki.JoinSecretLen {
		t.Fatalf("sent %q", sent)
	}
	if pki.HashJoinSecret(sent) != hash {
		t.Fatal("the hash is not HashJoinSecret of what is sent")
	}
}

func TestANodesIDIsOfItsTrustDomain(t *testing.T) {
	if !pki.IsNodeName("node-1") || pki.IsNodeName("Node.1") {
		t.Fatal("IsNodeName")
	}
	if got := pki.NodeID("feos.test", "node-1"); got != "spiffe://feos.test/node/node-1" {
		t.Fatalf("NodeID = %q", got)
	}
	if err := pki.ValidateTrustDomain("feos.test"); err != nil {
		t.Fatal(err)
	}
}
