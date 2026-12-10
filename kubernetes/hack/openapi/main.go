// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Command openapi writes the sandbox API's OpenAPI document, made from its
// routes, to the file it is given: make -C kubernetes openapi writes
// docs/architecture/sandbox-api.openapi.json, which a test of
// internal/sandboxapi compares with what the routes make.
package main

import (
	"fmt"
	"os"

	"github.com/gardenlinux/feos/kubernetes/internal/sandboxapi"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: openapi <file>")
		os.Exit(2)
	}
	doc, err := sandboxapi.OpenAPI()
	if err == nil {
		err = os.WriteFile(os.Args[1], doc, 0o644)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "openapi:", err)
		os.Exit(1)
	}
}
