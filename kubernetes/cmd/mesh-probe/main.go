// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Command mesh-probe tries a mesh's handshakes with the installation's
// certificates (ADR 0071): it issues test certificates, dials a service of
// the mesh with a sandbox's certificate as the node's process does, and
// serves as the sandbox API's entrance does for a proxy of the mesh.
//
//	mesh-probe issue --kind client|server --key ed25519|p256 --out DIR
//	mesh-probe dial  --addr HOST:PORT --cert C --key K --roots R [--matrix]
//	mesh-probe serve --cert C --key K --client-roots R
//	mesh-probe wait
//
// issue runs on the operator's machine and reads the installation's
// issuer from its Secret with kubectl; dial and serve run in pods of the
// cluster; wait keeps a pod alive for kubectl exec.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

const usage = `usage: mesh-probe <command> [flags]

commands:
  issue   issue a sandbox's (client) or the sandbox API's (server) certificate with the installation's issuer
  dial    dial a TLS server with a client certificate and send one HTTP request; --matrix for every ALPN set
  serve   serve TLS 1.3 with a client certificate and echo each request with the client's ID
  wait    block until terminated

run "mesh-probe <command> -h" for its flags
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "issue":
		err = runIssue(ctx, args, os.Stdout)
	case "dial":
		err = runDial(ctx, args, os.Stdout)
	case "serve":
		err = runServe(ctx, args, os.Stdout)
	case "wait":
		<-ctx.Done()
	case "-h", "-help", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "mesh-probe:", err)
		os.Exit(1)
	}
}
