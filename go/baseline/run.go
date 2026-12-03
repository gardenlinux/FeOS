// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package baseline

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	containerv1 "github.com/gardenlinux/feos/go/gen/feos/container/v1"
	toolv1 "github.com/gardenlinux/feos/go/gen/feos/tool/v1"
)

// Target is where a call runs: a node's connection, the sandbox's pod on
// that node, and the sandbox's working directory ("" for none).
type Target struct {
	Conn    grpc.ClientConnInterface
	PodID   string
	Workdir string
}

// ArgError is a call refused for what it asks: a tool the baseline does
// not have, or arguments the tool does not take. Nothing has run.
type ArgError struct{ Err error }

func (e *ArgError) Error() string { return e.Err.Error() }

// Unwrap returns the refusal itself: a *TooLargeError for a call larger
// than the guest takes.
func (e *ArgError) Unwrap() error { return e.Err }

// TimeoutError is a call into the guest that ran past its deadline. It
// reads "timeout after <N>s", the deadline in seconds.
type TimeoutError struct{ Seconds int }

func (e *TimeoutError) Error() string { return fmt.Sprintf("timeout after %ds", e.Seconds) }

// podIDMetadata is the gRPC metadata key that routes a call to a pod's
// guest on its node.
const podIDMetadata = "feos-pod-id"

// Call runs one tool of the baseline in the pod of t, with the arguments
// args (a JSON object; empty means {}). progress, when not nil, is called
// with every chunk of output as it arrives.
//
// The call goes to the node once, with the pod's ID in the feos-pod-id
// metadata: an exec tool through ContainerService.Exec in the main
// container, every other tool through ToolService. Nothing is recorded,
// held or made again.
//
// An unknown tool and wrong arguments are an *ArgError; nothing has run. A
// tool that ran returns its Result and a nil error, whatever its exit
// code. A call past its timeout (DefaultTimeout, or bash's own) returns a
// *TimeoutError, any other failed call the error of the node's connection
// as it is; both come with the output gathered so far in the Result's
// Text.
func Call(ctx context.Context, t Target, tool string, args json.RawMessage, progress func(chunk string)) (Result, error) {
	if !Known(tool) {
		return Result{}, &ArgError{fmt.Errorf("unknown tool %q", tool)}
	}
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	c, err := Prepare(tool, args, DefaultTimeout)
	if err != nil {
		return Result{}, &ArgError{err}
	}
	return run(ctx, t, c, progress)
}

// Write is the write tool with its content as bytes, whatever they hold:
// the tool's argument, a JSON string, carries UTF-8 text alone. A content
// larger than a write carries into the guest is a *TooLargeError; nothing
// has run. Otherwise it runs and answers as Call does.
func Write(ctx context.Context, t Target, path string, content []byte) (Result, error) {
	c, err := PrepareWrite(path, content, DefaultTimeout)
	if err != nil {
		var tl *TooLargeError
		if errors.As(err, &tl) {
			return Result{}, err
		}
		return Result{}, &ArgError{err}
	}
	return run(ctx, t, c, nil)
}

// errCallTimeout is the cause with which run ends a call into the guest at
// its deadline.
var errCallTimeout = errors.New("the call's deadline passed")

// run makes the call c in the pod of t and gathers its answer.
//
// The call's context has no deadline of its own on purpose: gRPC would
// send a deadline to the node as grpc-timeout, and a node ending the call
// at the same moment can reset the stream before this side's timer fires,
// so that the call fails as cancelled instead of as a timeout. Here only
// this side ends the call, and its cause says why.
func run(ctx context.Context, t Target, c *Prepared, progress func(chunk string)) (Result, error) {
	o := &Output{Progress: progress}
	md, _ := metadata.FromOutgoingContext(ctx)
	md = md.Copy()
	md.Set(podIDMetadata, t.PodID)
	actx, cancel := context.WithCancelCause(metadata.NewOutgoingContext(ctx, md))
	defer cancel(nil)
	timer := time.AfterFunc(c.Timeout, func() { cancel(errCallTimeout) })
	defer timer.Stop()

	var code int
	var err error
	if c.Argv != nil {
		code, err = execMain(actx, t, c.Argv, o)
	} else {
		code, err = c.Unary(actx, toolv1.NewToolServiceClient(t.Conn), t.Workdir, o)
	}
	if err != nil {
		if errors.Is(context.Cause(actx), errCallTimeout) {
			err = &TimeoutError{Seconds: int(c.Timeout / time.Second)}
		}
		return o.Partial(), err
	}
	return o.Result(c.Tool, code), nil
}

// execMain runs argv in the main container of the pod of t, in the
// sandbox's working directory (the root when it has none), emitting its
// output, each stream capped at MaxToolOutput with a marker. The stream is
// read to its end, past the cap, for the exit code. Leaving it (at the
// deadline, or when ctx ends) cancels it, and the guest kills the
// command's process group.
func execMain(ctx context.Context, t Target, argv []string, o *Output) (int, error) {
	stream, err := containerv1.NewContainerServiceClient(t.Conn).Exec(ctx, &containerv1.ExecRequest{
		ContainerId: MainContainer, Command: argv, WorkingDir: cmp.Or(t.Workdir, "/"),
	})
	if err != nil {
		return -1, err
	}
	var stdout, stderr StreamCap
	code, exited := -1, false
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return -1, err
		}
		switch fr := f.GetFrame().(type) {
		case *containerv1.ExecStreamFrame_Stdout:
			if s, ok := stdout.Take(fr.Stdout); ok {
				o.Emit(s)
			}
		case *containerv1.ExecStreamFrame_Stderr:
			if s, ok := stderr.Take(fr.Stderr); ok {
				o.Emit(s)
			}
		case *containerv1.ExecStreamFrame_ExitCode:
			code, exited = int(fr.ExitCode), true
		}
	}
	if !exited {
		return -1, errors.New("exec stream ended without exit code")
	}
	return code, nil
}
