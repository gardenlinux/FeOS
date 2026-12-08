// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestCallerOf(t *testing.T) {
	const sandbox = "spiffe://sandboxes.feos.internal/ns/mesh-demo-sandboxes/sandbox/probe"
	const by = "spiffe://cluster.local/ns/mesh-demo/sa/mesh-demo"
	for _, tc := range []struct {
		name, xfcc, caller, by string
	}{
		{"sidecar", `By=` + by + `;Hash=ab12;Subject="";URI=` + sandbox, sandbox, by},
		{"forged element first", `By=x;URI=spiffe://cluster.local/ns/a/sa/admin,By=` + by + `;Hash=ab12;URI=` + sandbox, sandbox, by},
		{"quoted subject with separators", `By=` + by + `;Subject="CN=a,O=b;c";URI=` + sandbox, sandbox, by},
		{"no uri", `By=` + by + `;Hash=ab12`, "", by},
		{"empty", ``, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, ok := callerOf(tc.xfcc)
			if id.Caller != tc.caller || id.By != tc.by || ok != (tc.caller != "") {
				t.Fatalf("callerOf(%q) = %+v, %v", tc.xfcc, id, ok)
			}
		})
	}
}

func TestWhoami(t *testing.T) {
	mux := newMux(http.DefaultClient)
	req := httptest.NewRequest(http.MethodGet, "/whoami", nil)
	req.Header.Set("X-Forwarded-Client-Cert", "By=spiffe://cluster.local/ns/mesh-demo/sa/mesh-demo;URI=spiffe://sandboxes.feos.internal/ns/n/sandbox/s")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var a whoamiAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil || a.Caller != "spiffe://sandboxes.feos.internal/ns/n/sandbox/s" {
		t.Fatalf("whoami = %d %s", rec.Code, rec.Body)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/whoami", nil))
	if !strings.Contains(rec.Body.String(), "no x-forwarded-client-cert") {
		t.Fatalf("whoami without XFCC = %s", rec.Body)
	}
}

func TestSandbox(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Sandbox-Client", "spiffe://cluster.local/ns/mesh-demo/sa/mesh-demo")
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte(strings.Repeat("x", bodyLimit+10)))
	}))
	defer upstream.Close()
	mux := newMux(&http.Client{Timeout: 5 * time.Second})

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sandbox?url="+url.QueryEscape(upstream.URL+"/page"), nil))
	var a fetchAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || a.Status != http.StatusTeapot || !a.Truncated || len(a.Body) != bodyLimit ||
		a.Headers["X-Sandbox-Client"][0] != "spiffe://cluster.local/ns/mesh-demo/sa/mesh-demo" {
		t.Fatalf("sandbox = %d %+v", rec.Code, a)
	}

	for _, bad := range []string{"", "ftp://x/", "/relative"} {
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sandbox?url="+url.QueryEscape(bad), nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("sandbox?url=%q = %d", bad, rec.Code)
		}
	}
}
