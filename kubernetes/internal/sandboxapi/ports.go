// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandboxapi

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"google.golang.org/grpc/metadata"

	portforwardv1 "github.com/gardenlinux/feos/go/gen/feos/portforward/v1"
)

// upgradeProtocol is the Upgrade a port forward asks for: after the
// sandbox API's 101, the connection is a pipe to the port on the
// sandbox's loopback (FeOS's PortForwardService).
const upgradeProtocol = "feos-portforward"

// port forwards one connection to a port in the sandbox, for a person who
// looks at what an agent built (ADR 0070). The connection keeps the
// sandbox awake while it is open.
func (srv *Server) port(w http.ResponseWriter, r *http.Request) {
	port, err := strconv.ParseUint(r.PathValue("port"), 10, 16)
	if err != nil || port == 0 {
		writeError(w, http.StatusBadRequest, errors.New("the port is 1 to 65535"))
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), upgradeProtocol) || r.ProtoMajor != 1 {
		writeError(w, http.StatusUpgradeRequired, fmt.Errorf("a port forward is an HTTP/1.1 Upgrade: %s", upgradeProtocol))
		return
	}
	t, ok := srv.admit(w, r, subPortForward, "create")
	if !ok {
		return
	}
	defer srv.Sandboxes.End(t.key)
	ctx := metadata.AppendToOutgoingContext(r.Context(), "feos-pod-id", t.t.PodID)
	st, err := portforwardv1.NewPortForwardServiceClient(t.t.Conn).Forward(ctx)
	if err == nil {
		err = st.Send(&portforwardv1.ForwardRequest{Frame: &portforwardv1.ForwardRequest_Open{Open: &portforwardv1.Open{Port: uint32(port)}}})
	}
	var first *portforwardv1.ForwardResponse
	if err == nil {
		first, err = st.Recv()
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Errorf("port %d: %w", port, err))
		return
	}
	if first.GetReady() == nil {
		writeError(w, http.StatusBadGateway, fmt.Errorf("port %d: the guest did not open it", port))
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		writeError(w, http.StatusInternalServerError, errors.New("the connection cannot be taken over"))
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + upgradeProtocol + "\r\n\r\n")
	if err := rw.Flush(); err != nil {
		return
	}
	srv.Records.Info("portforward", "kind", "portforward", "caller", t.caller.name(), "namespace", t.key.Namespace,
		"sandbox", t.key.Name, "pod", t.t.PodID, "port", port)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() { _ = st.CloseSend() }()
		pipeUp(rw.Reader, func(b []byte) error {
			return st.Send(&portforwardv1.ForwardRequest{Frame: &portforwardv1.ForwardRequest_Data{Data: b}})
		})
	}()
	for {
		m, err := st.Recv()
		if err != nil {
			break
		}
		if data := m.GetData(); len(data) > 0 {
			if _, err := conn.Write(data); err != nil {
				break
			}
		}
	}
	_ = conn.Close()
	wg.Wait()
}

func pipeUp(r *bufio.Reader, send func([]byte) error) {
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if send(append([]byte(nil), buf[:n]...)) != nil {
				return
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return
			}
			return
		}
	}
}
