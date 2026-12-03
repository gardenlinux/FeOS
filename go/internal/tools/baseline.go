// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"github.com/gardenlinux/feos/go/baseline"
)

// The tool baseline lives in the package baseline, which other control
// planes import too. What the control plane names of it through this
// package keeps its name here.

// The tool names of the baseline.
const (
	ToolBash         = baseline.ToolBash
	ToolRead         = baseline.ToolRead
	ToolWrite        = baseline.ToolWrite
	ToolEdit         = baseline.ToolEdit
	ToolLs           = baseline.ToolLs
	ToolRg           = baseline.ToolRg
	ToolFd           = baseline.ToolFd
	ToolProcessStart = baseline.ToolProcessStart
	ToolProcessList  = baseline.ToolProcessList
	ToolProcessLogs  = baseline.ToolProcessLogs
	ToolProcessStop  = baseline.ToolProcessStop
	ToolWebfetch     = baseline.ToolWebfetch
)

// MaxToolOutput is where a tool's text output is cut, in bytes
// (baseline.MaxToolOutput).
const MaxToolOutput = baseline.MaxToolOutput

// DefaultTimeout bounds a tool call into the guest when the call names no
// timeout of its own (baseline.DefaultTimeout).
const DefaultTimeout = baseline.DefaultTimeout

// TruncatedMarker follows a cut output in an MCP answer
// (baseline.TruncatedMarker).
const TruncatedMarker = baseline.TruncatedMarker

// Spec is one tool of the baseline (baseline.Spec).
type Spec = baseline.Spec

// Specs returns the tool baseline, in order. The caller may keep the slice;
// it is a copy.
func Specs() []Spec { return baseline.Specs() }

// Result is what a tool call produced (baseline.Result).
type Result = baseline.Result

// Image is a picture a tool returned beside its text (baseline.Image).
type Image = baseline.Image

// RenderText is a call's answer as MCP's text renders it
// (baseline.RenderText).
func RenderText(res Result, err error) (text string, isError bool) {
	return baseline.RenderText(res, err)
}

// TooLargeError is a call whose request is larger than the guest takes
// (baseline.TooLargeError). Nothing has run.
type TooLargeError = baseline.TooLargeError

// TimeoutError is a call into the guest that ran past its deadline
// (baseline.TimeoutError). It reads "timeout after <N>s", the deadline in
// seconds.
type TimeoutError = baseline.TimeoutError

// The parameters of the tools (baseline's types of the same names).
type (
	BashParams         = baseline.BashParams
	ReadParams         = baseline.ReadParams
	WriteParams        = baseline.WriteParams
	EditOp             = baseline.EditOp
	EditParams         = baseline.EditParams
	LsParams           = baseline.LsParams
	RgParams           = baseline.RgParams
	FdParams           = baseline.FdParams
	ProcessStartParams = baseline.ProcessStartParams
	ProcessLogsParams  = baseline.ProcessLogsParams
	ProcessStopParams  = baseline.ProcessStopParams
	WebFetchParams     = baseline.WebFetchParams
)
