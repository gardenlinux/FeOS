// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package main

import "os/exec"

// endWithParent: only Linux ends a child with its parent; elsewhere the
// plugin's close ends the port-forward.
func endWithParent(*exec.Cmd) {}
