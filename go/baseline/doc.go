// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package baseline is the tool baseline of a sandbox: the twelve tools an
// agent gets (bash, read, write, edit, ls, rg, fd, the four process tools
// and webfetch), their descriptions and schemas (Specs), the call each
// makes of a node (Prepare, PrepareWrite), and the rendering of their
// answers into the texts the clients were built against (Output, Result,
// RenderText).
//
// A call goes onto the sandbox's node with the pod's ID in the feos-pod-id
// metadata: read, write, edit, ls, rg, fd and webfetch are unary calls of
// feos.tool.v1.ToolService in the main container; bash runs as
// ContainerService.Exec ["bash", "-c", command] in the sandbox's working
// directory; the process tools run Python scripts the same way, which keep
// their records in the container.
//
// Call and Write run one call on a node's connection (Target) and record
// nothing: no sandbox is acquired or held awake, no call is made again, no
// row is written. FeOS's own runner, in go/internal/tools, builds on this
// package and adds those.
//
// The package imports nothing of the control plane: the generated
// protocol packages and gRPC are all it needs.
package baseline
