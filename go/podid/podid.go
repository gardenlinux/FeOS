// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package podid is the ID of a pod, published for a control plane other
// than FeRun (ADR 0069): the 11 characters a node knows a pod by, which
// the control plane mints when it places the pod.
//
// The names are those of FeRun's own package, which this one aliases:
// there is one definition.
package podid

import in "github.com/gardenlinux/feos/go/internal/podid"

// ID is a pod's ID.
type ID = in.ID

// Len is the length of an ID; Alphabet are its characters.
const (
	Len      = in.Len
	Alphabet = in.Alphabet
)

// ErrInvalid is what Parse returns for a string that is no pod ID.
var ErrInvalid = in.ErrInvalid

// Mint makes a new ID.
func Mint() ID { return in.Mint() }

// Parse checks s and returns it as an ID.
func Parse(s string) (ID, error) { return in.Parse(s) }

// Valid reports whether s is a pod ID.
func Valid(s string) bool { return in.Valid(s) }
