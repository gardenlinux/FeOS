// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package apidocs

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	page = "../../docs/architecture/api.html"
	crds = "../../deploy/crds"
)

func TestThePagesTablesAreWhatTheCRDsSay(t *testing.T) {
	have, err := os.ReadFile(page)
	if err != nil {
		t.Fatal(err)
	}
	want, err := Fill(have, crds)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(have, want) {
		t.Fatal("docs/architecture/api.html's field tables are not what the CRDs say: run make -C kubernetes apidocs")
	}
}

// kubectl explain describes every field of every kind: each has a doc
// comment in api/.
func TestEveryFieldIsDescribed(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(crds, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f, "kustomization.yaml") {
			continue
		}
		root, err := readCRD(f)
		if err != nil {
			t.Fatal(err)
		}
		n++
		var walk func(s *schema, path string)
		walk = func(s *schema, path string) {
			for k, p := range s.Properties {
				if path == "" && k == "metadata" {
					continue
				}
				if strings.TrimSpace(p.Description) == "" {
					t.Errorf("%s: %s%s has no description", filepath.Base(f), path, k)
				}
				walk(p, path+k+".")
				if p.Items != nil {
					walk(p.Items, path+k+"[].")
				}
			}
		}
		walk(root, "")
	}
	if n != 4 {
		t.Fatalf("%d CRDs, not 4", n)
	}
}

func TestAPageWithoutItsPlacesIsRefused(t *testing.T) {
	if _, err := Fill([]byte("<html></html>"), crds); err == nil || !strings.Contains(err.Error(), "make apidocs: sandbox-spec") {
		t.Fatalf("%v", err)
	}
}
