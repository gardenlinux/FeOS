// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// startupbench times a FeOS sandbox's start: from the Sandbox object's
// create until the first command's process runs in the microVM. It runs in
// a pod on the sandboxes' node, so that its clock is the node's, and writes
// one JSON line per run with every instant it saw (unix ns), for joining
// with the controller's and feosd's logs. hack/startupbench/run.sh runs it
// on a cluster and analyzes what it writes.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

var gvr = schema.GroupVersionResource{Group: "sandbox.feos.neonephos.org", Version: "v1alpha1", Resource: "sandboxes"}

// probe is the first command: bash takes the time before anything else,
// then the guest kernel's uptime and the start of the container's PID 1.
const probe = `t=$EPOCHREALTIME; read up _ < /proc/uptime; read -a s < /proc/1/stat; read c < /proc/1/comm; echo "$t $up ${s[21]} $c"`

type run struct {
	Name     string           `json:"name"`
	Mode     string           `json:"mode"`
	Warmup   bool             `json:"warmup,omitempty"`
	PodID    string           `json:"podID,omitempty"`
	Node     string           `json:"node,omitempty"`
	T        map[string]int64 `json:"t"`
	Exec     []execResult     `json:"exec"`
	Phases   []string         `json:"phases"` // phase/reason as the watch saw them
	Err      string           `json:"err,omitempty"`
	ReadyMsg string           `json:"readyMsg,omitempty"`
}

type execResult struct {
	Sent      int64  `json:"sent"`
	GotConn   int64  `json:"gotConn"`
	Reused    bool   `json:"reused"`
	WroteReq  int64  `json:"wroteReq"`
	FirstByte int64  `json:"firstByte"`
	Done      int64  `json:"done"`
	Status    int    `json:"status"`
	ExitCode  int    `json:"exitCode"`
	Output    string `json:"output"`
	// From the output: the guest's realtime when bash ran the command (ns),
	// its kernel's uptime then (s), the container PID 1's start (ticks
	// after the kernel's boot) and its name.
	GuestNs     int64   `json:"guestNs,omitempty"`
	GuestUptime float64 `json:"guestUptime,omitempty"`
	Pid1Ticks   int64   `json:"pid1Ticks,omitempty"`
	Pid1Comm    string  `json:"pid1Comm,omitempty"`
	Err         string  `json:"err,omitempty"`
}

func now() int64 { return time.Now().UnixNano() }

type bench struct {
	dyn     dynamic.NamespaceableResourceInterface
	ns      string
	image   string
	command []string
	door    string
	token   string
	http    *http.Client
}

func main() {
	var (
		n       = flag.Int("n", 30, "measured runs")
		warmup  = flag.Int("warmup", 1, "runs before, not counted")
		ns      = flag.String("ns", "startup-bench", "namespace")
		image   = flag.String("image", "docker.io/library/python:3.13-slim", "the sandboxes' image")
		prefix  = flag.String("prefix", "sb", "name prefix")
		mode    = flag.String("mode", "ready", "ready: exec once the watch sees Ready; eager: exec right after the create")
		door    = flag.String("door", "https://feos-sandbox-api.feos-system.svc", "the sandbox API (the door)")
		tokenF  = flag.String("token", "/var/run/secrets/door/token", "the door's token, audience sandbox.feos.neonephos.org")
		caF     = flag.String("ca", "/etc/door-ca/ca.crt", "the door's CA, of ConfigMap feos-sandboxes-ca")
		gap     = flag.Duration("gap", 2*time.Second, "pause between runs")
		cmdFlag = flag.String("command", "sleep infinity", "the sandbox's command, space separated")
	)
	flag.Parse()

	cfg, err := rest.InClusterConfig()
	must(err)
	cfg.QPS, cfg.Burst = 100, 200
	dyn, err := dynamic.NewForConfig(cfg)
	must(err)
	tok, err := os.ReadFile(*tokenF)
	must(err)
	ca, err := os.ReadFile(*caF)
	must(err)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	b := &bench{
		dyn: dyn.Resource(gvr), ns: *ns, image: *image, command: strings.Fields(*cmdFlag),
		door: *door, token: strings.TrimSpace(string(tok)),
		http: &http.Client{Timeout: 5 * time.Minute, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool}, MaxIdleConnsPerHost: 4, IdleConnTimeout: 5 * time.Minute,
		}},
	}
	enc := json.NewEncoder(os.Stdout)
	stamp := time.Now().UTC().Format("150405")
	for i := 0; i < *warmup+*n; i++ {
		name := fmt.Sprintf("%s-%s-%03d", *prefix, stamp, i)
		r := b.one(name, *mode)
		r.Warmup = i < *warmup
		_ = enc.Encode(r)
		fmt.Fprintf(os.Stderr, "%s %s ready=%dms exec1=%dms err=%q\n", name, r.Mode,
			ms(r.T["seen_ready"]-r.T["create_sent"]), ms(first(r.Exec).Done-first(r.Exec).Sent), r.Err)
		time.Sleep(*gap)
	}
}

func first(e []execResult) execResult {
	if len(e) == 0 {
		return execResult{}
	}
	return e[0]
}

func ms(ns int64) int64 { return ns / 1e6 }

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func (b *bench) one(name, mode string) (r run) {
	r = run{Name: name, Mode: mode, T: map[string]int64{}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	w, err := b.dyn.Namespace(b.ns).Watch(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + name})
	if err != nil {
		r.Err = "watch: " + err.Error()
		return r
	}
	defer w.Stop()

	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "sandbox.feos.neonephos.org/v1alpha1", "kind": "Sandbox",
		"metadata": map[string]any{"name": name, "namespace": b.ns},
		"spec": map[string]any{
			"image":   b.image,
			"command": toAny(b.command),
			"idle":    map[string]any{"pauseAfter": "1h", "hibernateAfter": "2h"},
		},
	}}
	r.T["create_sent"] = now()
	if _, err := b.dyn.Namespace(b.ns).Create(ctx, obj, metav1.CreateOptions{}); err != nil {
		r.Err = "create: " + err.Error()
		return r
	}
	r.T["create_returned"] = now()

	eager := make(chan execResult, 1)
	if mode == "eager" {
		go func() { eager <- b.exec(ctx, name, probe) }()
	}

	lastPhase := ""
	for r.T["seen_ready"] == 0 {
		ev, ok := <-w.ResultChan()
		t := now()
		if !ok {
			r.Err = "watch closed"
			return r
		}
		if ev.Type == watch.Error {
			r.Err = fmt.Sprintf("watch error: %v", ev.Object)
			return r
		}
		u, ok := ev.Object.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		setOnce(r.T, "seen_"+strings.ToLower(string(ev.Type)), t)
		if len(u.GetFinalizers()) > 0 {
			setOnce(r.T, "seen_finalizer", t)
		}
		st, _, _ := unstructured.NestedMap(u.Object, "status")
		if v, _ := st["podID"].(string); v != "" {
			setOnce(r.T, "seen_resolved", t)
			r.PodID = v
		}
		if v, _ := st["node"].(string); v != "" {
			setOnce(r.T, "seen_placed", t)
			r.Node = v
		}
		ph, _ := st["phase"].(string)
		reason, msg, ready := readyOf(st)
		if p := ph + "/" + reason; p != lastPhase {
			r.Phases = append(r.Phases, fmt.Sprintf("%s %s", p, time.Duration(t-r.T["create_sent"]).Round(time.Millisecond)))
			lastPhase = p
		}
		if ph == "Failed" || ph == "Lost" {
			r.Err = "sandbox " + ph + ": " + msg
			b.delete(name)
			return r
		}
		if ready && ph == "Running" {
			r.T["seen_ready"] = t
			r.ReadyMsg = msg
		}
	}

	if mode == "eager" {
		r.Exec = append(r.Exec, <-eager)
	} else {
		r.Exec = append(r.Exec, b.exec(ctx, name, probe))
	}
	r.Exec = append(r.Exec, b.exec(ctx, name, probe))
	r.Exec = append(r.Exec, b.exec(ctx, name, probe))

	r.T["delete_sent"] = now()
	b.delete(name)
	for ev := range w.ResultChan() {
		if ev.Type == watch.Deleted {
			r.T["seen_deleted"] = now()
			break
		}
	}
	return r
}

func (b *bench) delete(name string) {
	_ = b.dyn.Namespace(b.ns).Delete(context.Background(), name, metav1.DeleteOptions{})
}

func readyOf(st map[string]any) (reason, msg string, ready bool) {
	cs, _ := st["conditions"].([]any)
	for _, c := range cs {
		m, _ := c.(map[string]any)
		if m["type"] == "Ready" {
			reason, _ = m["reason"].(string)
			msg, _ = m["message"].(string)
			return reason, msg, m["status"] == "True"
		}
	}
	return "", "", false
}

func setOnce(m map[string]int64, k string, v int64) {
	if _, ok := m[k]; !ok {
		m[k] = v
	}
}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func (b *bench) exec(ctx context.Context, name, command string) (e execResult) {
	body, _ := json.Marshal(map[string]string{"command": command})
	url := fmt.Sprintf("%s/v1/namespaces/%s/sandboxes/%s/exec", b.door, b.ns, name)
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+b.token)
	req.Header.Set("Content-Type", "application/json")
	trace := &httptrace.ClientTrace{
		GotConn:              func(i httptrace.GotConnInfo) { e.GotConn, e.Reused = now(), i.Reused },
		WroteRequest:         func(httptrace.WroteRequestInfo) { e.WroteReq = now() },
		GotFirstResponseByte: func() { e.FirstByte = now() },
	}
	req = req.WithContext(httptrace.WithClientTrace(ctx, trace))
	e.Sent = now()
	resp, err := b.http.Do(req)
	if err != nil {
		e.Err = err.Error()
		e.Done = now()
		return e
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	e.Done = now()
	e.Status = resp.StatusCode
	var a struct {
		ExitCode int    `json:"exitCode"`
		Output   string `json:"output"`
		Error    string `json:"error"`
	}
	_ = json.Unmarshal(data, &a)
	e.ExitCode, e.Output, e.Err = a.ExitCode, a.Output, a.Error
	f := strings.Fields(a.Output)
	if len(f) >= 3 {
		if sec, frac, ok := strings.Cut(f[0], "."); ok {
			s, _ := strconv.ParseInt(sec, 10, 64)
			us, _ := strconv.ParseInt((frac + "000000")[:6], 10, 64)
			e.GuestNs = s*1e9 + us*1e3
		}
		e.GuestUptime, _ = strconv.ParseFloat(f[1], 64)
		e.Pid1Ticks, _ = strconv.ParseInt(f[2], 10, 64)
		if len(f) >= 4 {
			e.Pid1Comm = f[3]
		}
	}
	return e
}
