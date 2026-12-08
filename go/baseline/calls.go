// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package baseline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	toolv1 "github.com/gardenlinux/feos/go/gen/feos/tool/v1"
)

// MainContainer is the sandbox's container that tools work in.
const MainContainer = "main"

// Prepared is one tool call made from its arguments: what runs in the guest
// and how its answer becomes output.
//
// An exec tool (bash and the process tools) runs Argv through
// ContainerService.Exec in the main container with the sandbox's working
// directory as its own; its stdout and stderr frames are the output, each
// stream capped at MaxToolOutput with a marker, and its last frame is the
// exit code. Every other tool is one unary ToolService call, and Unary
// renders its answer; it is given the working directory (dir), against
// which it takes a relative path (at).
type Prepared struct {
	Tool    string
	Timeout time.Duration
	Argv    []string
	Unary   func(ctx context.Context, c toolv1.ToolServiceClient, dir string, o *Output) (code int, err error)

	// The background-process bookkeeping of the call (§9 Holds).
	StartTimeout time.Duration // process_start: the process's own timeout; 0: no limit
	ProcessID    string        // process_logs, process_stop: the process
}

// Prepare checks a call's arguments and makes the call. Its errors are the
// texts the clients have seen for bad arguments; nothing has run yet.
func Prepare(tool string, args json.RawMessage, defaultTimeout time.Duration) (*Prepared, error) {
	c := &Prepared{Tool: tool, Timeout: defaultTimeout}
	switch tool {
	case ToolBash:
		var p BashParams
		if err := decode(args, &p); err != nil {
			return nil, err
		}
		if p.Timeout > 0 {
			c.Timeout = seconds(p.Timeout)
		}
		if err := checkUID(p.UID); err != nil {
			return nil, err
		}
		c.Argv = []string{"bash", "-c", p.Command}
		if p.UID != 0 {
			c.Argv = append([]string{"python3", "-c", RunAsScript, strconv.Itoa(p.UID)}, c.Argv...)
		}

	case ToolProcessStart:
		var p ProcessStartParams
		if err := decode(args, &p); err != nil {
			return nil, err
		}
		if strings.TrimSpace(p.Command) == "" {
			return nil, errors.New("command is required")
		}
		if p.Timeout < 0 {
			return nil, errors.New("timeout must be 0 (no limit) or a number of seconds")
		}
		if err := checkUID(p.UID); err != nil {
			return nil, err
		}
		c.StartTimeout = seconds(p.Timeout)
		c.Argv = []string{"python3", "-c", ProcessStartScript, p.Command, fmt.Sprint(p.Timeout), p.Name, p.Cwd, strconv.Itoa(p.UID)}

	case ToolProcessList:
		c.Argv = []string{"python3", "-c", ProcessListScript}

	case ToolProcessLogs:
		var p ProcessLogsParams
		if err := decode(args, &p); err != nil {
			return nil, err
		}
		if p.Lines <= 0 {
			p.Lines = 100
		}
		c.ProcessID = p.ID
		c.Argv = []string{"python3", "-c", ProcessLogsScript, p.ID, fmt.Sprint(p.Lines)}

	case ToolProcessStop:
		var p ProcessStopParams
		if err := decode(args, &p); err != nil {
			return nil, err
		}
		c.ProcessID = p.ID
		c.Argv = []string{"python3", "-c", ProcessStopScript, p.ID}

	case ToolRead:
		var p ReadParams
		if err := decode(args, &p); err != nil {
			return nil, err
		}
		if err := NotNegative("offset", p.Offset, "limit", p.Limit); err != nil {
			return nil, err
		}
		c.Unary = func(ctx context.Context, tc toolv1.ToolServiceClient, dir string, o *Output) (int, error) {
			file := at(dir, p.Path)
			resp, err := tc.Read(ctx, &toolv1.ReadRequest{
				Container: MainContainer, Path: file, Offset: uint32(p.Offset), Limit: uint32(p.Limit),
			})
			if err != nil {
				return -1, err
			}
			if resp.Error != "" {
				o.Emit(resp.Error + "\n")
				return 1, nil
			}
			if len(resp.Image) > 0 {
				// The line goes where text goes (a text-only client, the
				// activity log) and says what the picture beside it is.
				o.Emit(fmt.Sprintf("%s: %s, %dx%d px, %d KiB\n", file,
					resp.MediaType, resp.Width, resp.Height, (len(resp.Image)+1023)/1024))
				o.EmitImage(&Image{MediaType: resp.MediaType, Data: resp.Image, Width: int(resp.Width), Height: int(resp.Height)})
				return 0, nil
			}
			o.Emit(resp.Text)
			if resp.Text != "" {
				o.Lines(max(p.Offset, 1), resp.Truncated)
			}
			return 0, nil
		}

	case ToolWrite:
		var p WriteParams
		if err := decode(args, &p); err != nil {
			return nil, err
		}
		return PrepareWrite(p.Path, []byte(p.Content), defaultTimeout)

	case ToolEdit:
		var p EditParams
		if err := decode(args, &p); err != nil {
			return nil, err
		}
		if len(p.Edits) == 0 {
			return nil, errors.New("edits must not be empty")
		}
		edits := make([]*toolv1.EditOp, len(p.Edits))
		for i, ed := range p.Edits {
			edits[i] = &toolv1.EditOp{Old: ed.Old, New: ed.New}
		}
		req := &toolv1.EditRequest{Container: MainContainer, Path: p.Path, Edits: edits}
		if proto.Size(req) > MaxGuestRequest {
			return nil, &TooLargeError{Tool: tool}
		}
		c.Unary = func(ctx context.Context, tc toolv1.ToolServiceClient, dir string, o *Output) (int, error) {
			req.Path = at(dir, p.Path)
			resp, err := tc.Edit(ctx, req)
			if err != nil {
				return -1, err
			}
			if resp.Error != "" {
				o.Emit(resp.Error + "\n")
				return 1, nil
			}
			o.Emit(fmt.Sprintf("edited %s (%d replacements)\n", req.Path, resp.Replacements))
			return 0, nil
		}

	case ToolLs:
		var p LsParams
		if err := decode(args, &p); err != nil {
			return nil, err
		}
		if err := NotNegative("limit", p.Limit); err != nil {
			return nil, err
		}
		c.Unary = func(ctx context.Context, tc toolv1.ToolServiceClient, dir string, o *Output) (int, error) {
			resp, err := tc.Ls(ctx, &toolv1.LsRequest{Container: MainContainer, Path: at(dir, p.Path), Limit: uint32(p.Limit)})
			if err != nil {
				return -1, err
			}
			if resp.Error != "" {
				o.Emit(resp.Error + "\n")
				return 1, nil
			}
			if len(resp.Entries) > 0 {
				o.Emit(strings.Join(resp.Entries, "\n") + "\n")
			}
			if resp.Truncated {
				o.Emit("... [truncated]\n")
			}
			return 0, nil
		}

	case ToolRg:
		var p RgParams
		if err := decode(args, &p); err != nil {
			return nil, err
		}
		if p.Pattern == "" {
			return nil, errors.New("pattern is required")
		}
		if err := NotNegative("context", p.Context, "limit", p.Limit); err != nil {
			return nil, err
		}
		c.Unary = func(ctx context.Context, tc toolv1.ToolServiceClient, dir string, o *Output) (int, error) {
			resp, err := tc.Rg(ctx, &toolv1.RgRequest{
				Container: MainContainer, Pattern: p.Pattern, Path: at(dir, p.Path), Glob: p.Glob,
				IgnoreCase: p.IgnoreCase, Literal: p.Literal, Context: uint32(p.Context), Limit: uint32(p.Limit),
			})
			if err != nil {
				return -1, err
			}
			if resp.Error != "" {
				o.Emit(resp.Error + "\n")
				return 2, nil
			}
			if resp.Text != "" {
				o.Emit(resp.Text)
			}
			if resp.Truncated {
				o.Emit(fmt.Sprintf("... [truncated after %d lines]\n", resp.Matches))
			}
			if resp.Matches == 0 {
				return 1, nil
			}
			return 0, nil
		}

	case ToolFd:
		var p FdParams
		if err := decode(args, &p); err != nil {
			return nil, err
		}
		if p.Pattern == "" {
			return nil, errors.New("pattern is required")
		}
		if err := NotNegative("limit", p.Limit); err != nil {
			return nil, err
		}
		c.Unary = func(ctx context.Context, tc toolv1.ToolServiceClient, dir string, o *Output) (int, error) {
			resp, err := tc.Fd(ctx, &toolv1.FdRequest{
				Container: MainContainer, Pattern: p.Pattern, Path: at(dir, p.Path), Glob: p.Glob, Limit: uint32(p.Limit),
			})
			if err != nil {
				return -1, err
			}
			if resp.Error != "" {
				o.Emit(resp.Error + "\n")
				return 2, nil
			}
			if len(resp.Entries) == 0 {
				return 1, nil
			}
			o.Emit(strings.Join(resp.Entries, "\n") + "\n")
			if resp.Truncated {
				o.Emit(fmt.Sprintf("... [truncated after %d entries]\n", len(resp.Entries)))
			}
			return 0, nil
		}

	case ToolWebfetch:
		var p WebFetchParams
		if err := decode(args, &p); err != nil || p.URL == "" {
			return nil, errors.New("webfetch: bad params")
		}
		c.Unary = func(ctx context.Context, tc toolv1.ToolServiceClient, dir string, o *Output) (int, error) {
			resp, err := tc.Webfetch(ctx, &toolv1.WebfetchRequest{Url: p.URL})
			if err != nil {
				return -1, err
			}
			head := ""
			if resp.Title != "" {
				head = resp.Title + "\n\n"
			}
			if resp.Status != 0 {
				head += fmt.Sprintf("[%d %s]\n", resp.Status, resp.EffectiveUrl)
			}
			o.Emit(head + resp.Text)
			if resp.Error != "" {
				o.Emit(resp.Error)
				return 1, nil
			}
			return 0, nil
		}

	default:
		return nil, fmt.Errorf("unknown tool %q", tool)
	}
	if c.Argv != nil {
		n := 0
		for _, a := range c.Argv {
			n += len(a)
		}
		if n > MaxGuestRequest {
			return nil, &TooLargeError{Tool: tool}
		}
	}
	return c, nil
}

// decode reads a call's arguments into its parameters p. An argument of
// the wrong JSON type is refused in encoding/json's words, which name the
// parameter's Go type with its package: the clients have seen these texts
// with the package the parameters were declared in first ("Go value of
// type tools.ReadParams", "of type []tools.EditOp"), and they keep it.
func decode(args json.RawMessage, p any) error {
	err := json.Unmarshal(args, p)
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		return &paramTypeError{te}
	}
	return err
}

// paramTypeError is an argument of the wrong JSON type (decode).
type paramTypeError struct{ err *json.UnmarshalTypeError }

func (e *paramTypeError) Error() string {
	text, typ := e.err.Error(), e.err.Type.String()
	if rest, ok := strings.CutSuffix(text, typ); ok {
		return rest + strings.Replace(typ, "baseline.", "tools.", 1)
	}
	return text
}

func (e *paramTypeError) Unwrap() error { return e.err }

// at is a file tool's path as the guest takes it, in a sandbox whose
// working directory is dir: an absolute path as it is, a relative one
// relative to dir, none dir itself. A sandbox without a working directory
// ("") passes every path on as it is, and the guest takes a relative one
// from the root.
func at(dir, p string) string {
	if dir == "" || strings.HasPrefix(p, "/") {
		return p
	}
	return path.Join(dir, p)
}

// PrepareWrite makes the write of content into path. The content is bytes
// whatever they hold: REST's file write calls it with the request's body,
// which a JSON string, the tool's argument, could not carry unless it is
// UTF-8 text.
func PrepareWrite(path string, content []byte, defaultTimeout time.Duration) (*Prepared, error) {
	req := &toolv1.WriteRequest{Container: MainContainer, Path: path, Content: content}
	if proto.Size(req) > MaxGuestRequest {
		return nil, &TooLargeError{Tool: ToolWrite}
	}
	return &Prepared{Tool: ToolWrite, Timeout: defaultTimeout,
		Unary: func(ctx context.Context, tc toolv1.ToolServiceClient, dir string, o *Output) (int, error) {
			req.Path = at(dir, path)
			resp, err := tc.Write(ctx, req)
			if err != nil {
				return -1, err
			}
			if resp.Error != "" {
				o.Emit(resp.Error + "\n")
				return 1, nil
			}
			o.Emit(fmt.Sprintf("wrote %s\n", req.Path))
			return 0, nil
		}}, nil
}

// WriteArgs are the arguments PrepareWrite's call is recorded with in the
// activity log: the write tool's own when the content is UTF-8 text, as
// MCP's call of it has them; for other bytes, which no JSON string carries
// unchanged, the path and the size.
func WriteArgs(path string, content []byte) json.RawMessage {
	var v any = WriteParams{Path: path, Content: string(content)}
	if !utf8.Valid(content) {
		v = struct {
			Path string `json:"path"`
			Size int    `json:"size"`
		}{path, len(content)}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

// MaxGuestRequest is the largest request a call sends into the guest. The
// guest's services decode at most 4 MiB a message (tonic's default, which
// every deployed guest has, restored ones included), and refuse a larger
// one with a text that names their limit, not the call's; this leaves room
// for the request's framing. A larger call is refused before it runs.
const MaxGuestRequest = 4<<20 - 64<<10

// TooLargeError is a call whose request is larger than the guest takes
// (MaxGuestRequest): a write's content, an edit's edits, a command.
// Nothing has run.
type TooLargeError struct {
	Tool string
}

func (e *TooLargeError) Error() string {
	what, one := "the command is", "call"
	switch e.Tool {
	case ToolWrite:
		what, one = "the content is", "write"
	case ToolEdit:
		what, one = "the edits are", "edit"
	}
	return fmt.Sprintf("%s larger than %d KiB, the most one %s carries into the sandbox", what, MaxGuestRequest>>10, one)
}

// maxTimeoutSeconds bounds a timeout an argument names: the largest the
// pods' protocol carries (an Exec's timeout_seconds is a uint32, about 136
// years). A larger number of seconds would overflow a time.Duration and
// wrap around to a deadline in the past.
const maxTimeoutSeconds int64 = math.MaxUint32

// seconds is a timeout argument as a duration, at most maxTimeoutSeconds.
func seconds(n int) time.Duration {
	return time.Duration(min(int64(n), maxTimeoutSeconds)) * time.Second
}

// MaxUID is the largest user id a call may name: a uid_t is 32 bits, and
// its largest value is no user (-1 to setuid(2), which leaves it as it is).
const MaxUID = math.MaxUint32 - 1

// checkUID refuses a user id that no process can run as.
func checkUID(uid int) error {
	if uid < 0 || uid > MaxUID {
		return fmt.Errorf("uid must be a user id from 0 to %d, got %d", MaxUID, uid)
	}
	return nil
}

// NotNegative refuses a negative count: the guest takes counts unsigned,
// and a negative one would wrap around to a huge one. pairs alternates a
// parameter's name and its value.
func NotNegative(pairs ...any) error {
	for i := 0; i+1 < len(pairs); i += 2 {
		if n, _ := pairs[i+1].(int); n < 0 {
			return fmt.Errorf("%s must not be negative, got %d", pairs[i], n)
		}
	}
	return nil
}

// processHandle is what process_start prints: its first line.
type processHandle struct {
	ID string `json:"id"`
}

// ParseHandle reads the process id from process_start's output.
func ParseHandle(out string) (string, bool) {
	line, _, _ := strings.Cut(out, "\n")
	var h processHandle
	if err := json.Unmarshal([]byte(line), &h); err != nil || h.ID == "" {
		return "", false
	}
	return h.ID, true
}

// ProcessRow is one entry of process_list's output.
type ProcessRow struct {
	ID      string `json:"id"`
	Running bool   `json:"running"`
}

// noProcesses is process_list's output when there are none.
const noProcesses = "no background processes"

// ParseProcessList reads process_list's output: the processes and whether
// each runs. ok is false for an output that is neither of its forms.
func ParseProcessList(out string) (rows []ProcessRow, ok bool) {
	trimmed := strings.TrimSpace(out)
	if trimmed == noProcesses {
		return nil, true
	}
	if !strings.HasPrefix(trimmed, "[") {
		return nil, false
	}
	if err := json.Unmarshal([]byte(trimmed), &rows); err != nil {
		return nil, false
	}
	return rows, true
}

// UnknownProcess is the prefix of process_logs' and process_stop's answer
// for a process id the sandbox does not know.
const UnknownProcess = "no such process: "
