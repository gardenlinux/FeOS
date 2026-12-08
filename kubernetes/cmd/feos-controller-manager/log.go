// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"log/slog"

	"github.com/go-logr/logr"
)

func logrFrom(l *slog.Logger) logr.Logger { return logr.FromSlogHandler(l.Handler()) }

// rawJSON logs JSON as JSON, not as a string.
type rawJSON []byte

func (r rawJSON) MarshalJSON() ([]byte, error) {
	if !json.Valid(r) {
		return json.Marshal(string(r))
	}
	return r, nil
}
