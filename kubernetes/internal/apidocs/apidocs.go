// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Package apidocs writes the field tables of the API reference
// (docs/architecture/api.html) from the CRDs' schemas, which controller-gen
// makes of the Go types in api/: a field's doc comment is what kubectl
// explain shows and what the reference says. The rest of the page, prose,
// examples, conditions and lifecycle, is written by hand.
//
// A table stands between two comments of the page:
//
//	<!-- make apidocs: sandbox-spec -->
//	...
//	<!-- end: sandbox-spec -->
package apidocs

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/yaml"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// schema is the part of an OpenAPI v3 schema of a CRD the tables show.
type schema struct {
	Type        string             `json:"type"`
	Description string             `json:"description"`
	Properties  map[string]*schema `json:"properties"`
	Items       *schema            `json:"items"`
	Required    []string           `json:"required"`
	Enum        []any              `json:"enum"`
	Minimum     *float64           `json:"minimum"`
	Maximum     *float64           `json:"maximum"`
	Format      string             `json:"format"`
	Pattern     string             `json:"pattern"`
	IntOrString bool               `json:"x-kubernetes-int-or-string"`
	Validations []validation       `json:"x-kubernetes-validations"`
}

type validation struct {
	Rule      string `json:"rule"`
	FieldPath string `json:"fieldPath"`
}

type crd struct {
	Spec struct {
		Versions []struct {
			Name   string `json:"name"`
			Schema struct {
				OpenAPIV3Schema *schema `json:"openAPIV3Schema"`
			} `json:"schema"`
		} `json:"versions"`
	} `json:"spec"`
}

// part is a subtree of a kind's schema shown in a table: the fields under
// path, named with prefix, in the order of the Go type's fields.
type part struct {
	path   string
	prefix string
	typ    reflect.Type
}

// table is one generated table.
type table struct {
	name string
	// file is the CRD's file in the CRD directory.
	file  string
	parts []part
	// change adds the column that says whether a field is fixed when the
	// object is made, from the transition rules of the kind's root.
	change bool
	// opaque are fields whose own fields the table does not list, with the
	// type it shows for them.
	opaque map[string]string
}

var tables = []table{
	{name: "sandbox-spec", file: "sandbox.feos.neonephos.org_sandboxes.yaml", change: true,
		parts:  []part{{"spec", "", reflect.TypeFor[sandboxv1.SandboxSpec]()}},
		opaque: map[string]string{"spec.imagePullSecrets": "[]{name}"}},
	{name: "sandbox-status", file: "sandbox.feos.neonephos.org_sandboxes.yaml",
		parts:  []part{{"status", "", reflect.TypeFor[sandboxv1.SandboxStatus]()}},
		opaque: map[string]string{"status.resolved": "object, as spec", "status.conditions": "[]Condition"}},
	{name: "httpcredential", file: "sandbox.feos.neonephos.org_httpcredentials.yaml",
		parts: []part{{"spec", "", reflect.TypeFor[sandboxv1.HTTPCredentialSpec]()},
			{"status", "status.", reflect.TypeFor[sandboxv1.HTTPCredentialStatus]()}},
		opaque: map[string]string{"status.conditions": "[]Condition"}},
	{name: "sandboxnode", file: "sandbox.feos.neonephos.org_sandboxnodes.yaml",
		parts: []part{{"status", "status.", reflect.TypeFor[sandboxv1.SandboxNodeStatus]()}}},
	{name: "imagebake", file: "sandbox.feos.neonephos.org_imagebakes.yaml",
		parts: []part{{"spec", "spec.", reflect.TypeFor[sandboxv1.ImageBakeSpec]()},
			{"status", "status.", reflect.TypeFor[sandboxv1.ImageBakeStatus]()}}},
}

// Fill returns page with every table made anew from the CRDs in dir.
func Fill(page []byte, dir string) ([]byte, error) {
	for _, t := range tables {
		rows, err := t.make(dir)
		if err != nil {
			return nil, fmt.Errorf("table %s: %w", t.name, err)
		}
		begin := []byte("<!-- make apidocs: " + t.name + " -->\n")
		end := []byte("<!-- end: " + t.name + " -->")
		i := bytes.Index(page, begin)
		j := bytes.Index(page, end)
		if i < 0 || j < i {
			return nil, fmt.Errorf("the page has no place for the table %s: %s ... %s", t.name, bytes.TrimSpace(begin), end)
		}
		page = slices.Concat(page[:i+len(begin)], []byte(rows), page[j:])
	}
	return page, nil
}

func (t table) make(dir string) (string, error) {
	root, err := readCRD(filepath.Join(dir, t.file))
	if err != nil {
		return "", err
	}
	var fixed map[string]bool
	if t.change {
		fixed = fixedFields(root)
	}
	var b strings.Builder
	b.WriteString(`<div class="tbl"><table>` + "\n")
	if t.change {
		b.WriteString("  <tr><th>Field</th><th>Type</th><th>Change</th><th>What</th></tr>\n")
	} else {
		b.WriteString("  <tr><th>Field</th><th>Type</th><th>What</th></tr>\n")
	}
	for _, p := range t.parts {
		s := root.Properties[p.path]
		if s == nil {
			return "", fmt.Errorf("%s has no %s", t.file, p.path)
		}
		t.rows(&b, s, p.typ, p.path, p.prefix, fixed)
	}
	b.WriteString("</table></div>\n")
	return b.String(), nil
}

// rows writes a row for every field of s, at path, and those of its
// objects and lists of objects, in the order of the fields of its Go type
// typ.
func (t table) rows(b *strings.Builder, s *schema, typ reflect.Type, path, name string, fixed map[string]bool) {
	fields := goFields(typ)
	for _, k := range ordered(s.Properties, fields) {
		f := s.Properties[k]
		fpath, fname := path+"."+k, name+k
		shown, opaque := t.opaque[fpath]
		if !opaque {
			shown = typeOf(f)
		}
		if slices.Contains(s.Required, k) {
			shown += ", required"
		}
		b.WriteString(`  <tr><td class="f">` + escape(fname) + "</td><td>" + escape(shown) + "</td>")
		if fixed != nil {
			change := "in place"
			if top, _, _ := strings.Cut(fname, "."); fixed[strings.TrimSuffix(top, "[]")] {
				change = "fixed"
			}
			b.WriteString("<td>" + change + "</td>")
		}
		b.WriteString("<td>" + escape(prose(f.Description)) + "</td></tr>\n")
		if opaque {
			continue
		}
		switch {
		case len(f.Properties) > 0:
			t.rows(b, f, typeOfField(fields, k), fpath, fname+".", fixed)
		case f.Items != nil && len(f.Items.Properties) > 0:
			t.rows(b, f.Items, typeOfField(fields, k), fpath+"[]", fname+"[].", fixed)
		}
	}
}

// goField is a struct field as JSON names it, with its type: a pointer's or
// a slice's element type for those.
type goField struct {
	name string
	typ  reflect.Type
}

// goFields are the fields of a struct type, in their order.
func goFields(typ reflect.Type) []goField {
	typ = elem(typ)
	if typ == nil || typ.Kind() != reflect.Struct {
		return nil
	}
	var out []goField
	for i := range typ.NumField() {
		f := typ.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name != "" && name != "-" {
			out = append(out, goField{name, elem(f.Type)})
		}
	}
	return out
}

func elem(typ reflect.Type) reflect.Type {
	for typ != nil && (typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice) {
		typ = typ.Elem()
	}
	return typ
}

// ordered are the names of props in the order of the Go type's fields,
// then any the type does not have, by name.
func ordered(props map[string]*schema, fields []goField) []string {
	var keys []string
	for _, f := range fields {
		if props[f.name] != nil {
			keys = append(keys, f.name)
		}
	}
	for _, k := range sortedKeys(props) {
		if !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	return keys
}

// typeOfField is the Go type of the field name among fields; nil if there
// is none.
func typeOfField(fields []goField, name string) reflect.Type {
	for _, f := range fields {
		if f.name == name {
			return f.typ
		}
	}
	return nil
}

// fixedFields are the fields of a kind's spec that its root's transition
// rules keep as they were made: those a rule with oldSelf names in its
// fieldPath, .spec.<field>.
func fixedFields(root *schema) map[string]bool {
	fixed := map[string]bool{}
	for _, v := range root.Validations {
		if f, ok := strings.CutPrefix(v.FieldPath, ".spec."); ok && strings.Contains(v.Rule, "oldSelf") {
			fixed[f] = true
		}
	}
	return fixed
}

// typeOf is a field's type as the tables show it.
func typeOf(s *schema) string {
	switch {
	case s.IntOrString:
		return "quantity"
	case len(s.Enum) > 0:
		var vs []string
		for _, e := range s.Enum {
			vs = append(vs, fmt.Sprint(e))
		}
		return strings.Join(vs, " | ")
	}
	switch s.Type {
	case "string":
		switch {
		case s.Format == "date-time":
			return "time"
		case strings.Contains(s.Pattern, "(ns|us|ms|s|m|h)"):
			return "duration"
		}
		return "string"
	case "integer":
		switch {
		case s.Minimum != nil && s.Maximum != nil:
			return fmt.Sprintf("%g–%g", *s.Minimum, *s.Maximum)
		case s.Minimum != nil:
			return fmt.Sprintf("int ≥ %g", *s.Minimum)
		}
		return "int"
	case "boolean":
		return "bool"
	case "array":
		if s.Items == nil {
			return "[]"
		}
		return "[]" + typeOf(s.Items)
	}
	return "object"
}

// escape makes text the content of an element: the page's own quotes stay
// as they are.
var escape = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace

// prose is a description as one paragraph.
func prose(d string) string {
	return strings.Join(strings.Fields(d), " ")
}

func readCRD(file string) (*schema, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var c crd
	if err := yaml.NewYAMLOrJSONDecoder(f, 4096).Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if len(c.Spec.Versions) != 1 || c.Spec.Versions[0].Schema.OpenAPIV3Schema == nil {
		return nil, fmt.Errorf("%s: not one version with a schema", file)
	}
	return c.Spec.Versions[0].Schema.OpenAPIV3Schema, nil
}

func sortedKeys(m map[string]*schema) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
