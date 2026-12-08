// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import { PHASES, callParts } from './sandboxes.js';

// A sandbox's life on a time line, from its Kubernetes Events alone:
//
//   phases  the event of each phase change (its reason is the phase it
//           enters, internal/sandbox/reconciler.go setStatus) starts a span
//           that lasts until the next one, or until an operation that
//           leaves it begins; the last lasts until now.
//   ops     an operation's event (Starting, Restoring, Resuming, Pausing,
//           Hibernating) is written when it begins, with the time it began;
//           it ends with the next phase change, in the phase it is for
//           (OPS) or another when it failed.
//   calls   a ToolCall event is written when the call ends, and its message
//           says how long it took: "<tool>: <what> → exit 0 in 3s, by …".
//   marks   every other event, at its time (mostly warnings).
//
// The event recorder folds events of the same reason and message into one,
// counted, with the first and the last time: such an event stands for a
// change at each of the two (those in between are not known any more).

// eventTime is when an event was last seen: the latest of the fields its
// reporter filled (core/v1 or events.k8s.io/v1). lastTimestamp is whole
// seconds; the control plane's eventTime, in the same second, has the
// microseconds. When the object was made is no such time: the control
// plane writes the event of an operation once the node took it, with the
// time it began. It counts only when no other field is there.
export function eventTime(e) {
  const ts = [e.lastTimestamp, e.series && e.series.lastObservedTime, e.eventTime, e.firstTimestamp].filter(Boolean);
  if (!ts.length) return e.metadata.creationTimestamp;
  return ts.reduce((a, b) => (new Date(b) > new Date(a) ? b : a), ts[0]);
}

export const eventCount = (e) => e.count || (e.series && e.series.count) || 1;

// times are the moments an event stands for, in ms: the last time, and the
// first as well when it was seen more than once.
export function times(e) {
  const last = new Date(eventTime(e)).getTime();
  const first = new Date(e.firstTimestamp || e.eventTime || eventTime(e)).getTime();
  return eventCount(e) > 1 && first < last ? [first, last] : [last];
}

const UNIT = { ns: 1e-6, us: 1e-3, 'µs': 1e-3, 'μs': 1e-3, ms: 1, s: 1e3, m: 60e3, h: 3600e3 };

// goDuration reads a Go duration ("3s", "131ms", "1m2.5s") as ms; NaN when
// it is none.
export function goDuration(s) {
  const parts = /^(?:[\d.]+(?:ns|us|µs|μs|ms|s|m|h))+$/.test(s || '') ? s.match(/[\d.]+(?:ns|us|µs|μs|ms|s|m|h)/g) : null;
  if (!parts) return NaN;
  return parts.reduce((sum, p) => {
    const [, n, u] = /^([\d.]+)(.+)$/.exec(p);
    return sum + parseFloat(n) * UNIT[u];
  }, 0);
}

// callOf reads a ToolCall event: its tool, what it was called on, its
// result as the message says it, how it ended ('ok', 'exit' for a command
// that exited other than 0, 'failed'), and how long it took (ms; 0 when
// the message does not say).
export function callOf(e) {
  const { tool, rest } = callParts(e.message);
  const at = rest.lastIndexOf('→ ');
  const what = at >= 0 ? rest.slice(0, at).trim() : rest;
  const result = at >= 0 ? rest.slice(at + 2) : '';
  const m = /^(?:exit (-?\d+)|failed) in (\S+?)(?:[:,]\s|$)/.exec(result);
  let outcome = e.type === 'Warning' ? 'failed' : 'ok';
  if (m && m[1] === undefined) outcome = 'failed';
  else if (m && m[1] !== '0') outcome = 'exit';
  const ms = m ? goDuration(m[2]) : NaN;
  return { tool: tool || 'call', what, result, outcome, ms: Number.isFinite(ms) ? ms : 0 };
}

const PHASE_SET = new Set(PHASES);

// OPS are the operations and the phase each ends in.
export const OPS = {
  Starting: 'Running', Restoring: 'Running', Resuming: 'Running', Pausing: 'Paused', Hibernating: 'Hibernated',
};

// lifeOf lays out a sandbox's events: the phase spans (end null while it
// lasts), the operations (end null while they last; ok false when they
// ended in another phase than theirs), the calls and the other events,
// each with the event it is from, and the first and last time of them all
// (ms).
export function lifeOf(events) {
  const changes = [];
  const calls = [];
  const marks = [];
  const opEvs = [];
  for (const e of events || []) {
    const uid = e.metadata.uid;
    if (PHASE_SET.has(e.reason)) {
      for (const t of times(e)) changes.push({ t, phase: e.reason, ev: e });
    } else if (OPS[e.reason]) {
      for (const t of times(e)) opEvs.push({ t, ev: e });
    } else if (e.reason === 'ToolCall') {
      const c = callOf(e);
      const end = times(e).at(-1);
      calls.push({ id: uid, start: end - c.ms, end, ev: e, ...c });
    } else {
      times(e).forEach((t, i) => marks.push({ id: `${uid}#${i}`, start: t, end: t, ev: e, warn: e.type === 'Warning' }));
    }
  }
  changes.sort((a, b) => a.t - b.t);
  const phases = [];
  for (const c of changes) {
    const last = phases.at(-1);
    if (last && last.phase === c.phase) continue;
    if (last) last.end = c.t;
    phases.push({ id: `${c.ev.metadata.uid}@${c.t}`, phase: c.phase, start: c.t, end: null, ev: c.ev });
  }
  const ops = opEvs.sort((a, b) => a.t - b.t).map(({ t, ev }) => {
    const done = changes.find((c) => c.t >= t);
    return {
      id: `${ev.metadata.uid}@${t}`, op: ev.reason, start: t, end: done ? done.t : null, ev,
      endEv: done ? done.ev : null, ok: !done || done.phase === OPS[ev.reason],
    };
  });
  // A phase ends where an operation that leaves it begins: a sandbox
  // that pauses does no more work, though its phase changes only once the
  // node is done.
  for (const p of phases) {
    const leave = ops.find((o) => o.start > p.start && (p.end == null || o.start < p.end) && OPS[o.op] !== p.phase);
    if (leave) p.end = leave.start;
  }
  calls.sort((a, b) => a.start - b.start);
  marks.sort((a, b) => a.start - b.start);
  const all = [...phases.map((p) => p.start), ...ops.map((o) => o.start), ...calls.map((c) => c.start), ...marks.map((m) => m.start)];
  const ends = [...ops.filter((o) => o.end != null).map((o) => o.end), ...calls.map((c) => c.end), ...marks.map((m) => m.end)];
  return {
    phases, ops, calls, marks,
    min: all.length ? Math.min(...all) : NaN,
    max: all.length ? Math.max(...all, ...ends) : NaN,
  };
}

// pack puts items that overlap in time on different rows, top to bottom,
// the earliest that is free; gap is the least time (ms) between two on a
// row, so that marks and short spans keep apart on screen. Items sorted by
// start; returns the row of each id and the number of rows.
export function pack(items, gap = 0) {
  const ends = [];
  const row = new Map();
  for (const it of items) {
    let r = ends.findIndex((end) => end + gap <= it.start);
    if (r === -1) { r = ends.length; ends.push(0); }
    ends[r] = Math.max(it.end, it.start);
    row.set(it.id, r);
  }
  return { row, n: Math.max(1, ends.length) };
}

// The steps of the axis, the smallest that leaves `target` ticks or fewer.
const STEPS = [1e3, 2e3, 5e3, 10e3, 15e3, 30e3, 60e3, 120e3, 300e3, 600e3, 900e3, 1800e3, 3600e3, 7200e3, 21600e3, 86400e3];
export function tickStep(rangeMs, target = 8) {
  return STEPS.find((s) => s >= rangeMs / target) || STEPS.at(-1);
}

const pad = (n) => String(n).padStart(2, '0');

// clock is a time of day in UTC, as the events show their times: to the
// second when the step is under a minute.
export function clock(ms, step = 1000) {
  const d = new Date(ms);
  const hm = `${pad(d.getUTCHours())}:${pad(d.getUTCMinutes())}`;
  return step < 60e3 ? `${hm}:${pad(d.getUTCSeconds())}` : hm;
}

// span says how long ms is, briefly.
export function span(ms) {
  if (ms < 1000) return `${Math.round(ms)}ms`;
  if (ms < 60e3) return `${(ms / 1000).toFixed(ms < 10e3 ? 1 : 0)}s`;
  const s = Math.round(ms / 1000);
  if (s < 3600) return `${Math.floor(s / 60)}m${s % 60 ? ` ${s % 60}s` : ''}`;
  const m = Math.round(s / 60);
  return `${Math.floor(m / 60)}h${m % 60 ? ` ${m % 60}m` : ''}`;
}
