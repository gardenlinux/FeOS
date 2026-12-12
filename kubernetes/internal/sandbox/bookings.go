// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"context"
	"math"
	"strconv"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1 "github.com/gardenlinux/feos/kubernetes/api/v1alpha1"
)

// A placement counts the memory booked on each node from the cache, which
// may not hold yet the bookings written a moment ago, and from the
// bookings the placement lock's holders noted (book): each is noted under
// the lock before its status write, so the next placement counts it
// whether the write has reached the API and the cache or not. A booking
// is forgotten once the cache shows its sandbox past the version the
// write was made against: an update made under a resourceVersion is the
// sandbox's next version if it was made at all, so from then on the cache
// shows the booking, or what came after it. A lag only ever counts more:
// a release the cache shows late keeps its room booked a while longer.
//
// A sandbox the cache no longer has is deleted, and books nothing: a
// booking is noted for a sandbox the cache handed the reconciler. That
// holds for the bookings the leader noted itself. Its first placement
// reads the bookings from the API once as well (seedBookings), for the
// writes of the leader before it that the cache may not hold yet; one of
// those whose sandbox the cache does not have is kept for seedGrace.
//
// The cache's part is not walked at each placement: sums keeps the memory
// the cache's sandboxes book on each node, from the informer's events, and
// the version of each sandbox it holds, so that a placement costs the
// nodes and the bookings the sums do not show yet, not the sandboxes. The
// sums are the cache as its events showed it, a little behind the cache
// itself: a booking is forgotten only once the sums show its sandbox past
// its version, so that their lag, too, only counts more. A sandbox the
// sums do not have is new to them or deleted: a booking of one deleted
// since the last placement is forgotten, of any other it counts for
// seedGrace, which the events' lag never comes near. Until the handler has
// seen the cache's first list (and with no informer, in the package's
// tests) a placement walks the cache as before.

// booking is a sandbox's booking of a node's memory that the cache may
// not show yet.
type booking struct {
	node   string
	memory int64
	// rv is a resourceVersion of the sandbox: the cache shows the booking,
	// or what came after it, once it shows the sandbox past rv (past: the
	// write was made against rv) or at rv (not past: the booking was read
	// at rv from the API).
	rv   uint64
	past bool
	// seeded is when the booking was read from the API; zero for one the
	// leader noted.
	seeded time.Time
	// noted is when the leader noted it (book).
	noted time.Time
}

// bookings are the bookings that the cache may not show yet, by sandbox;
// under the placement lock.
type bookings struct {
	m map[types.UID]booking
	// seeded: the leader's first placement read the bookings from the API.
	seeded bool
}

// seedGrace is how long a booking read from the API counts while the
// cache does not have its sandbox at all: a sandbox made a moment before
// the leader started, or deleted since.
const seedGrace = time.Minute

// parseRV reads a resourceVersion: the API server's are etcd's revisions,
// numbers that grow with every write.
func parseRV(rv string) (uint64, bool) {
	n, err := strconv.ParseUint(rv, 10, 64)
	return n, err == nil
}

// shownBy reports whether a sandbox at the cache's resourceVersion rv
// shows the booking, or what came after it. A version that is not a
// number shows nothing: the booking counts until its sandbox is gone.
func (b booking) shownBy(rv string) bool {
	n, ok := parseRV(rv)
	if !ok {
		return false
	}
	if b.past {
		return n > b.rv
	}
	return n >= b.rv
}

// bookedBy is the node and memory a sandbox books as it stands: pending,
// running and paused sandboxes book their node; others nothing.
func bookedBy(s *sandboxv1.Sandbox) (string, int64) {
	switch s.Status.Phase {
	case sandboxv1.PhasePending, sandboxv1.PhaseRunning, sandboxv1.PhasePaused:
		if s.Status.Node != "" && s.Status.Resolved != nil && s.Status.Resolved.Resources != nil && s.Status.Resolved.Resources.Memory != nil {
			return s.Status.Node, s.Status.Resolved.Resources.Memory.Value()
		}
	}
	return "", 0
}

// book notes, under the placement lock, that the status write about to be
// made of s, under its resourceVersion, books memory on node.
func (r *Reconciler) book(s *sandboxv1.Sandbox, node string, memory int64) {
	if r.bookings.m == nil {
		r.bookings.m = map[types.UID]booking{}
	}
	rv, ok := parseRV(s.ResourceVersion)
	if !ok {
		rv = math.MaxUint64
	}
	r.bookings.m[s.UID] = booking{node: node, memory: memory, rv: rv, past: true, noted: time.Now()}
}

// memoryOf is the memory a resolved spec gives a sandbox.
func memoryOf(p *sandboxv1.SandboxSpec) int64 {
	if p == nil || p.Resources == nil || p.Resources.Memory == nil {
		return 0
	}
	return p.Resources.Memory.Value()
}

// bookedByNode is the memory booked on each node by the sandboxes other
// than self: as the cache shows them, or as the bookings the cache does
// not show yet; under the placement lock. From the sums once their handler
// has seen the cache's first list, by a walk of the cache before.
func (r *Reconciler) bookedByNode(ctx context.Context, self types.UID) (map[string]int64, error) {
	if !r.bookings.seeded {
		if err := r.seedBookings(ctx); err != nil {
			return nil, err
		}
	}
	if r.sums.ready() {
		return r.sums.booked(&r.bookings, self, time.Now()), nil
	}
	return r.walkBooked(ctx, self)
}

// walkBooked is bookedByNode by a walk of every sandbox of the cache,
// whose objects are read, not copied.
func (r *Reconciler) walkBooked(ctx context.Context, self types.UID) (map[string]int64, error) {
	var all sandboxv1.SandboxList
	if err := r.C.List(ctx, &all, client.UnsafeDisableDeepCopy); err != nil {
		return nil, err
	}
	booked := map[string]int64{}
	var seen map[types.UID]bool
	for i := range all.Items {
		o := &all.Items[i]
		node, memory := bookedBy(o)
		if b, ok := r.bookings.m[o.UID]; ok {
			if seen == nil {
				seen = map[types.UID]bool{}
			}
			seen[o.UID] = true
			if b.shownBy(o.ResourceVersion) {
				delete(r.bookings.m, o.UID)
			} else {
				node, memory = b.node, b.memory
			}
		}
		if node != "" && o.UID != self {
			booked[node] += memory
		}
	}
	for uid, b := range r.bookings.m {
		if seen[uid] {
			continue
		}
		if b.seeded.IsZero() || time.Since(b.seeded) > seedGrace {
			delete(r.bookings.m, uid)
			continue
		}
		if b.node != "" && uid != self {
			booked[b.node] += b.memory
		}
	}
	return booked, nil
}

// seedBookings reads the bookings from the API at the leader's first
// placement: the leader before it, or this process before a restart, may
// have written some that the cache does not hold yet. A booking the
// leader noted since it leads is newer, and stays.
func (r *Reconciler) seedBookings(ctx context.Context) error {
	var all sandboxv1.SandboxList
	if err := r.API.List(ctx, &all); err != nil {
		return err
	}
	if r.bookings.m == nil {
		r.bookings.m = map[types.UID]booking{}
	}
	now := time.Now()
	for i := range all.Items {
		o := &all.Items[i]
		node, memory := bookedBy(o)
		rv, ok := parseRV(o.ResourceVersion)
		if node == "" || !ok {
			continue
		}
		if _, noted := r.bookings.m[o.UID]; noted {
			continue
		}
		r.bookings.m[o.UID] = booking{node: node, memory: memory, rv: rv, seeded: now}
	}
	r.bookings.seeded = true
	return nil
}

// sums are the memory booked on each node as the informer's events showed
// the sandboxes, kept by its handler (handler), and each sandbox as they
// showed it last. Its own lock; under the placement lock when a placement
// reads it.
type sums struct {
	mu     sync.Mutex
	byNode map[string]int64
	of     map[types.UID]shown
	// gone are the sandboxes deleted since the last placement, whose
	// bookings it forgets; at most goneMax.
	gone map[types.UID]bool
	// synced reports whether the handler has seen the cache's first list;
	// nil: there is no handler.
	synced func() bool
}

// shown is a sandbox as the events showed it last: the node and memory it
// books, and its resourceVersion.
type shown struct {
	node   string
	memory int64
	rv     string
}

func (m *sums) ready() bool {
	m.mu.Lock()
	synced := m.synced
	m.mu.Unlock()
	return synced != nil && synced()
}

// put takes a sandbox as an event shows it.
func (m *sums) put(s *sandboxv1.Sandbox) {
	node, memory := bookedBy(s)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.of == nil {
		m.of, m.byNode = map[types.UID]shown{}, map[string]int64{}
	}
	if old, ok := m.of[s.UID]; ok {
		m.add(old.node, -old.memory)
	}
	m.add(node, memory)
	m.of[s.UID] = shown{node: node, memory: memory, rv: s.ResourceVersion}
}

// drop takes a sandbox's deletion.
func (m *sums) drop(uid types.UID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old, ok := m.of[uid]; ok {
		m.add(old.node, -old.memory)
		delete(m.of, uid)
	}
	if m.gone == nil || len(m.gone) >= goneMax {
		// Past goneMax without a placement between, a booking of a deleted
		// sandbox counts for seedGrace instead.
		m.gone = map[types.UID]bool{}
	}
	m.gone[uid] = true
}

// goneMax bounds the deletions the sums keep between two placements.
const goneMax = 10000

// add adds memory to a node's sum; under m.mu.
func (m *sums) add(node string, memory int64) {
	if node == "" || memory == 0 {
		return
	}
	if v := m.byNode[node] + memory; v != 0 {
		m.byNode[node] = v
	} else {
		delete(m.byNode, node)
	}
}

// booked is bookedByNode from the sums and the bookings they do not show
// yet; under the placement lock, which guards b. A booking the sums show
// is forgotten, and so is one of a sandbox deleted since; one of a
// sandbox they do not have otherwise counts for seedGrace from when it was
// noted or read.
func (m *sums) booked(b *bookings, self types.UID, now time.Time) map[string]int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	booked := make(map[string]int64, len(m.byNode))
	for node, v := range m.byNode {
		booked[node] = v
	}
	if sh, ok := m.of[self]; ok {
		booked[sh.node] -= sh.memory
	}
	for uid, bk := range b.m {
		sh, ok := m.of[uid]
		switch {
		case ok && bk.shownBy(sh.rv):
			delete(b.m, uid)
			continue
		case !ok && m.gone[uid]:
			delete(b.m, uid)
			continue
		case !ok:
			since := bk.noted
			if !bk.seeded.IsZero() {
				since = bk.seeded
			}
			if now.Sub(since) > seedGrace {
				delete(b.m, uid)
				continue
			}
		}
		if uid == self {
			continue
		}
		if ok {
			booked[sh.node] -= sh.memory
		}
		booked[bk.node] += bk.memory
	}
	m.gone = nil
	for node, v := range booked {
		if node == "" || v == 0 {
			delete(booked, node)
		}
	}
	return booked
}

// handler is the Sandbox informer's handler that keeps the sums.
func (m *sums) handler() toolscache.ResourceEventHandler {
	return toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(o any) {
			if s, ok := o.(*sandboxv1.Sandbox); ok {
				m.put(s)
			}
		},
		UpdateFunc: func(_, o any) {
			if s, ok := o.(*sandboxv1.Sandbox); ok {
				m.put(s)
			}
		},
		DeleteFunc: func(o any) {
			if d, ok := o.(toolscache.DeletedFinalStateUnknown); ok {
				o = d.Obj
			}
			if s, ok := o.(*sandboxv1.Sandbox); ok {
				m.drop(s.UID)
			}
		},
	}
}

// listen has the cache's Sandbox informer keep the sums
// (SetupWithManager).
func (m *sums) listen(ctx context.Context, inf informers) error {
	i, err := inf.GetInformer(ctx, &sandboxv1.Sandbox{})
	if err != nil {
		return err
	}
	reg, err := i.AddEventHandler(m.handler())
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.synced = reg.HasSynced
	m.mu.Unlock()
	return nil
}
