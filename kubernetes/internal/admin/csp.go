// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package admin

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"io/fs"
	"net/http"
	"strings"
)

// csp is the Content-Security-Policy of everything served: scripts from
// this origin only, and in addition the inline scripts a page's own
// hashes allow (scripts), if it has any.
func csp(scripts string) string {
	src := "script-src 'self'"
	if scripts != "" {
		src += " " + scripts
	}
	return "default-src 'self'; " + src + "; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; " +
		"frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
}

// pageScripts finds the UI's HTML files with inline scripts, such as the
// API explorer, a page of one file: for each, the CSP sources that allow
// exactly its scripts, by their SHA-256. The files are embedded, so this
// is done once; no other inline script runs.
func pageScripts(ui fs.FS) (map[string]string, error) {
	out := map[string]string{}
	if ui == nil {
		return out, nil
	}
	err := fs.WalkDir(ui, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".html") {
			return err
		}
		b, err := fs.ReadFile(ui, p)
		if err != nil {
			return err
		}
		var srcs []string
		for _, script := range inlineScripts(b) {
			sum := sha256.Sum256(script)
			srcs = append(srcs, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'")
		}
		if len(srcs) > 0 {
			out[p] = strings.Join(srcs, " ")
		}
		return nil
	})
	return out, err
}

// allowScripts gives the page about to be served, a file of the UI, the
// CSP that allows its inline scripts, if it has any.
func (s *Server) allowScripts(w http.ResponseWriter, file string) {
	if scripts := s.scripts[file]; scripts != "" {
		w.Header().Set("Content-Security-Policy", csp(scripts))
	}
}

// inlineScripts is the text of each inline script of an HTML document as a
// browser hashes it for the CSP: newlines normalized to \n, from the start
// tag's end to the first </script. A script with a src attribute is none.
// It reads the pages here, not every HTML there is: it skips comments, but
// a "<script" in other text, as in a <style>, counts as a script, whose
// hash then allows nothing that runs.
func inlineScripts(doc []byte) [][]byte {
	doc = bytes.ReplaceAll(doc, []byte("\r\n"), []byte("\n"))
	doc = bytes.ReplaceAll(doc, []byte("\r"), []byte("\n"))
	// HTML's names ignore ASCII case; lower keeps doc's byte offsets.
	lower := make([]byte, len(doc))
	for i, c := range doc {
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		lower[i] = c
	}
	isEnd := func(i int) bool { return i >= len(lower) || strings.IndexByte("\t\n\f />", lower[i]) >= 0 }
	var out [][]byte
	for i := 0; i < len(lower); {
		next := bytes.IndexByte(lower[i:], '<')
		if next < 0 {
			break
		}
		i += next
		switch {
		case bytes.HasPrefix(lower[i:], []byte("<!--")):
			end := bytes.Index(lower[i+4:], []byte("-->"))
			if end < 0 {
				return out
			}
			i += 4 + end + 3
		case bytes.HasPrefix(lower[i:], []byte("<script")) && isEnd(i+7):
			gt := tagEnd(lower[i:])
			if gt < 0 {
				return out
			}
			tag, body := lower[i+7:i+gt], i+gt+1
			end := body
			for {
				k := bytes.Index(lower[end:], []byte("</script"))
				if k < 0 {
					return out
				}
				end += k
				if isEnd(end + 8) {
					break
				}
				end += 8
			}
			if !hasSrc(tag) {
				out = append(out, doc[body:end])
			}
			i = end + 8
		default:
			i++
		}
	}
	return out
}

// hasSrc says whether a tag's attributes, lower case, name src.
func hasSrc(attrs []byte) bool {
	for i := 0; i < len(attrs); {
		if strings.IndexByte("\t\n\f /", attrs[i]) >= 0 {
			i++
			continue
		}
		start := i
		for i < len(attrs) && strings.IndexByte("\t\n\f /=", attrs[i]) < 0 {
			i++
		}
		if string(attrs[start:i]) == "src" {
			return true
		}
		for i < len(attrs) && strings.IndexByte("\t\n\f ", attrs[i]) >= 0 {
			i++
		}
		if i >= len(attrs) || attrs[i] != '=' {
			continue
		}
		for i++; i < len(attrs) && strings.IndexByte("\t\n\f ", attrs[i]) >= 0; i++ {
		}
		if i < len(attrs) && (attrs[i] == '"' || attrs[i] == '\'') {
			end := bytes.IndexByte(attrs[i+1:], attrs[i])
			if end < 0 {
				return false
			}
			i += end + 2
			continue
		}
		for i < len(attrs) && strings.IndexByte("\t\n\f ", attrs[i]) < 0 {
			i++
		}
	}
	return false
}

// tagEnd is the offset of the ">" that ends the tag at the start of b,
// outside quoted values.
func tagEnd(b []byte) int {
	var quote byte
	for i, c := range b {
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '>':
			return i
		}
	}
	return -1
}
