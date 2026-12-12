// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// Command loadgen loads the sandboxes' controller of a cluster with FeOS
// and records what it sees: the load test's generator (ADR 0070's
// controller under load, docs/misc/2026-12-11-load-test-plan.md). It is
// an open loop: it creates Sandbox objects at a fixed rate whatever comes
// back, deletes them by a rule, and watches them with client-go.
//
// A run has up to two parts:
//
//   - a population: -pop sandboxes created at -pop-rate and held until
//     each is in -pop-phase (Running or Paused, by their own idle times);
//   - the load: creates at each of -rates for -step, back to back; with
//     -pop-delete the population is deleted all at once as the load
//     starts, and with -until-pop-gone the last step goes on until the
//     last of it is gone. -delete deletes each sandbox of the load when
//     the watch sees it Ready (ready) or Paused (paused).
//
// The sandboxes' command and size are -command, -cpu and -memory. With
// -door every sandbox runs a probe twice through the sandbox API once the
// watch sees it Ready (the first is create until the first process, as
// startupbench's), and -delete-after deletes a sandbox of the load that
// long after Ready instead of at once.
//
// Then it waits up to -settle for the load to end (every create Ready, or
// gone when deleted) and writes into -out: sandboxes.csv, one row per
// sandbox with the instants it sent and saw (unix ns); metrics.jsonl, one
// row per second from the controller's metrics (-metrics), the CPU of
// the processes -pid names, the machine's load, and the generator's own
// counts; meta.json, the run's settings and instants.
// hack/loadgen/run.sh runs it on the bench, and analyze.py reads what it
// writes.
//
//	loadgen -out DIR -image IMAGE [-rates 5,10] [-step 60s] [-delete none|ready|paused] ...
//	loadgen clean [-ns loadtest]    every sandbox of the namespace gone, finalizers and all, and its events
//	loadgen node [-interval 1s]     a FeOS node's host, one JSON line a second on stdout (node.go)
package main

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
)

var gvr = schema.GroupVersionResource{Group: "sandbox.feos.neonephos.org", Version: "v1alpha1", Resource: "sandboxes"}

func main() {
	var err error
	if len(os.Args) > 1 && os.Args[1] == "clean" {
		err = clean(os.Args[2:])
	} else if len(os.Args) > 1 && os.Args[1] == "node" {
		err = nodeStats(os.Args[2:])
	} else {
		err = run(os.Args[1:])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "loadgen:", err)
		os.Exit(1)
	}
}

type options struct {
	kubeconfig, ns, image, prefix, out, metrics, series string
	pids                                                []string

	command     []string
	cpu         int
	memory      string
	deleteAfter time.Duration
	door        string
	token, ca   string

	pop                    int
	popRate                float64
	popPhase               string
	popPause, popHibernate string
	popDelete              bool
	popTimeout             time.Duration
	popStopBacklog         int

	rates            []float64
	step             time.Duration
	untilPopGone     bool
	maxLoad          time.Duration
	deleteRule       string
	pause, hibernate string
	settle           time.Duration
	quiet            time.Duration
}

type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

func parse(args []string) (options, error) {
	var o options
	var rates, command string
	var pids list
	fs := flag.NewFlagSet("loadgen", flag.ContinueOnError)
	fs.StringVar(&o.kubeconfig, "kubeconfig", os.Getenv("KUBECONFIG"), "the kubeconfig; empty: in the cluster")
	fs.StringVar(&o.ns, "ns", "loadtest", "the sandboxes' namespace")
	fs.StringVar(&o.image, "image", "", "the sandboxes' image (required)")
	fs.StringVar(&o.prefix, "prefix", "lg", "the sandboxes' name prefix")
	fs.StringVar(&o.out, "out", "", "the directory of the rows (required)")
	fs.StringVar(&o.series, "series", "", "the series' name, for meta.json")
	fs.StringVar(&o.metrics, "metrics", "http://127.0.0.1:8080/metrics", "the controller's metrics; empty: none")
	fs.Var(&pids, "pid", "name=PID of a process whose CPU and memory are sampled every second, repeatable")
	fs.IntVar(&o.pop, "pop", 0, "the population: sandboxes made before the load")
	fs.Float64Var(&o.popRate, "pop-rate", 10, "the population's creates a second")
	fs.StringVar(&o.popPhase, "pop-phase", "Running", "the phase every sandbox of the population is held in before the load: Running or Paused")
	fs.StringVar(&o.popPause, "pop-pause-after", "24h", "the population's pauseAfter")
	fs.StringVar(&o.popHibernate, "pop-hibernate-after", "48h", "the population's hibernateAfter")
	fs.BoolVar(&o.popDelete, "pop-delete", false, "delete the whole population at once as the load starts")
	fs.DurationVar(&o.quiet, "quiet", 0, "how long to wait between the population held and the load: the controller's cost of the population alone")
	fs.DurationVar(&o.popTimeout, "pop-timeout", 20*time.Minute, "how long the population may take to reach its phase")
	fs.IntVar(&o.popStopBacklog, "pop-stop-backlog", 0, "stop the population's creates once this many of them are sent and not yet Ready (the node gives out); 0: never")
	fs.StringVar(&rates, "rates", "", "the load's creates a second, one step each, comma separated; empty: no creates")
	fs.DurationVar(&o.step, "step", time.Minute, "how long each rate is sent")
	fs.BoolVar(&o.untilPopGone, "until-pop-gone", false, "the last step goes on until the population is gone (with -pop-delete)")
	fs.DurationVar(&o.maxLoad, "max-load", 30*time.Minute, "the load's longest time, -until-pop-gone or not")
	fs.StringVar(&o.deleteRule, "delete", "none", "when a sandbox of the load is deleted: none, ready (the watch saw it Ready) or paused (it saw it Paused)")
	fs.StringVar(&o.pause, "pause-after", "24h", "the load's sandboxes' pauseAfter")
	fs.StringVar(&o.hibernate, "hibernate-after", "48h", "the load's sandboxes' hibernateAfter")
	fs.DurationVar(&o.settle, "settle", 10*time.Minute, "how long to wait after the load for it to end: creates Ready, deletes gone; 0: not at all")
	fs.StringVar(&command, "command", "", "the sandboxes' command: space separated, or a JSON array; empty: the image's")
	fs.IntVar(&o.cpu, "cpu", 0, "the sandboxes' vCPUs; 0: the default")
	fs.StringVar(&o.memory, "memory", "", "the sandboxes' memory, a quantity; empty: the default")
	fs.DurationVar(&o.deleteAfter, "delete-after", 0, "with -delete ready: how long after Ready (and after its probes) a sandbox of the load is deleted")
	fs.StringVar(&o.door, "door", "", "the sandbox API (the door), e.g. https://feos-sandbox-api.feos-system.svc: every sandbox, of the population and of the load, runs the probe there twice once the watch sees it Ready; empty: no probes")
	fs.StringVar(&o.token, "token", "/var/run/secrets/door/token", "with -door: the door's token, audience sandbox.feos.neonephos.org")
	fs.StringVar(&o.ca, "ca", "/etc/door-ca/ca.crt", "with -door: the door's CA, of ConfigMap feos-sandboxes-ca")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	o.pids = pids
	if o.image == "" || o.out == "" {
		return o, errors.New("-image and -out are required")
	}
	if command = strings.TrimSpace(command); strings.HasPrefix(command, "[") {
		if err := json.Unmarshal([]byte(command), &o.command); err != nil {
			return o, fmt.Errorf("-command: %w", err)
		}
	} else {
		o.command = strings.Fields(command)
	}
	for _, r := range strings.Split(rates, ",") {
		if r = strings.TrimSpace(r); r == "" {
			continue
		}
		v, err := strconv.ParseFloat(r, 64)
		if err != nil || v <= 0 {
			return o, fmt.Errorf("-rates: %q", r)
		}
		o.rates = append(o.rates, v)
	}
	switch o.deleteRule {
	case "none", "ready", "paused":
	default:
		return o, fmt.Errorf("-delete: %q, want none, ready or paused", o.deleteRule)
	}
	if o.popPhase != "Running" && o.popPhase != "Paused" {
		return o, fmt.Errorf("-pop-phase: %q, want Running or Paused", o.popPhase)
	}
	return o, nil
}

func config(kubeconfig string) (*rest.Config, error) {
	var cfg *rest.Config
	var err error
	if kubeconfig == "" {
		cfg, err = rest.InClusterConfig()
	} else {
		cfg, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	if err != nil {
		return nil, err
	}
	// The generator's client must not be what limits the load.
	cfg.QPS, cfg.Burst = 1000, 2000
	return cfg, nil
}

func now() int64 { return time.Now().UnixNano() }

// row is one sandbox: the instants the generator sent and saw, unix ns.
type row struct {
	Name, Kind string
	Step       int
	Rate       float64
	CreateSent int64
	CreateDone int64
	CreateErr  string
	Ready      int64 // phase Running and condition Ready
	Paused     int64
	DeleteSent int64
	DeleteDone int64
	DeleteErr  string
	Gone       int64
	Node       string
	PodID      string
	// The probes at Ready, through the door: sent, the guest's clock when
	// the command ran, the answer read; the first's error, if any.
	Exec1Sent, Exec1Guest, Exec1Done int64
	Exec2Sent, Exec2Guest, Exec2Done int64
	ExecErr                          string
}

type tracker struct {
	mu    sync.Mutex
	rows  map[string]*row
	order []string
	cond  *sync.Cond
}

func newTracker() *tracker {
	t := &tracker{rows: map[string]*row{}}
	t.cond = sync.NewCond(&t.mu)
	return t
}

func (t *tracker) add(r *row) {
	t.mu.Lock()
	t.rows[r.Name] = r
	t.order = append(t.order, r.Name)
	t.mu.Unlock()
}

// update changes a row under the lock and wakes whoever waits on it.
func (t *tracker) update(name string, f func(r *row)) {
	t.mu.Lock()
	if r := t.rows[name]; r != nil {
		f(r)
		t.cond.Broadcast()
	}
	t.mu.Unlock()
}

// counts are the generator's counts at an instant.
type counts struct {
	Sent       int `json:"sent"`
	Ready      int `json:"ready"`
	Paused     int `json:"paused"`
	DeleteSent int `json:"deleteSent"`
	Gone       int `json:"gone"`
	PopGone    int `json:"popGone"`
	PopBacklog int `json:"popBacklog"`
}

func (t *tracker) counts() counts {
	t.mu.Lock()
	defer t.mu.Unlock()
	var c counts
	for _, r := range t.rows {
		if r.Kind == "pop" && r.CreateSent > 0 && r.Ready == 0 && r.CreateErr == "" {
			c.PopBacklog++
		}
		if r.Kind == "load" {
			if r.CreateSent > 0 {
				c.Sent++
			}
			if r.Ready > 0 {
				c.Ready++
			}
			if r.Paused > 0 {
				c.Paused++
			}
		}
		if r.DeleteSent > 0 {
			c.DeleteSent++
		}
		if r.Gone > 0 {
			c.Gone++
			if r.Kind == "pop" {
				c.PopGone++
			}
		}
	}
	return c
}

// waitFor waits until done holds for the rows, or the deadline.
func (t *tracker) waitFor(deadline time.Time, done func(rows map[string]*row) bool) bool {
	// The condition has no deadline of its own: a ticker wakes it.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		tk := time.NewTicker(time.Second)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tk.C:
				t.mu.Lock()
				t.cond.Broadcast()
				t.mu.Unlock()
			}
		}
	}()
	t.mu.Lock()
	defer t.mu.Unlock()
	for !done(t.rows) {
		if time.Now().After(deadline) {
			return false
		}
		t.cond.Wait()
	}
	return true
}

type gen struct {
	o     options
	sbx   dynamic.ResourceInterface
	door  *door
	tr    *tracker
	start time.Time
	seq   map[string]int
	smu   sync.Mutex
	wg    sync.WaitGroup
}

func (g *gen) name(kind string) string {
	g.smu.Lock()
	defer g.smu.Unlock()
	g.seq[kind]++
	return fmt.Sprintf("%s-%s%05d", g.o.prefix, kind[:1], g.seq[kind])
}

func (g *gen) create(kind string, step int, rate float64, pause, hibernate string) {
	r := &row{Name: g.name(kind), Kind: kind, Step: step, Rate: rate}
	g.tr.add(r)
	spec := map[string]any{
		"image": g.o.image,
		"idle":  map[string]any{"pauseAfter": pause, "hibernateAfter": hibernate},
	}
	if len(g.o.command) > 0 {
		cmd := make([]any, len(g.o.command))
		for i, c := range g.o.command {
			cmd[i] = c
		}
		spec["command"] = cmd
	}
	res := map[string]any{}
	if g.o.cpu > 0 {
		res["cpu"] = int64(g.o.cpu)
	}
	if g.o.memory != "" {
		res["memory"] = g.o.memory
	}
	if len(res) > 0 {
		spec["resources"] = res
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "sandbox.feos.neonephos.org/v1alpha1", "kind": "Sandbox",
		"metadata": map[string]any{"name": r.Name, "namespace": g.o.ns},
		"spec":     spec,
	}}
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		sent := now()
		g.tr.update(r.Name, func(r *row) { r.CreateSent = sent })
		_, err := g.sbx.Create(context.Background(), obj, metav1.CreateOptions{})
		done := now()
		g.tr.update(r.Name, func(r *row) {
			r.CreateDone = done
			if err != nil {
				r.CreateErr = err.Error()
			}
		})
	}()
}

func (g *gen) delete(name string) {
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		sent := now()
		g.tr.update(name, func(r *row) { r.DeleteSent = sent })
		err := g.sbx.Delete(context.Background(), name, metav1.DeleteOptions{})
		done := now()
		g.tr.update(name, func(r *row) {
			r.DeleteDone = done
			if err != nil && !apierrors.IsNotFound(err) {
				r.DeleteErr = err.Error()
			}
		})
	}()
}

// openLoop sends creates at rate from from on, the i-th at from + i/rate,
// whatever came of the ones before, while more(i, at) holds.
func (g *gen) openLoop(kind string, step int, rate float64, from time.Time, more func(i int, at time.Time) bool, pause, hibernate string) int {
	interval := time.Duration(float64(time.Second) / rate)
	i := 0
	for ; ; i++ {
		at := from.Add(time.Duration(i) * interval)
		if !more(i, at) {
			return i
		}
		time.Sleep(time.Until(at))
		g.create(kind, step, rate, pause, hibernate)
	}
}

// observe is the watch's handler: it notes what it sees of a sandbox of
// this run and deletes it by the rule.
func (g *gen) observe(obj any, gone bool) {
	t := now()
	if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = d.Obj
	}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return
	}
	name := u.GetName()
	if gone {
		g.tr.update(name, func(r *row) { setOnce(&r.Gone, t) })
		return
	}
	phase, _, _ := unstructured.NestedString(u.Object, "status", "phase")
	node, _, _ := unstructured.NestedString(u.Object, "status", "node")
	podID, _, _ := unstructured.NestedString(u.Object, "status", "podID")
	ready := phase == "Running" && readyOf(u)
	var del, probe bool
	g.tr.update(name, func(r *row) {
		if node != "" {
			r.Node = node
		}
		if podID != "" {
			r.PodID = podID
		}
		if ready && r.Ready == 0 {
			r.Ready = t
			del = r.Kind == "load" && g.o.deleteRule == "ready"
			probe = g.door != nil || (del && g.o.deleteAfter > 0)
		}
		if phase == "Paused" && r.Paused == 0 {
			r.Paused = t
			del = r.Kind == "load" && g.o.deleteRule == "paused"
		}
	})
	if probe {
		// The probes, then the delete once -delete-after has passed since
		// Ready: in a goroutine of its own, the watch's handler goes on.
		g.wg.Add(1)
		go func() {
			defer g.wg.Done()
			g.probe(name)
			if del {
				time.Sleep(time.Until(time.Unix(0, t).Add(g.o.deleteAfter)))
				g.delete(name)
			}
		}()
		return
	}
	if del {
		g.delete(name)
	}
}

// probe runs the probe in the sandbox twice through the door and notes
// both: the first is create until the first process, the second an
// exec's round trip on a sandbox that runs.
func (g *gen) probe(name string) {
	if g.door == nil {
		return
	}
	for i := 0; i < 2; i++ {
		e := g.door.exec(g.o.ns, name)
		g.tr.update(name, func(r *row) {
			if i == 0 {
				r.Exec1Sent, r.Exec1Guest, r.Exec1Done = e.sent, e.guest, e.done
				r.ExecErr = e.err
			} else {
				r.Exec2Sent, r.Exec2Guest, r.Exec2Done = e.sent, e.guest, e.done
				if r.ExecErr == "" && e.err != "" {
					r.ExecErr = "second: " + e.err
				}
			}
		})
		if e.err != "" {
			return
		}
	}
}

func setOnce(p *int64, v int64) {
	if *p == 0 {
		*p = v
	}
}

func readyOf(u *unstructured.Unstructured) bool {
	cs, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range cs {
		m, _ := c.(map[string]any)
		if m["type"] == "Ready" {
			return m["status"] == "True"
		}
	}
	return false
}

type meta struct {
	Series    string            `json:"series"`
	Args      []string          `json:"args"`
	Image     string            `json:"image"`
	Rates     []float64         `json:"rates"`
	Step      float64           `json:"stepSeconds"`
	Delete    string            `json:"delete"`
	Pop       int               `json:"pop"`
	PopRate   float64           `json:"popRate"`
	PopPhase  string            `json:"popPhase"`
	PopDelete bool              `json:"popDelete"`
	T         map[string]int64  `json:"t"`
	Steps     []stepMeta        `json:"steps"`
	Notes     []string          `json:"notes,omitempty"`
	Host      map[string]string `json:"host"`
}

type stepMeta struct {
	Rate  float64 `json:"rate"`
	Start int64   `json:"start"`
	End   int64   `json:"end"`
	Sent  int     `json:"sent"`
}

func run(args []string) error {
	o, err := parse(args)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(o.out, 0o755); err != nil {
		return err
	}
	cfg, err := config(o.kubeconfig)
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	g := &gen{o: o, sbx: dyn.Resource(gvr).Namespace(o.ns), tr: newTracker(), start: time.Now(), seq: map[string]int{}}
	if o.door != "" {
		if g.door, err = newDoor(o.door, o.token, o.ca); err != nil {
			return err
		}
	}
	m := &meta{Series: o.series, Args: args, Image: o.image, Rates: o.rates, Step: o.step.Seconds(), Delete: o.deleteRule,
		Pop: o.pop, PopRate: o.popRate, PopPhase: o.popPhase, PopDelete: o.popDelete, T: map[string]int64{"start": now()}, Host: host()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The watch first: it sees every sandbox from its create on.
	lw := &cache.ListWatch{
		ListFunc: func(lo metav1.ListOptions) (runtime.Object, error) { return g.sbx.List(ctx, lo) },
		WatchFunc: func(lo metav1.ListOptions) (watch.Interface, error) {
			return g.sbx.Watch(ctx, lo)
		},
	}
	_, informer := cache.NewInformerWithOptions(cache.InformerOptions{
		ListerWatcher: lw, ObjectType: &unstructured.Unstructured{},
		Handler: cache.ResourceEventHandlerFuncs{
			AddFunc:    func(obj any) { g.observe(obj, false) },
			UpdateFunc: func(_, obj any) { g.observe(obj, false) },
			DeleteFunc: func(obj any) { g.observe(obj, true) },
		},
	})
	go informer.Run(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), informer.HasSynced) {
		return errors.New("the watch did not sync")
	}

	mf, err := os.Create(filepath.Join(o.out, "metrics.jsonl"))
	if err != nil {
		return err
	}
	defer mf.Close()
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		sample(ctx, o, g.tr, mf)
	}()
	go progress(ctx, g)

	// The population.
	if o.pop > 0 {
		m.T["pop_start"] = now()
		g.openLoop("pop", 0, o.popRate, time.Now(), func(i int, _ time.Time) bool {
			if o.popStopBacklog > 0 && g.tr.counts().PopBacklog >= o.popStopBacklog {
				m.Notes = append(m.Notes, fmt.Sprintf("the population stopped at %d creates: %d sent and not Ready", i, o.popStopBacklog))
				return false
			}
			return i < o.pop
		}, o.popPause, o.popHibernate)
		m.T["pop_sent"] = now()
		ok := g.tr.waitFor(time.Now().Add(o.popTimeout), func(rows map[string]*row) bool {
			for _, r := range rows {
				if r.Kind != "pop" || r.CreateErr != "" {
					continue
				}
				if (o.popPhase == "Running" && r.Ready == 0) || (o.popPhase == "Paused" && r.Paused == 0) {
					return false
				}
			}
			return true
		})
		m.T["pop_held"] = now()
		if !ok {
			m.Notes = append(m.Notes, fmt.Sprintf("the population did not reach %s in %v", o.popPhase, o.popTimeout))
		}
		fmt.Fprintf(os.Stderr, "population: %d %s after %v\n", o.pop, o.popPhase, time.Duration(m.T["pop_held"]-m.T["pop_start"]).Round(time.Millisecond))
		if o.quiet > 0 {
			m.T["quiet_start"] = now()
			time.Sleep(o.quiet)
			m.T["quiet_end"] = now()
		}
	}

	// The load.
	loadStart := time.Now()
	m.T["load_start"] = loadStart.UnixNano()
	popGone := func() bool {
		g.tr.mu.Lock()
		defer g.tr.mu.Unlock()
		for _, r := range g.tr.rows {
			if r.Kind == "pop" && r.Gone == 0 && r.CreateErr == "" {
				return false
			}
		}
		return true
	}
	var popGoneAt int64 // under g.tr.mu
	if o.popDelete {
		m.T["pop_delete"] = now()
		var names []string
		g.tr.mu.Lock()
		for _, n := range g.tr.order {
			if g.tr.rows[n].Kind == "pop" {
				names = append(names, n)
			}
		}
		g.tr.mu.Unlock()
		for _, n := range names {
			g.delete(n)
		}
		go func() {
			if g.tr.waitFor(loadStart.Add(o.maxLoad+o.settle), func(rows map[string]*row) bool {
				for _, r := range rows {
					if r.Kind == "pop" && r.Gone == 0 && r.CreateErr == "" {
						return false
					}
				}
				return true
			}) {
				g.tr.mu.Lock()
				popGoneAt = now()
				g.tr.mu.Unlock()
				fmt.Fprintf(os.Stderr, "population gone after %v\n", time.Since(loadStart).Round(time.Millisecond))
			}
		}()
	}
	for k, rate := range o.rates {
		from := time.Now()
		end := from.Add(o.step)
		last := k == len(o.rates)-1
		sent := g.openLoop("load", k, rate, from, func(_ int, at time.Time) bool {
			if at.After(loadStart.Add(o.maxLoad)) {
				return false
			}
			if at.Before(end) {
				return true
			}
			return last && o.untilPopGone && !popGone()
		}, o.pause, o.hibernate)
		m.Steps = append(m.Steps, stepMeta{Rate: rate, Start: from.UnixNano(), End: now(), Sent: sent})
		fmt.Fprintf(os.Stderr, "step %d: %d creates at %g/s in %v\n", k, sent, rate, time.Since(from).Round(time.Millisecond))
	}
	m.T["load_end"] = now()

	// The end of the load.
	if o.settle > 0 {
		ok := g.tr.waitFor(time.Now().Add(o.settle), func(rows map[string]*row) bool {
			for _, r := range rows {
				if r.CreateErr != "" {
					continue
				}
				switch {
				case r.Kind == "pop" && o.popDelete && r.Gone == 0:
					return false
				case r.Kind == "load" && o.deleteRule == "none" && r.Ready == 0:
					return false
				case r.Kind == "load" && o.deleteRule != "none" && r.Gone == 0:
					return false
				}
			}
			return true
		})
		if !ok {
			m.Notes = append(m.Notes, fmt.Sprintf("the load did not end within the settle time of %v", o.settle))
		}
	}
	m.T["end"] = now()
	// Probes and deletes still under way end, or are cut off after a minute.
	inFlight := make(chan struct{})
	go func() { g.wg.Wait(); close(inFlight) }()
	select {
	case <-inFlight:
	case <-time.After(time.Minute):
		m.Notes = append(m.Notes, "probes or deletes still under way a minute after the end")
	}
	time.Sleep(1500 * time.Millisecond) // a last sample
	cancel()
	<-sampled
	g.tr.mu.Lock()
	if popGoneAt > 0 {
		m.T["pop_gone"] = popGoneAt
	}
	g.tr.mu.Unlock()
	if err := writeRows(filepath.Join(o.out, "sandboxes.csv"), g.tr); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	return os.WriteFile(filepath.Join(o.out, "meta.json"), append(b, '\n'), 0o644)
}

func writeRows(path string, t *tracker) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	_ = w.Write([]string{"name", "kind", "step", "rate", "create_sent", "create_done", "create_err", "ready", "paused",
		"delete_sent", "delete_done", "delete_err", "gone", "node", "pod",
		"exec1_sent", "exec1_guest", "exec1_done", "exec2_sent", "exec2_guest", "exec2_done", "exec_err"})
	t.mu.Lock()
	defer t.mu.Unlock()
	ns := func(v int64) string {
		if v == 0 {
			return ""
		}
		return strconv.FormatInt(v, 10)
	}
	for _, n := range t.order {
		r := t.rows[n]
		_ = w.Write([]string{r.Name, r.Kind, strconv.Itoa(r.Step), strconv.FormatFloat(r.Rate, 'g', -1, 64),
			ns(r.CreateSent), ns(r.CreateDone), r.CreateErr, ns(r.Ready), ns(r.Paused),
			ns(r.DeleteSent), ns(r.DeleteDone), r.DeleteErr, ns(r.Gone), r.Node, r.PodID,
			ns(r.Exec1Sent), ns(r.Exec1Guest), ns(r.Exec1Done), ns(r.Exec2Sent), ns(r.Exec2Guest), ns(r.Exec2Done), r.ExecErr})
	}
	w.Flush()
	return w.Error()
}

func progress(ctx context.Context, g *gen) {
	tk := time.NewTicker(5 * time.Second)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			c := g.tr.counts()
			fmt.Fprintf(os.Stderr, "%6.0fs sent %d ready %d paused %d deletes %d gone %d\n", time.Since(g.start).Seconds(),
				c.Sent, c.Ready, c.Paused, c.DeleteSent, c.Gone)
		}
	}
}

// sampleRow is one second of the controller's metrics (controller
// "sandbox"), the processes' CPU, the machine's and the generator's counts.
type sampleRow struct {
	T      int64              `json:"t"`
	Err    string             `json:"err,omitempty"`
	Metric map[string]float64 `json:"m,omitempty"`
	// QueueBuckets and ReconcileBuckets are the histograms' cumulative
	// counts by upper bound.
	QueueBuckets     map[string]float64  `json:"queueBuckets,omitempty"`
	ReconcileBuckets map[string]float64  `json:"reconcileBuckets,omitempty"`
	Procs            map[string]procStat `json:"procs,omitempty"`
	Load1            float64             `json:"load1"`
	// CPUBusy and CPUAll are the machine's jiffies, busy and all, since boot.
	CPUBusy uint64 `json:"cpuBusy"`
	CPUAll  uint64 `json:"cpuAll"`
	Counts  counts `json:"counts"`
}

type procStat struct {
	CPU float64 `json:"cpu"` // seconds, user and system
	RSS float64 `json:"rss"` // bytes
}

func sample(ctx context.Context, o options, tr *tracker, w io.Writer) {
	c := &http.Client{Timeout: 900 * time.Millisecond}
	enc := json.NewEncoder(w)
	pids := map[string]string{}
	for _, p := range o.pids {
		if k, v, ok := strings.Cut(p, "="); ok {
			pids[k] = v
		}
	}
	tk := time.NewTicker(time.Second)
	defer tk.Stop()
	for {
		s := sampleRow{T: now(), Counts: tr.counts(), Procs: map[string]procStat{}}
		if o.metrics != "" {
			if err := scrape(c, o.metrics, &s); err != nil {
				s.Err = err.Error()
			}
		}
		for name, pid := range pids {
			if p, err := readProc(pid); err == nil {
				s.Procs[name] = p
			}
		}
		s.Load1 = load1()
		s.CPUBusy, s.CPUAll = machineCPU()
		_ = enc.Encode(s)
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
	}
}

// wanted are the metrics kept, by name; those with a label controller are
// kept for the sandboxes' controller alone.
var wanted = map[string]bool{
	"workqueue_depth": true, "workqueue_adds_total": true, "workqueue_retries_total": true,
	"workqueue_queue_duration_seconds_sum": true, "workqueue_queue_duration_seconds_count": true,
	"workqueue_work_duration_seconds_sum": true, "workqueue_work_duration_seconds_count": true,
	"workqueue_unfinished_work_seconds": true, "workqueue_longest_running_processor_seconds": true,
	"controller_runtime_reconcile_time_seconds_sum": true, "controller_runtime_reconcile_time_seconds_count": true,
	"controller_runtime_reconcile_total": true, "controller_runtime_reconcile_errors_total": true,
	"controller_runtime_active_workers": true,
	"process_cpu_seconds_total":         true, "process_resident_memory_bytes": true, "go_goroutines": true,
	"rest_client_requests_total": true, "feos_sandboxes": true, "feos_sandbox_transitions_total": true,
	"feos_sandbox_placement_seconds_sum": true, "feos_sandbox_placement_seconds_count": true,
	"feos_sandbox_node_calls": true, "feos_sandbox_conflicts_total": true, "feos_sandbox_stale_passes_total": true,
}

func scrape(c *http.Client, url string, s *sampleRow) error {
	resp, err := c.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("metrics: %s", resp.Status)
	}
	s.Metric = map[string]float64{}
	s.QueueBuckets = map[string]float64{}
	s.ReconcileBuckets = map[string]float64{}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || line[0] == '#' {
			continue
		}
		name, labels, value, ok := splitSample(line)
		if !ok {
			continue
		}
		if ctrl, has := labels["controller"]; has && ctrl != "sandbox" {
			continue
		}
		switch name {
		case "workqueue_queue_duration_seconds_bucket":
			s.QueueBuckets[labels["le"]] = value
			continue
		case "controller_runtime_reconcile_time_seconds_bucket":
			s.ReconcileBuckets[labels["le"]] = value
			continue
		}
		if !wanted[name] {
			continue
		}
		key := name
		switch name {
		case "controller_runtime_reconcile_total":
			key += "/" + labels["result"]
		case "rest_client_requests_total":
			key += "/" + labels["method"] + "/" + labels["code"]
		case "feos_sandboxes", "feos_sandbox_transitions_total":
			key += "/" + labels["phase"]
		case "feos_sandbox_placement_seconds_sum", "feos_sandbox_placement_seconds_count":
			key += "/" + labels["part"]
		case "feos_sandbox_node_calls":
			key += "/" + labels["call"]
		}
		s.Metric[key] += value
	}
	return sc.Err()
}

// splitSample splits a line of Prometheus's text format: name{labels} value.
func splitSample(line string) (string, map[string]string, float64, bool) {
	labels := map[string]string{}
	name, rest := line, ""
	if i := strings.IndexByte(line, '{'); i >= 0 {
		j := strings.LastIndexByte(line, '}')
		if j < i {
			return "", nil, 0, false
		}
		name, rest = line[:i], line[j+1:]
		for _, kv := range splitLabels(line[i+1 : j]) {
			k, v, ok := strings.Cut(kv, "=")
			if ok {
				labels[k] = strings.Trim(v, `"`)
			}
		}
	} else if i := strings.IndexByte(line, ' '); i >= 0 {
		name, rest = line[:i], line[i:]
	}
	f := strings.Fields(rest)
	if len(f) == 0 {
		return "", nil, 0, false
	}
	v, err := strconv.ParseFloat(f[0], 64)
	return name, labels, v, err == nil
}

// splitLabels splits k="v",k="v" at the commas outside quotes.
func splitLabels(s string) []string {
	var out []string
	in, start := false, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			in = !in
		case ',':
			if !in {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// readProc reads a process's CPU time and resident memory from /proc.
func readProc(pid string) (procStat, error) {
	b, err := os.ReadFile("/proc/" + pid + "/stat")
	if err != nil {
		return procStat{}, err
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return procStat{}, errors.New("stat")
	}
	f := strings.Fields(s[i+1:])
	// After the name: state(0) ... utime(11) stime(12) ... rss(21), in
	// clock ticks of 100 Hz and pages of 4 KiB.
	if len(f) < 22 {
		return procStat{}, errors.New("stat")
	}
	ut, _ := strconv.ParseFloat(f[11], 64)
	st, _ := strconv.ParseFloat(f[12], 64)
	rss, _ := strconv.ParseFloat(f[21], 64)
	return procStat{CPU: (ut + st) / 100, RSS: rss * 4096}, nil
}

func load1() float64 {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return v
}

// machineCPU is the machine's CPU time since boot in jiffies: busy, and
// all of it.
func machineCPU() (busy, all uint64) {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0
	}
	line, _, _ := strings.Cut(string(b), "\n")
	f := strings.Fields(line)
	if len(f) < 8 || f[0] != "cpu" {
		return 0, 0
	}
	for i, v := range f[1:] {
		n, _ := strconv.ParseUint(v, 10, 64)
		all += n
		if i != 3 && i != 4 { // idle, iowait
			busy += n
		}
	}
	return busy, all
}

func host() map[string]string {
	h := map[string]string{}
	if n, err := os.Hostname(); err == nil {
		h["hostname"] = n
	}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		h["loadavg"] = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		h["cpus"] = strconv.Itoa(strings.Count(string(b), "processor\t:"))
	}
	return h
}

// clean removes every sandbox of the namespace, with its finalizer, and
// the namespace's events: for a bench whose controller is stopped, so
// that the next run starts on an empty cluster.
func clean(args []string) error {
	fs := flag.NewFlagSet("loadgen clean", flag.ContinueOnError)
	kubeconfig := fs.String("kubeconfig", os.Getenv("KUBECONFIG"), "the kubeconfig")
	ns := fs.String("ns", "loadtest", "the sandboxes' namespace")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config(*kubeconfig)
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	ctx := context.Background()
	sbx := dyn.Resource(gvr).Namespace(*ns)
	deadline := time.Now().Add(5 * time.Minute)
	for {
		l, err := sbx.List(ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		if len(l.Items) == 0 {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%d sandboxes left", len(l.Items))
		}
		work := make(chan string)
		var wg sync.WaitGroup
		for i := 0; i < 32; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for n := range work {
					_, _ = sbx.Patch(ctx, n, types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`), metav1.PatchOptions{})
					_ = sbx.Delete(ctx, n, metav1.DeleteOptions{})
				}
			}()
		}
		for _, it := range l.Items {
			work <- it.GetName()
		}
		close(work)
		wg.Wait()
		fmt.Fprintf(os.Stderr, "clean: %d sandboxes removed\n", len(l.Items))
	}
	return kube.CoreV1().Events(*ns).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{})
}
