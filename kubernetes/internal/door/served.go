// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package door

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"k8s.io/apimachinery/pkg/types"

	portforwardv1 "github.com/gardenlinux/feos/go/gen/feos/portforward/v1"
	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
	"github.com/gardenlinux/feos/kubernetes/internal/sandbox"
)

// subExpose is the right to serve a sandbox's port on the internet.
const subExpose = "expose"

// Served serves the sandboxes' exposed ports: a request for
// <port>--<sandbox>--<namespace>.<domain>, which the cluster's Gateway
// terminated, goes to that port on the sandbox's loopback through FeOS's
// PortForwardService, waking the sandbox first. Whoever reaches the name
// reaches the port: exposing it is the decision (sandboxes/expose). A
// port that names its clients is not served here (ADR 0071): its name
// under domain is answered as one that no sandbox serves.
func (d *Door) Served(domain string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s, port, ok := d.servedPort(w, r, domain, sandboxv1.ScopeInternet)
		if !ok {
			return
		}
		d.pipe(w, r, s, port, nil, "client", r.Header.Get("X-Forwarded-For"))
	})
}

// servedPort finds the sandbox and port that the request's host names
// under domain in scope, and answers the request itself when there is
// none.
func (d *Door) servedPort(w http.ResponseWriter, r *http.Request, domain, scope string) (*sandboxv1.Sandbox, int32, bool) {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	host = strings.ToLower(host)
	if !strings.HasSuffix(host, "."+domain) {
		http.Error(w, "no such sandbox port", http.StatusNotFound)
		return nil, 0, false
	}
	s, port, err := d.Sandboxes.ByHost(r.Context(), host, scope)
	if err != nil {
		http.Error(w, "the sandboxes cannot be read", http.StatusServiceUnavailable)
		return nil, 0, false
	}
	if s == nil {
		http.Error(w, "no sandbox serves "+host, http.StatusNotFound)
		return nil, 0, false
	}
	return s, port, true
}

// pipe carries the request to the port of s: it wakes the sandbox and
// keeps it awake while the request runs, and passes it through FeOS's
// port forward as a pipe, so that upgrades pass. rewrite, if any, changes
// the request on its way; record are the fields of the door's line beside
// those of every served request (ADR 0070).
func (d *Door) pipe(w http.ResponseWriter, r *http.Request, s *sandboxv1.Sandbox, port int32, rewrite func(*httputil.ProxyRequest), record ...any) {
	key := types.NamespacedName{Namespace: s.Namespace, Name: s.Name}
	start := time.Now()
	d.Sandboxes.Begin(key)
	defer d.Sandboxes.End(key)
	t, code, err := d.wake(r.Context(), key, caller{})
	if err != nil {
		http.Error(w, err.Error(), code)
		return
	}
	status := 0
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetXForwarded()
			pr.Out.URL.Scheme, pr.Out.URL.Host = "http", fmt.Sprintf("127.0.0.1:%d", port)
			pr.Out.Host = pr.In.Host
			pr.Out.Header.Set("X-Forwarded-Proto", "https")
			if rewrite != nil {
				rewrite(pr)
			}
		},
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialPort(ctx, t.t.Conn, t.t.PodID, uint32(port))
			},
			ResponseHeaderTimeout: 10 * time.Minute,
		},
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			status = resp.StatusCode
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			status = http.StatusBadGateway
			http.Error(w, fmt.Sprintf("port %d of sandbox %s: %v", port, s.Name, err), http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
	attrs := []any{"kind", "http", "namespace", s.Namespace, "sandbox", s.Name, "pod", t.t.PodID,
		"port", port, "method", r.Method, "path", cut(r.URL.Path, 256), "status", status}
	attrs = append(attrs, record...)
	d.Records.Info("http", append(attrs, "durationMs", time.Since(start).Milliseconds())...)
}

// dialPort opens a connection to a port on the pod's loopback: a stream
// of PortForwardService that lives as long as the connection.
func dialPort(ctx context.Context, conn grpc.ClientConnInterface, podID string, port uint32) (net.Conn, error) {
	sctx, cancel := context.WithCancel(metadata.AppendToOutgoingContext(context.Background(), "feos-pod-id", podID))
	st, err := portforwardv1.NewPortForwardServiceClient(conn).Forward(sctx)
	if err == nil {
		err = st.Send(&portforwardv1.ForwardRequest{Frame: &portforwardv1.ForwardRequest_Open{Open: &portforwardv1.Open{Port: port}}})
	}
	ready := make(chan error, 1)
	if err == nil {
		go func() {
			m, err := st.Recv()
			if err == nil && m.GetReady() == nil {
				err = errors.New("the guest did not open the port")
			}
			ready <- err
		}()
		select {
		case err = <-ready:
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	if err != nil {
		cancel()
		return nil, fmt.Errorf("nothing listens on port %d: %w", port, err)
	}
	return &streamConn{st: st, cancel: cancel}, nil
}

// streamConn is a net.Conn over a PortForwardService stream.
type streamConn struct {
	st     portforwardv1.PortForwardService_ForwardClient
	cancel context.CancelFunc
	buf    []byte
	wmu    sync.Mutex
	once   sync.Once
}

func (c *streamConn) Read(p []byte) (int, error) {
	for len(c.buf) == 0 {
		m, err := c.st.Recv()
		if err != nil {
			return 0, io.EOF
		}
		c.buf = m.GetData()
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

func (c *streamConn) Write(p []byte) (int, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if err := c.st.Send(&portforwardv1.ForwardRequest{Frame: &portforwardv1.ForwardRequest_Data{Data: append([]byte(nil), p...)}}); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *streamConn) Close() error {
	c.once.Do(func() { _ = c.st.CloseSend(); c.cancel() })
	return nil
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "feos" }
func (pipeAddr) String() string  { return "sandbox" }

func (c *streamConn) LocalAddr() net.Addr              { return pipeAddr{} }
func (c *streamConn) RemoteAddr() net.Addr             { return pipeAddr{} }
func (c *streamConn) SetDeadline(time.Time) error      { return nil }
func (c *streamConn) SetReadDeadline(time.Time) error  { return nil }
func (c *streamConn) SetWriteDeadline(time.Time) error { return nil }

// expose is POST .../expose {"port": n}: the port is served, and the
// answer is its URL.
func (d *Door) expose(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Port int32 `json:"port"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	d.exposeRoute(w, r, body.Port, true)
}

// unexpose is DELETE .../expose/{port}.
func (d *Door) unexpose(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.PathValue("port"))
	if err != nil {
		writeError(w, http.StatusBadRequest, errors.New("the port is a number"))
		return
	}
	d.exposeRoute(w, r, int32(n), false)
}

func (d *Door) exposeRoute(w http.ResponseWriter, r *http.Request, port int32, on bool) {
	key := types.NamespacedName{Namespace: r.PathValue("namespace"), Name: r.PathValue("name")}
	c, err := d.auth.authenticate(r.Context(), bearer(r))
	if err != nil {
		writeError(w, http.StatusUnauthorized, err)
		return
	}
	if ok, err := d.auth.may(r.Context(), c, key.Namespace, key.Name, subExpose, "create"); err != nil || !ok {
		writeError(w, http.StatusForbidden, fmt.Errorf("%s may not expose ports of sandbox %s in %s", c.name(), key.Name, key.Namespace))
		return
	}
	url, err := d.Sandboxes.Expose(r.Context(), key, port, on)
	if err != nil {
		code := http.StatusBadGateway
		switch {
		case errors.Is(err, sandbox.ErrExposeDenied):
			code = http.StatusConflict
		case errors.Is(err, sandbox.ErrPort):
			code = http.StatusBadRequest
		}
		writeError(w, code, err)
		return
	}
	d.Records.Info("expose", "kind", "expose", "caller", c.name(), "namespace", key.Namespace, "sandbox", key.Name, "port", port, "exposed", on, "url", url)
	writeJSON(w, http.StatusOK, map[string]any{"port": port, "exposed": on, "url": url})
}
