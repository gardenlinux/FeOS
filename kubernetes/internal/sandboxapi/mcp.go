// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandboxapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/apimachinery/pkg/types"

	"github.com/gardenlinux/feos/go/baseline"
)

// need is the right a tool needs (ADR 0070).
func need(tool string) (sub, verb string) {
	switch tool {
	case baseline.ToolRead, baseline.ToolLs, baseline.ToolRg, baseline.ToolFd:
		return subFiles, "get"
	case baseline.ToolWrite, baseline.ToolEdit:
		return subFiles, "update"
	}
	return subExec, "create"
}

type mcpKey struct{}

type mcpCall struct {
	key    types.NamespacedName
	caller caller
	tools  []baseline.Spec
	// expose: the caller may serve the sandbox's ports (expose_port), and
	// the sandbox's spec does not deny it (ADR 0070).
	expose bool
}

// mcp is the sandbox as an MCP server: stateless, so any replica answers
// any request; it offers the tools the caller's rights admit (ADR 0070).
func (srv *Server) mcp() http.Handler {
	h := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		mc, _ := r.Context().Value(mcpKey{}).(*mcpCall)
		s := mcp.NewServer(&mcp.Implementation{Name: "feos-sandbox", Version: srv.Version}, &mcp.ServerOptions{
			Instructions: "Tools run in an isolated, persistent sandbox (" + mc.key.String() + "). " +
				"Files survive across sessions; the sandbox is not shared with other sandboxes.",
		})
		for _, sp := range mc.tools {
			name := sp.Name
			s.AddTool(&mcp.Tool{Name: name, Description: sp.Description, InputSchema: sp.InputSchema},
				func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return srv.mcpCall(ctx, mc, name, req)
				})
		}
		if mc.expose {
			srv.addExposeTools(s, mc)
		}
		return s
	}, &mcp.StreamableHTTPOptions{Stateless: true, PropagateRequestCancellation: true, DisableLocalhostProtection: true})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		key := types.NamespacedName{Namespace: r.PathValue("namespace"), Name: r.PathValue("name")}
		c, err := srv.auth.authenticate(ctx, bearer(r))
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="sandbox.feos.neonephos.org"`)
			writeError(w, http.StatusUnauthorized, err)
			return
		}
		mc := &mcpCall{key: key, caller: c}
		for _, sp := range baseline.Specs() {
			sub, verb := need(sp.Name)
			if ok, err := srv.auth.may(ctx, c, key.Namespace, key.Name, sub, verb); err == nil && ok {
				mc.tools = append(mc.tools, sp)
			}
		}
		if srv.PortDomain != "" {
			if ok, err := srv.auth.may(ctx, c, key.Namespace, key.Name, subExpose, "create"); err == nil && ok {
				mc.expose = srv.Sandboxes.ExposeByCall(ctx, key) == nil
			}
		}
		if len(mc.tools) == 0 {
			writeError(w, http.StatusForbidden, errors.New(c.name()+" may use no tool of sandbox "+key.Name+" in "+key.Namespace))
			return
		}
		h.ServeHTTP(w, r.WithContext(context.WithValue(ctx, mcpKey{}, mc)))
	})
}

func (srv *Server) mcpCall(ctx context.Context, mc *mcpCall, tool string, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	sub, verb := need(tool)
	if ok, err := srv.auth.may(ctx, mc.caller, mc.key.Namespace, mc.key.Name, sub, verb); err != nil || !ok {
		return errorResult(mc.caller.name() + " may not use " + tool + " any more"), nil
	}
	srv.Sandboxes.Begin(mc.key)
	t, _, err := srv.wake(ctx, mc.key, mc.caller)
	if err != nil {
		srv.Sandboxes.End(mc.key)
		return errorResult("error: " + err.Error()), nil
	}
	var progress func(string)
	stop := func() {}
	if tok := req.Params.GetProgressToken(); tok != nil && req.Session != nil {
		var mu sync.Mutex
		n := 0
		beat := func() {
			mu.Lock()
			n++
			p := n
			mu.Unlock()
			_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: tok, Progress: float64(p)})
		}
		progress = func(string) { beat() }
		done := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			tk := time.NewTicker(10 * time.Second)
			defer tk.Stop()
			for {
				select {
				case <-done:
					return
				case <-ctx.Done():
					return
				case <-tk.C:
					beat()
				}
			}
		}()
		stop = func() { close(done); wg.Wait() }
	}
	start := time.Now()
	res, err := baseline.Call(ctx, t.t, tool, req.Params.Arguments, progress)
	srv.Sandboxes.End(mc.key)
	stop()
	srv.record(t, tool, req.Params.Arguments, res, err, start)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	text, isErr := baseline.RenderText(res, err)
	content := []mcp.Content{&mcp.TextContent{Text: text}}
	if err == nil && res.Image != nil {
		content = append(content, &mcp.ImageContent{Data: res.Image.Data, MIMEType: res.Image.MediaType})
	}
	return &mcp.CallToolResult{Content: content, IsError: isErr}, nil
}

func errorResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}, IsError: true}
}

// The integration's own tools beside FeOS's baseline (ADR 0070): they
// concern the sandbox's address, not its guest.
var (
	exposeSchema = json.RawMessage(`{"properties":{"port":{"description":"The TCP port an HTTP server in the sandbox listens on, on 0.0.0.0 or 127.0.0.1","type":"integer"}},"required":["port"],"type":"object"}`)
	exposeText   = "Serve an HTTP server of this sandbox on the internet: anyone with the returned URL reaches the port, for as long as it is exposed. " +
		"Start the server first (process_start), listening on 0.0.0.0 or 127.0.0.1. A call to the URL wakes the sandbox when it sleeps. " +
		"Use it to show what you built; unexpose_port ends it."
	unexposeText = "Stop serving a port of this sandbox that expose_port served."
)

func (srv *Server) addExposeTools(s *mcp.Server, mc *mcpCall) {
	for _, t := range []struct {
		name, text string
		on         bool
	}{{"expose_port", exposeText, true}, {"unexpose_port", unexposeText, false}} {
		t := t
		s.AddTool(&mcp.Tool{Name: t.name, Description: t.text, InputSchema: exposeSchema},
			func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				var p struct {
					Port int32 `json:"port"`
				}
				if err := json.Unmarshal(req.Params.Arguments, &p); err != nil {
					return errorResult("error: " + err.Error()), nil
				}
				if ok, err := srv.auth.may(ctx, mc.caller, mc.key.Namespace, mc.key.Name, subExpose, "create"); err != nil || !ok {
					return errorResult(mc.caller.name() + " may not expose ports any more"), nil
				}
				url, err := srv.Sandboxes.Expose(ctx, mc.key, p.Port, t.on)
				if err != nil {
					return errorResult("error: " + err.Error()), nil
				}
				srv.Records.Info("expose", "kind", "expose", "caller", mc.caller.name(), "namespace", mc.key.Namespace,
					"sandbox", mc.key.Name, "port", p.Port, "exposed", t.on, "url", url)
				text := fmt.Sprintf("port %d is no longer served", p.Port)
				if t.on {
					text = fmt.Sprintf("port %d is served at %s", p.Port, url)
				}
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
			})
	}
}
