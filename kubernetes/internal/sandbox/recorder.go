// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"encoding/json"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"
)

// NewRecorder is an EventRecorder like the manager's, whose events also
// carry their time to the microsecond in eventTime: firstTimestamp and
// lastTimestamp are whole seconds, and a sandbox's life is told in
// milliseconds. A repeat that the recorder folds into its event moves
// eventTime with lastTimestamp. The returned function stops it.
func NewRecorder(kube kubernetes.Interface, scheme *runtime.Scheme) (record.EventRecorder, func()) {
	b := record.NewBroadcaster()
	b.StartRecordingToSink(microSink{&typedcorev1.EventSinkImpl{Interface: kube.CoreV1().Events("")}})
	return b.NewRecorder(scheme, corev1.EventSource{Component: component}), b.Shutdown
}

// microSink sets eventTime, and with it the fields the API then requires
// of an event: who reports it and its action.
type microSink struct{ record.EventSink }

func stamp(e *corev1.Event) {
	e.EventTime = metav1.NewMicroTime(e.LastTimestamp.Time)
	if e.ReportingController == "" {
		e.ReportingController = component
	}
	if e.ReportingInstance == "" {
		e.ReportingInstance = instance()
	}
	if e.Action == "" {
		e.Action = e.Reason
	}
}

func (s microSink) Create(e *corev1.Event) (*corev1.Event, error) {
	stamp(e)
	return s.EventSink.Create(e)
}

func (s microSink) Update(e *corev1.Event) (*corev1.Event, error) {
	stamp(e)
	return s.EventSink.Update(e)
}

// Patch is a repeat: its count, lastTimestamp and message, and here its
// eventTime.
func (s microSink) Patch(e *corev1.Event, data []byte) (*corev1.Event, error) {
	var p map[string]any
	if err := json.Unmarshal(data, &p); err == nil && !e.LastTimestamp.IsZero() {
		p["eventTime"] = metav1.NewMicroTime(e.LastTimestamp.Time)
		if d, err := json.Marshal(p); err == nil {
			data = d
		}
	}
	return s.EventSink.Patch(e, data)
}
