// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package nodelink

import "errors"

// The two definitive answers of Config.CheckNode. They are defined here,
// with the port that acts on them, so that the port depends on nothing of
// the control plane's model (ADR 0069).
var (
	// ErrNodeRefused is a definitive refusal of a node's certificate,
	// wrapped with the reason.
	ErrNodeRefused = errors.New("node refused")
	// ErrCertSuperseded is a re-check of a superseded certificate past its
	// grace: the connection closes as at the drain timeout.
	ErrCertSuperseded = errors.New("superseded certificate")
)
