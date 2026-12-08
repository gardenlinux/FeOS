// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest';
import { callOf, eventTime, goDuration, lifeOf, pack, span } from './timeline.js';

let n = 0;
const ev = (reason, at, message = '', more = {}) => ({
  metadata: { uid: `u${++n}`, creationTimestamp: at }, reason, message, type: 'Normal',
  firstTimestamp: at, lastTimestamp: at, eventTime: at, count: 1, ...more,
});
const ms = (s) => new Date(s).getTime();

describe('the lifecycle time line', () => {
  it('takes an event at its time, not when it was written', () => {
    const e = ev('Pausing', '2026-12-03T15:01:48.368450Z');
    e.lastTimestamp = e.firstTimestamp = '2026-12-03T15:01:48Z';
    e.metadata.creationTimestamp = '2026-12-03T15:01:53Z';
    expect(eventTime(e)).toBe('2026-12-03T15:01:48.368450Z');
    expect(eventTime({ metadata: { creationTimestamp: '2026-12-03T15:01:53Z' } })).toBe('2026-12-03T15:01:53Z');
  });

  it('reads Go durations', () => {
    expect(goDuration('3s')).toBe(3000);
    expect(goDuration('131ms')).toBe(131);
    expect(goDuration('1m2.5s')).toBe(62500);
    expect(goDuration('2h0m0s')).toBe(7200e3);
    expect(goDuration('soon')).toBeNaN();
  });

  it('reads a call', () => {
    const c = callOf(ev('ToolCall', '2026-12-03T13:44:28Z', 'bash: ping -c 4 google.com → exit 0 in 3s, by system:serviceaccount:fechat:fechat'));
    expect(c).toMatchObject({ tool: 'bash', what: 'ping -c 4 google.com', outcome: 'ok', ms: 3000 });
    expect(callOf(ev('ToolCall', '2026-12-03T13:44:28Z', 'bash: false → exit 1 in 12ms')).outcome).toBe('exit');
    const f = callOf(ev('ToolCall', '2026-12-03T13:44:28Z', 'read: /nope → failed in 4ms: no such file, by x', { type: 'Warning' }));
    expect(f).toMatchObject({ tool: 'read', what: '/nope', outcome: 'failed', ms: 4 });
    expect(callOf(ev('ToolCall', '2026-12-03T13:44:28Z', 'process_stop → exit 0 in 131ms')).what).toBe('');
  });

  it('spans the phases from change to change, the last until now', () => {
    const l = lifeOf([
      ev('Running', '2026-12-03T13:34:51Z', 'Running: started in 1.9s'),
      ev('Pending', '2026-12-03T13:34:49Z'),
      ev('Paused', '2026-12-03T13:46:35Z'),
      ev('Hibernated', '2026-12-03T13:46:43Z'),
    ]);
    expect(l.phases.map((p) => [p.phase, p.start, p.end])).toEqual([
      ['Pending', ms('2026-12-03T13:34:49Z'), ms('2026-12-03T13:34:51Z')],
      ['Running', ms('2026-12-03T13:34:51Z'), ms('2026-12-03T13:46:35Z')],
      ['Paused', ms('2026-12-03T13:46:35Z'), ms('2026-12-03T13:46:43Z')],
      ['Hibernated', ms('2026-12-03T13:46:43Z'), null],
    ]);
  });

  it('takes a folded event for a change at its first and its last time', () => {
    const l = lifeOf([
      ev('Hibernated', '2026-12-03T13:51:42Z', 'Hibernated', { firstTimestamp: '2026-12-03T13:46:46Z', count: 2 }),
      ev('Pending', '2026-12-03T13:49:30Z'),
      ev('Running', '2026-12-03T13:49:31Z'),
    ]);
    expect(l.phases.map((p) => p.phase)).toEqual(['Hibernated', 'Pending', 'Running', 'Hibernated']);
  });

  it('spans a call back from its end, and marks the other events', () => {
    const l = lifeOf([
      ev('ToolCall', '2026-12-03T13:44:28Z', 'bash: sleep 3 → exit 0 in 3s'),
      ev('PauseFailed', '2026-12-03T13:46:43Z', 'busy', { type: 'Warning' }),
      ev('ToolCallsDropped', '2026-12-03T13:46:35Z', '3 calls not recorded', { type: 'Warning' }),
    ]);
    expect(l.calls[0]).toMatchObject({ start: ms('2026-12-03T13:44:25Z'), end: ms('2026-12-03T13:44:28Z') });
    expect(l.marks.map((m) => [m.ev.reason, m.end - m.start])).toEqual([['ToolCallsDropped', 0], ['PauseFailed', 0]]);
    expect(l.min).toBe(ms('2026-12-03T13:44:25Z'));
  });

  it('spans an operation from its event to the phase it ends in', () => {
    const l = lifeOf([
      ev('Running', '2026-12-03T13:44:33Z'),
      ev('Pausing', '2026-12-03T13:46:43.100Z', 'idle for 15s'),
      ev('Paused', '2026-12-03T13:46:43.150Z'),
      ev('Hibernating', '2026-12-03T13:46:43.300Z'),
      ev('Hibernated', '2026-12-03T13:46:46Z'),
      ev('Restoring', '2026-12-03T13:49:30Z'),
      ev('Failed', '2026-12-03T13:49:31Z', '', { type: 'Warning' }),
      ev('Resuming', '2026-12-03T13:55:00Z'),
    ]);
    expect(l.ops.map((o) => [o.op, o.end && o.end - o.start, o.ok])).toEqual([
      ['Pausing', 50, true], ['Hibernating', 2700, true], ['Restoring', 1000, false], ['Resuming', null, true],
    ]);
    expect(l.marks).toEqual([]);
    // a phase ends where the operation that leaves it begins
    expect(l.phases.map((p) => [p.phase, p.end && new Date(p.end).toISOString()])).toEqual([
      ['Running', '2026-12-03T13:46:43.100Z'], ['Paused', '2026-12-03T13:46:43.300Z'],
      ['Hibernated', '2026-12-03T13:49:30.000Z'], ['Failed', '2026-12-03T13:55:00.000Z'],
    ]);
  });

  it('packs what overlaps on rows of its own', () => {
    const { row, n: rows } = pack([
      { id: 'a', start: 0, end: 10 }, { id: 'b', start: 5, end: 8 }, { id: 'c', start: 10, end: 12 }, { id: 'd', start: 9, end: 9 },
    ]);
    expect([row.get('a'), row.get('b'), row.get('c'), row.get('d')]).toEqual([0, 1, 0, 1]);
    expect(rows).toBe(2);
  });

  it('says how long, briefly', () => {
    expect(span(450)).toBe('450ms');
    expect(span(8700)).toBe('8.7s');
    expect(span(704e3)).toBe('11m 44s');
    expect(span(3600e3)).toBe('1h');
  });
});
