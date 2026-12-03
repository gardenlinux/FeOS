// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package baseline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	containerv1 "github.com/gardenlinux/feos/go/gen/feos/container/v1"
	toolv1 "github.com/gardenlinux/feos/go/gen/feos/tool/v1"
)

// fakeNode is a node as Call and Write see it: ContainerService.Exec and
// the ToolService methods the tests call. It answers as the test scripted
// it before serving, and keeps what it was asked.
type fakeNode struct {
	containerv1.UnimplementedContainerServiceServer
	toolv1.UnimplementedToolServiceServer

	// exec answers an Exec: it sends the frames and returns the stream's
	// error. nil ends the stream without a frame.
	exec func(req *containerv1.ExecRequest, stream grpc.ServerStreamingServer[containerv1.ExecStreamFrame]) error
	// read and write answer ToolService's Read and Write.
	read  func(req *toolv1.ReadRequest) *toolv1.ReadResponse
	write func(req *toolv1.WriteRequest) *toolv1.WriteResponse

	mu sync.Mutex
	a  asked
}

// asked is what reached a fakeNode, in order.
type asked struct {
	podIDs [][]string // the feos-pod-id values of every call
	execs  []*containerv1.ExecRequest
	reads  []*toolv1.ReadRequest
	writes []*toolv1.WriteRequest
}

// called records a call's feos-pod-id metadata, under n.mu.
func (n *fakeNode) called(ctx context.Context) {
	md, _ := metadata.FromIncomingContext(ctx)
	n.a.podIDs = append(n.a.podIDs, md.Get(podIDMetadata))
}

// seen is what reached the node so far.
func (n *fakeNode) seen() asked {
	n.mu.Lock()
	defer n.mu.Unlock()
	return asked{
		podIDs: append([][]string(nil), n.a.podIDs...),
		execs:  append([]*containerv1.ExecRequest(nil), n.a.execs...),
		reads:  append([]*toolv1.ReadRequest(nil), n.a.reads...),
		writes: append([]*toolv1.WriteRequest(nil), n.a.writes...),
	}
}

func (n *fakeNode) Exec(req *containerv1.ExecRequest, stream grpc.ServerStreamingServer[containerv1.ExecStreamFrame]) error {
	n.mu.Lock()
	n.called(stream.Context())
	n.a.execs = append(n.a.execs, req)
	n.mu.Unlock()
	if n.exec == nil {
		return nil
	}
	return n.exec(req, stream)
}

func (n *fakeNode) Read(ctx context.Context, req *toolv1.ReadRequest) (*toolv1.ReadResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.called(ctx)
	n.a.reads = append(n.a.reads, req)
	return n.read(req), nil
}

func (n *fakeNode) Write(ctx context.Context, req *toolv1.WriteRequest) (*toolv1.WriteResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.called(ctx)
	n.a.writes = append(n.a.writes, req)
	return n.write(req), nil
}

// serve runs n as an in-process gRPC server and returns a connection to
// it.
func serve(t *testing.T, n *fakeNode) *grpc.ClientConn {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	s := grpc.NewServer()
	containerv1.RegisterContainerServiceServer(s, n)
	toolv1.RegisterToolServiceServer(s, n)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Serve(lis)
	}()
	cc, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cc.Close()
		s.Stop()
		<-done
	})
	return cc
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func outFrame(s string) *containerv1.ExecStreamFrame {
	return &containerv1.ExecStreamFrame{Frame: &containerv1.ExecStreamFrame_Stdout{Stdout: []byte(s)}}
}

func errFrame(s string) *containerv1.ExecStreamFrame {
	return &containerv1.ExecStreamFrame{Frame: &containerv1.ExecStreamFrame_Stderr{Stderr: []byte(s)}}
}

func exitFrame(code int32) *containerv1.ExecStreamFrame {
	return &containerv1.ExecStreamFrame{Frame: &containerv1.ExecStreamFrame_ExitCode{ExitCode: code}}
}

const testPod = "0190a5c8-7d1e-7c3a-9a5b-2f6d8e4c1b70"

// bash runs through ContainerService.Exec in the main container, in the
// sandbox's working directory, routed to the pod by feos-pod-id; its
// frames are the output and its last frame the exit code.
func TestCallBash(t *testing.T) {
	n := &fakeNode{exec: func(_ *containerv1.ExecRequest, stream grpc.ServerStreamingServer[containerv1.ExecStreamFrame]) error {
		for _, f := range []*containerv1.ExecStreamFrame{outFrame("hello\n"), errFrame("oops\n"), exitFrame(3)} {
			if err := stream.Send(f); err != nil {
				return err
			}
		}
		return nil
	}}
	target := Target{Conn: serve(t, n), PodID: testPod, Workdir: "/workspace/app"}

	var chunks []string
	// Another pod's ID in the caller's context gives way to the target's.
	ctx := metadata.AppendToOutgoingContext(testContext(t), podIDMetadata, "another-pod")
	res, err := Call(ctx, target, ToolBash, json.RawMessage(`{"command":"echo hello; echo oops >&2; exit 3"}`),
		func(chunk string) { chunks = append(chunks, chunk) })
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "hello\noops\n" || res.ExitCode != 3 || !res.IsError || res.Truncated {
		t.Errorf("result %+v", res)
	}
	if strings.Join(chunks, "|") != "hello\n|oops\n" {
		t.Errorf("progress %q", chunks)
	}
	a := n.seen()
	if len(a.execs) != 1 {
		t.Fatalf("%d execs", len(a.execs))
	}
	req := a.execs[0]
	if req.ContainerId != MainContainer || strings.Join(req.Command, "|") != "bash|-c|echo hello; echo oops >&2; exit 3" ||
		req.WorkingDir != "/workspace/app" {
		t.Errorf("exec request %v", req)
	}
	if len(a.podIDs) != 1 || len(a.podIDs[0]) != 1 || a.podIDs[0][0] != testPod {
		t.Errorf("feos-pod-id %q, want %q alone", a.podIDs, testPod)
	}

	// A sandbox without a working directory runs in the root; no
	// arguments are {}.
	target.Workdir = ""
	res, err = Call(testContext(t), target, ToolBash, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if req := n.seen().execs[1]; res.ExitCode != 3 || req.WorkingDir != "/" || strings.Join(req.Command, "|") != "bash|-c|" {
		t.Errorf("result %+v, exec request %v", res, req)
	}
}

// A tool the baseline does not have and arguments a tool does not take are
// an ArgError, and nothing reaches the node.
func TestCallRefused(t *testing.T) {
	n := &fakeNode{}
	target := Target{Conn: serve(t, n), PodID: testPod}
	for _, tc := range []struct{ tool, args, want string }{
		{"nope", `{}`, `unknown tool "nope"`},
		{"", `{}`, `unknown tool ""`},
		{ToolBash, `{"command":5}`, "json: cannot unmarshal number into Go struct field BashParams.command of type string"},
		{ToolBash, `{"command":`, "unexpected end of JSON input"},
		{ToolRg, `{"path":"/"}`, "pattern is required"},
		{ToolRead, `{"path":"/a","offset":-1}`, "offset must not be negative, got -1"},
		{ToolProcessStart, `{"command":"x","timeout":-1}`, "timeout must be 0 (no limit) or a number of seconds"},
	} {
		res, err := Call(testContext(t), target, tc.tool, json.RawMessage(tc.args), nil)
		var ae *ArgError
		if !errors.As(err, &ae) || err.Error() != tc.want {
			t.Errorf("%s %s: %T %v, want an ArgError %q", tc.tool, tc.args, err, err, tc.want)
		}
		if res != (Result{}) {
			t.Errorf("%s %s: result %+v", tc.tool, tc.args, res)
		}
	}

	// A call larger than the guest takes: an ArgError that is a
	// TooLargeError for a tool's arguments, the TooLargeError itself for
	// Write's content.
	big := strings.Repeat("x", MaxGuestRequest+1)
	args, err := json.Marshal(BashParams{Command: big})
	if err != nil {
		t.Fatal(err)
	}
	_, err = Call(testContext(t), target, ToolBash, args, nil)
	var ae *ArgError
	var tl *TooLargeError
	if !errors.As(err, &ae) || !errors.As(err, &tl) || tl.Tool != ToolBash {
		t.Errorf("a command too large: %T %v", err, err)
	}
	_, err = Write(testContext(t), target, "/big", []byte(big))
	if _, ok := err.(*TooLargeError); !ok {
		t.Errorf("a content too large: %T %v", err, err)
	}

	if c := len(n.seen().podIDs); c != 0 {
		t.Errorf("%d calls reached the node", c)
	}
}

// A call past its timeout is cut by this side and answers a TimeoutError
// with the output so far; a call its caller ends is not a timeout.
func TestCallTimeout(t *testing.T) {
	ended := make(chan struct{}, 2)
	n := &fakeNode{exec: func(_ *containerv1.ExecRequest, stream grpc.ServerStreamingServer[containerv1.ExecStreamFrame]) error {
		if err := stream.Send(outFrame("begun\n")); err != nil {
			return err
		}
		<-stream.Context().Done()
		ended <- struct{}{}
		return stream.Context().Err()
	}}
	target := Target{Conn: serve(t, n), PodID: testPod}

	start := time.Now()
	res, err := Call(testContext(t), target, ToolBash, json.RawMessage(`{"command":"sleep 60","timeout":1}`), nil)
	var te *TimeoutError
	if !errors.As(err, &te) || te.Seconds != 1 || err.Error() != "timeout after 1s" {
		t.Fatalf("%T %v, want a TimeoutError of 1 s", err, err)
	}
	if res.Text != "begun\n" || res.ExitCode != -1 {
		t.Errorf("result %+v, want the output so far", res)
	}
	if d := time.Since(start); d < time.Second || d > 10*time.Second {
		t.Errorf("the call took %v", d)
	}
	// The node's side of the call ended with it: the guest kills the
	// command there.
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the exec went on on the node after the timeout")
	}

	ctx, cancel := context.WithCancel(testContext(t))
	begun := make(chan struct{})
	var once sync.Once
	go func() {
		<-begun
		cancel()
	}()
	res, err = Call(ctx, target, ToolBash, json.RawMessage(`{"command":"sleep 60"}`),
		func(string) { once.Do(func() { close(begun) }) })
	if err == nil || errors.As(err, &te) || status.Code(err) != codes.Canceled {
		t.Errorf("a call its caller ended: %T %v", err, err)
	}
	if res.Text != "begun\n" {
		t.Errorf("result %+v, want the output so far", res)
	}
}

// A call that fails on the node answers the node's status as it is, and
// an exec stream that ends without an exit code is a failure, both with
// the output so far.
func TestCallFails(t *testing.T) {
	n := &fakeNode{exec: func(_ *containerv1.ExecRequest, stream grpc.ServerStreamingServer[containerv1.ExecStreamFrame]) error {
		return status.Error(codes.FailedPrecondition, "pod "+testPod+" is STOPPED")
	}}
	target := Target{Conn: serve(t, n), PodID: testPod}
	_, err := Call(testContext(t), target, ToolProcessList, nil, nil)
	if s, ok := status.FromError(err); !ok || s.Code() != codes.FailedPrecondition || s.Message() != "pod "+testPod+" is STOPPED" {
		t.Errorf("%T %v, want the node's status", err, err)
	}
	if req := n.seen().execs[0]; len(req.Command) != 3 || req.Command[0] != "python3" || req.Command[2] != ProcessListScript {
		t.Errorf("process_list's exec request %q", req.Command)
	}

	n = &fakeNode{exec: func(_ *containerv1.ExecRequest, stream grpc.ServerStreamingServer[containerv1.ExecStreamFrame]) error {
		return stream.Send(outFrame("half\n"))
	}}
	target = Target{Conn: serve(t, n), PodID: testPod}
	res, err := Call(testContext(t), target, ToolBash, json.RawMessage(`{"command":"x"}`), nil)
	if err == nil || err.Error() != "exec stream ended without exit code" {
		t.Errorf("a stream without an exit code: %v", err)
	}
	if res.Text != "half\n" || res.ExitCode != -1 {
		t.Errorf("result %+v, want the output so far", res)
	}
}

// Write sends the content as its bytes through ToolService.Write, the
// path taken against the working directory.
func TestWrite(t *testing.T) {
	n := &fakeNode{write: func(req *toolv1.WriteRequest) *toolv1.WriteResponse {
		if strings.HasPrefix(req.Path, "/etc/") {
			return &toolv1.WriteResponse{Error: "write " + req.Path + ": permission denied"}
		}
		return &toolv1.WriteResponse{}
	}}
	target := Target{Conn: serve(t, n), PodID: testPod, Workdir: "/workspace"}
	content := []byte{0xff, 0x00, 'x', '\n'}

	res, err := Write(testContext(t), target, "notes/a.bin", content)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "wrote /workspace/notes/a.bin\n" || res.ExitCode != 0 || res.IsError {
		t.Errorf("result %+v", res)
	}
	a := n.seen()
	if len(a.writes) != 1 {
		t.Fatalf("%d writes", len(a.writes))
	}
	req := a.writes[0]
	if req.Container != MainContainer || req.Path != "/workspace/notes/a.bin" || !bytes.Equal(req.Content, content) {
		t.Errorf("write request %q %q %x", req.Container, req.Path, req.Content)
	}
	if len(a.podIDs[0]) != 1 || a.podIDs[0][0] != testPod {
		t.Errorf("feos-pod-id %q", a.podIDs[0])
	}
	if len(a.execs) != 0 {
		t.Errorf("a write ran %d execs", len(a.execs))
	}

	// The guest's refusal is the tool's answer, not a failed call.
	res, err = Write(testContext(t), target, "/etc/x", []byte("y"))
	if err != nil || res.Text != "write /etc/x: permission denied\n" || res.ExitCode != 1 || !res.IsError {
		t.Errorf("a refused write: %+v %v", res, err)
	}
	if p := n.seen().writes[1].Path; p != "/etc/x" {
		t.Errorf("an absolute path became %q", p)
	}
}

// A tool of ToolService called by its JSON arguments: read's request and
// the lines of its answer.
func TestCallRead(t *testing.T) {
	n := &fakeNode{read: func(*toolv1.ReadRequest) *toolv1.ReadResponse {
		return &toolv1.ReadResponse{Text: "c\nd\n", Truncated: true}
	}}
	target := Target{Conn: serve(t, n), PodID: testPod, Workdir: "/workspace"}
	res, err := Call(testContext(t), target, ToolRead, json.RawMessage(`{"path":"a.txt","offset":3,"limit":2}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "c\nd\n" || res.ExitCode != 0 || res.FirstLine != 3 || !res.More {
		t.Errorf("result %+v", res)
	}
	a := n.seen()
	if len(a.reads) != 1 {
		t.Fatalf("%d reads", len(a.reads))
	}
	if req := a.reads[0]; req.Container != MainContainer || req.Path != "/workspace/a.txt" || req.Offset != 3 || req.Limit != 2 {
		t.Errorf("read request %v", req)
	}
	if len(a.podIDs[0]) != 1 || a.podIDs[0][0] != testPod {
		t.Errorf("feos-pod-id %q", a.podIDs[0])
	}
}
