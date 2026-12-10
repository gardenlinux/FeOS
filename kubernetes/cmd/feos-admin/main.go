// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Command feos-admin is the admin UI of the sandboxes: a Go backend and a
// single-page application (admin/). A person signs in with a context of a
// kubeconfig; the backend passes the UI's requests to that cluster's API
// server with its credentials, and calls into sandboxes to the sandbox API.
// The namespaces are the tenants: what a person sees is what RBAC gives
// them.
//
//	feos-admin [--listen 127.0.0.1:8090] [--allowed-server https://...] [--sandbox-api-url https://feos-sandbox-api.feos-system.svc]
package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gardenlinux/feos/kubernetes/internal/admin"
	"github.com/gardenlinux/feos/kubernetes/internal/admin/ui"
)

type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

func main() {
	var (
		listen  = flag.String("listen", "127.0.0.1:8090", "where the UI is served")
		apiURL  = flag.String("sandbox-api-url", "", "the sandbox API's address, if reached directly (in the cluster: https://feos-sandbox-api.feos-system.svc); without it, a port forward to the leading replica with the person's credentials")
		apiNS   = flag.String("sandbox-api-namespace", "feos-system", "the installation's namespace")
		ttl     = flag.Duration("session-ttl", 12*time.Hour, "how long a sign-in lasts")
		secure  = flag.Bool("secure-cookies", false, "mark the session cookie Secure (behind a proxy that ends TLS)")
		sealKey = flag.String("seal-key-file", "", "a file of 32 bytes (or their base64): the key of the kubeconfigs browsers keep; without it, a random one per start")
		sealTTL = flag.Duration("seal-ttl", 30*24*time.Hour, "how long a kubeconfig kept in a browser can sign in")
		servers list
	)
	flag.Var(&servers, "allowed-server", "an API server a kubeconfig may name (repeat; none: any). Set it whenever others reach this server.")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var key []byte
	if *sealKey != "" {
		b, err := os.ReadFile(*sealKey)
		if err == nil && len(b) != 32 {
			b, err = base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
		}
		if err != nil || len(b) != 32 {
			log.Error("--seal-key-file: 32 bytes or their base64", "err", err)
			os.Exit(1)
		}
		key = b
	}
	s := &admin.Server{
		UI: ui.FS(), AllowedServers: servers, SessionTTL: *ttl, SecureCookies: *secure,
		SandboxAPIURL: *apiURL, SandboxAPINamespace: *apiNS, SealKey: key, SealTTL: *sealTTL, Log: log,
	}
	h, err := s.Handler(ctx)
	if err != nil {
		log.Error("feos-admin", "err", err)
		os.Exit(1)
	}
	srv := &http.Server{Addr: *listen, Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Info("feos-admin", "listen", *listen, "allowed_servers", servers.String(), "sandbox_api", *apiURL)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("feos-admin", "err", err)
		os.Exit(1)
	}
}
