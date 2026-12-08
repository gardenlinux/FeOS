// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// HostIndex indexes sandboxes by the DNS labels of their served ports.
const HostIndex = "status.endpoints.ports.host"

// portLabel is a served port's DNS label, <port>--<sandbox>--<namespace>:
// a label has at most 63 characters, and a longer one is not served.
func portLabel(port int32, name, namespace string) (string, bool) {
	l := strconv.Itoa(int(port)) + "--" + name + "--" + namespace
	return l, len(l) <= 63
}

// portEndpoints are the served ports of a sandbox with the parameters p:
// the spec's and those a call exposed. A port of the spec that names its
// clients is served at the entrance alone (ADR 0071), and the spec wins
// over a call that exposed the same port. long are the ports whose name
// is too long for a DNS label; unserved those that name their clients
// where there is no entrance.
func (r *Reconciler) portEndpoints(s *sandboxv1.Sandbox, p *sandboxv1.SandboxParameters, exposed []int32) (out []sandboxv1.PortEndpoint, long, unserved []string) {
	if p == nil {
		return nil, nil, nil
	}
	from := map[int32]string{}
	for _, x := range exposed {
		from[x] = "call"
	}
	clients := map[int32]bool{}
	for _, x := range p.Ports {
		from[x.Port] = "spec"
		clients[x.Port] = len(x.Clients) > 0
	}
	ports := make([]int32, 0, len(from))
	for x := range from {
		ports = append(ports, x)
	}
	slices.Sort(ports)
	for _, x := range ports {
		scope, domain, scheme := sandboxv1.ScopeInternet, r.PortDomain, r.portScheme()
		if clients[x] {
			// The entrance takes mutual TLS and nothing else (ADR 0071).
			scope, domain, scheme = sandboxv1.ScopeCluster, r.EntranceDomain, "https"
			if domain == "" {
				unserved = append(unserved, strconv.Itoa(int(x)))
				continue
			}
		}
		if domain == "" {
			continue
		}
		l, ok := portLabel(x, s.Name, s.Namespace)
		if !ok {
			long = append(long, strconv.Itoa(int(x)))
			continue
		}
		host := l + "." + domain
		out = append(out, sandboxv1.PortEndpoint{Port: x, Host: host, URL: scheme + "://" + host + "/", From: from[x], Scope: scope})
	}
	return out, long, unserved
}

// setEndpoints writes the sandbox's endpoints for p into st. Where p
// denies exposing by call, the ports a call exposed leave the status and
// are no longer served (ADR 0070).
func (r *Reconciler) setEndpoints(s *sandboxv1.Sandbox, st *sandboxv1.SandboxStatus, p *sandboxv1.SandboxParameters) {
	if p != nil && p.ExposeByCall == sandboxv1.ExposeByCallDenied {
		st.ExposedPorts = nil
	}
	e := r.endpoints(s)
	ports, long, unserved := r.portEndpoints(s, p, st.ExposedPorts)
	e.Ports = ports
	st.Endpoints = e
	var reason string
	var why []string
	if len(unserved) > 0 {
		reason = "NoEntrance"
		why = append(why, fmt.Sprintf("port %s: names its clients, and this installation has no entrance for them (ADR 0071)",
			strings.Join(unserved, ", ")))
	}
	if len(long) > 0 {
		reason = "NameTooLong"
		why = append(why, fmt.Sprintf("port %s: <port>--%s--%s is longer than a DNS label's 63 characters",
			strings.Join(long, ", "), s.Name, s.Namespace))
	}
	if reason != "" {
		setCondition(st, "PortsServed", false, reason, strings.Join(why, "; "))
	} else if len(ports) > 0 {
		setCondition(st, "PortsServed", true, "Served", "")
	}
}

// Clients are the SPIFFE IDs the port of s names as its clients, as the
// sandbox is now; none for a port without them.
func Clients(s *sandboxv1.Sandbox, port int32) []string {
	if s.Status.Resolved == nil {
		return nil
	}
	for _, x := range s.Status.Resolved.Ports {
		if x.Port == port {
			return x.Clients
		}
	}
	return nil
}

// Admits says whether a client with the SPIFFE ID id is among clients:
// equal to one, or beginning with what one has before its trailing "*"
// (ADR 0071).
func Admits(clients []string, id string) bool {
	if id == "" {
		return false
	}
	for _, c := range clients {
		if p, ok := strings.CutSuffix(c, "*"); ok {
			if p != "" && strings.HasPrefix(id, p) {
				return true
			}
		} else if c == id {
			return true
		}
	}
	return false
}

// ErrPort is a port that cannot be exposed.
var ErrPort = errors.New("port")

// ErrExposeDenied is a sandbox whose spec keeps calls from exposing its
// ports (ADR 0070).
var ErrExposeDenied = errors.New("the sandbox's spec denies exposing ports by call (exposeByCall: Denied); it serves the ports its spec names")

// callsMayExpose reports whether calls may expose the sandbox's ports
// (ADR 0070): its own exposeByCall, which changes in place, else what it
// was resolved to, else, before it is made, its template's t.
func callsMayExpose(s *sandboxv1.Sandbox, t *sandboxv1.SandboxParameters) bool {
	v := s.Spec.ExposeByCall
	if v == "" && s.Status.Resolved != nil {
		v = s.Status.Resolved.ExposeByCall
	} else if v == "" && t != nil {
		v = t.ExposeByCall
	}
	return v != sandboxv1.ExposeByCallDenied
}

// ExposeByCall returns ErrExposeDenied if the sandbox's spec keeps calls
// from exposing its ports, for the door's list of tools (ADR 0070).
func (r *Reconciler) ExposeByCall(ctx context.Context, key types.NamespacedName) error {
	var s sandboxv1.Sandbox
	if err := r.C.Get(ctx, key, &s); err != nil {
		return err
	}
	var t *sandboxv1.SandboxParameters
	if s.Spec.ExposeByCall == "" && s.Status.Resolved == nil && s.Spec.Template != "" {
		var o sandboxv1.SandboxTemplate
		if err := r.C.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: s.Spec.Template}, &o); err == nil {
			t = &o.Spec
		} else if !apierrors.IsNotFound(err) {
			return err
		}
	}
	if !callsMayExpose(&s, t) {
		return ErrExposeDenied
	}
	return nil
}

// Expose serves a port of the sandbox, for a call (expose_port), and
// returns its URL.
func (r *Reconciler) Expose(ctx context.Context, key types.NamespacedName, port int32, expose bool) (string, error) {
	if r.PortDomain == "" {
		return "", fmt.Errorf("%w: this installation serves no ports", ErrPort)
	}
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("%w: %d is not a port", ErrPort, port)
	}
	unlock := r.locks.lock(key)
	defer unlock()
	var url string
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var s sandboxv1.Sandbox
		if err := r.API.Get(ctx, key, &s); err != nil {
			return err
		}
		if !callsMayExpose(&s, nil) {
			return ErrExposeDenied
		}
		if s.Status.Resolved == nil {
			return fmt.Errorf("%w: the sandbox is not made yet", ErrPort)
		}
		if expose {
			if len(Clients(&s, port)) > 0 {
				return fmt.Errorf("%w: port %d names its clients, and is served to them alone (ADR 0071)", ErrPort, port)
			}
			if _, ok := portLabel(port, s.Name, s.Namespace); !ok {
				return fmt.Errorf("%w: <port>--%s--%s is longer than a DNS label's 63 characters", ErrPort, s.Name, s.Namespace)
			}
			if !slices.Contains(s.Status.ExposedPorts, port) {
				s.Status.ExposedPorts = append(s.Status.ExposedPorts, port)
				slices.Sort(s.Status.ExposedPorts)
			}
		} else {
			s.Status.ExposedPorts = slices.DeleteFunc(s.Status.ExposedPorts, func(x int32) bool { return x == port })
		}
		r.setEndpoints(&s, &s.Status, s.Status.Resolved)
		url = ""
		for _, e := range s.Status.Endpoints.Ports {
			if e.Port == port {
				url = e.URL
			}
		}
		return r.C.Status().Update(ctx, &s)
	})
	if err == nil && expose {
		r.Log.Info("port exposed by a call", "namespace", key.Namespace, "name", key.Name, "port", port, "url", url)
	}
	return url, err
}

// ByHost returns the sandbox and port a served host names in scope: a
// port served at the entrance is not found as one on the internet, nor
// the other way round.
func (r *Reconciler) ByHost(ctx context.Context, host, scope string) (*sandboxv1.Sandbox, int32, error) {
	var list sandboxv1.SandboxList
	if err := r.C.List(ctx, &list, client.MatchingFields{HostIndex: host}); err != nil {
		return nil, 0, err
	}
	for i := range list.Items {
		if list.Items[i].Status.Endpoints == nil {
			continue
		}
		for _, e := range list.Items[i].Status.Endpoints.Ports {
			if e.Host == host && scopeOf(e) == scope {
				return &list.Items[i], e.Port, nil
			}
		}
	}
	return nil, 0, nil
}

// scopeOf is an endpoint's scope; one written before there were scopes
// is on the internet.
func scopeOf(e sandboxv1.PortEndpoint) string {
	if e.Scope == "" {
		return sandboxv1.ScopeInternet
	}
	return e.Scope
}

func hostsOf(o client.Object) []string {
	s := o.(*sandboxv1.Sandbox)
	if s.Status.Endpoints == nil {
		return nil
	}
	var out []string
	for _, e := range s.Status.Endpoints.Ports {
		out = append(out, e.Host)
	}
	sort.Strings(out)
	return out
}

var _ = equality.Semantic

// portScheme is the scheme of the URLs of ports served at PortDomain.
func (r *Reconciler) portScheme() string {
	if r.PortScheme == "" {
		return "https"
	}
	return r.PortScheme
}
