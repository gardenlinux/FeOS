// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package door

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gardenlinux/feos/kubernetes/internal/sink"
)

func TestTheDoorIssuesTheSinksCertificateOnlyWithASink(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	reached := 0
	for _, withSink := range []bool{false, true} {
		d := &Door{Log: log, Records: log}
		if withSink {
			d.Sink = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reached++; w.WriteHeader(http.StatusTeapot) })
		}
		srv := httptest.NewServer(d.Handler())
		resp, err := http.Post(srv.URL+sink.Path, "application/json", nil)
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		want := http.StatusNotFound
		if withSink {
			want = http.StatusTeapot
		}
		if resp.StatusCode != want {
			t.Fatalf("with a sink %v: %d, want %d", withSink, resp.StatusCode, want)
		}
	}
	if reached != 1 {
		t.Fatalf("the sink's handler was reached %d times", reached)
	}
}
