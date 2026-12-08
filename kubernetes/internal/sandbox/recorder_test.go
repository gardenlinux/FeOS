// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"encoding/json"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type sinkRecord struct {
	created *corev1.Event
	patch   []byte
}

func (s *sinkRecord) Create(e *corev1.Event) (*corev1.Event, error) { s.created = e; return e, nil }
func (s *sinkRecord) Update(e *corev1.Event) (*corev1.Event, error) { return e, nil }
func (s *sinkRecord) Patch(e *corev1.Event, d []byte) (*corev1.Event, error) {
	s.patch = d
	return e, nil
}

func TestMicroSink(t *testing.T) {
	at := time.Date(2026, 12, 2, 23, 48, 44, 123456789, time.UTC)
	rec := &sinkRecord{}
	s := microSink{rec}
	_, _ = s.Create(&corev1.Event{Reason: "Running", LastTimestamp: metav1.NewTime(at)})
	e := rec.created
	if got := e.EventTime.UTC().Format(metav1.RFC3339Micro); got != "2026-12-02T23:48:44.123456Z" {
		t.Errorf("eventTime %s", got)
	}
	if e.ReportingController != component || e.ReportingInstance == "" || e.Action != "Running" {
		t.Errorf("reporting %q %q, action %q", e.ReportingController, e.ReportingInstance, e.Action)
	}

	later := at.Add(1500 * time.Millisecond)
	_, _ = s.Patch(&corev1.Event{LastTimestamp: metav1.NewTime(later)}, []byte(`{"count":2,"lastTimestamp":"2026-12-02T23:48:45Z"}`))
	var p map[string]any
	if err := json.Unmarshal(rec.patch, &p); err != nil {
		t.Fatal(err)
	}
	if p["count"] != float64(2) || p["eventTime"] != "2026-12-02T23:48:45.623456Z" {
		t.Errorf("patch %s", rec.patch)
	}
}
