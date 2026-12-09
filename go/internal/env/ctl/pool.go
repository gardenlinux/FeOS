// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package ctl

import (
	"context"
	"log/slog"
	"sync"

	"github.com/gardenlinux/feos/go/internal/podid"
)

// poolWorkers is how many tasks the pool runs at once (§4.2: 8 per
// instance).
const poolWorkers = 8

// pool runs the controller's slow work off its loops: Engine.Ensure of
// the rows that should run, and the start of an attached service in a
// sandbox it has to wake. At most poolWorkers tasks run at once; a task
// whose key is queued or running is not queued again (single flight per
// row). Each task runs with the context it was queued with, the loop's,
// which ends with the leader's term; a worker ends when the queue is
// empty. Once closed, the pool queues nothing more.
type pool struct {
	log     *slog.Logger
	workers int

	mu      sync.Mutex
	queue   []task
	keys    map[string]bool
	running int
	closed  bool
	wg      sync.WaitGroup
}

// task is a queued piece of work.
type task struct {
	ctx context.Context
	key string
	fn  func(ctx context.Context)
}

func newPool(workers int, log *slog.Logger) *pool {
	return &pool{log: log, workers: workers, keys: map[string]bool{}}
}

// run queues fn under key unless a task of key is queued or running or the
// pool is closed; it reports whether it queued it.
func (p *pool) run(ctx context.Context, key string, fn func(ctx context.Context)) bool {
	if ctx.Err() != nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.keys[key] {
		return false
	}
	p.keys[key] = true
	p.queue = append(p.queue, task{ctx: ctx, key: key, fn: fn})
	if p.running < p.workers {
		p.running++
		p.wg.Add(1)
		go p.work()
	}
	return true
}

// busy reports whether a task of key is queued or running.
func (p *pool) busy(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.keys[key]
}

// work runs queued tasks until the queue is empty.
func (p *pool) work() {
	defer p.wg.Done()
	for {
		p.mu.Lock()
		if len(p.queue) == 0 {
			p.running--
			p.mu.Unlock()
			return
		}
		t := p.queue[0]
		p.queue = p.queue[1:]
		p.mu.Unlock()
		if t.ctx.Err() == nil {
			t.fn(t.ctx)
		}
		p.mu.Lock()
		delete(p.keys, t.key)
		p.mu.Unlock()
	}
}

// close makes the pool queue nothing more and waits for the tasks it has;
// their contexts end them. The loops that queue tasks may still run while
// it waits, as Run's context and the leader's term end apart: what they
// queue after it is refused. closed is set under mu, so that every
// worker's wg.Add comes before the Wait, as sync.WaitGroup requires;
// without, a task queued as the wait began could start a worker after
// close returned, or make Wait panic.
func (p *pool) close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.wg.Wait()
}

// ensureKey is the pool's key of a row's Ensure.
func ensureKey(id podid.ID) string { return "ensure/" + id.String() }

// ensure queues Engine.Ensure of the row: it brings the row's pod up
// (create, start, resume, restore). Its failure is logged; the next pass
// sees the row as it is.
func (c *Controller) ensure(ctx context.Context, id podid.ID) {
	c.ensureThen(ctx, id, nil)
}

// ensureThen is ensure, with failed called with the error of an Ensure
// that failed (nil: none is).
func (c *Controller) ensureThen(ctx context.Context, id podid.ID, failed func(ctx context.Context, err error)) {
	c.pool.run(ctx, ensureKey(id), func(ctx context.Context) {
		if _, err := c.d.Engine.Ensure(ctx, id); err != nil && ctx.Err() == nil {
			c.log.Debug("an instance did not come up", "sandbox", id, "err", err)
			if failed != nil {
				failed(ctx, err)
			}
		}
	})
}
