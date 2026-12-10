// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Command apidocs writes the field tables of the API reference from the
// CRDs: apidocs <page> <CRD directory>.
package main

import (
	"fmt"
	"os"

	"github.com/gardenlinux/feos/kubernetes/internal/apidocs"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: apidocs <page> <CRD directory>")
		os.Exit(2)
	}
	page, err := os.ReadFile(os.Args[1])
	if err == nil {
		page, err = apidocs.Fill(page, os.Args[2])
	}
	if err == nil {
		err = os.WriteFile(os.Args[1], page, 0o644)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "apidocs:", err)
		os.Exit(1)
	}
}
