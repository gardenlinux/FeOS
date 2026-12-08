// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import { quantity } from './format.js';

// SHARE is the part of a node's memory that sandboxes may book, as the
// control plane places (internal/sandbox/spec.go).
export const SHARE = 0.6;

// BOOKING are the phases that hold room on their node.
export const BOOKING = new Set(['Pending', 'Running', 'Paused']);

// kubeNodeName finds the Kubernetes node a SandboxNode is named after:
// the SandboxNode carries the node's name up to its first dot.
export function kubeNodeFor(name, kubeNodes) {
  return (kubeNodes || []).find((n) => n.metadata.name === name || n.metadata.name.split('.')[0] === name);
}

// nodeLoad is what the sandboxes on a node have.
export function nodeLoad(node, sandboxes) {
  const on = (sandboxes || []).filter((s) => s.status && s.status.node === node.metadata.name);
  let cpu = 0;
  let mem = 0;
  let booking = 0;
  for (const s of on) {
    if (!BOOKING.has(s.status.phase || 'Pending')) continue;
    booking++;
    const r = (s.status.resolved && s.status.resolved.resources) || {};
    cpu += r.cpu || 0;
    mem += quantity(r.memory) || 0;
  }
  const st = node.status || {};
  const memCap = (st.memoryBytes || 0) * SHARE;
  return { on, booking, cpu, mem, memCap, memPct: memCap ? Math.min(100, (100 * mem) / memCap) : 0, cpuCap: st.cpuCores || 0 };
}

// nodeState is a node's state in a word and its tone.
export function nodeState(node, now = Date.now()) {
  const st = node.status || {};
  if (!st.joined) return ['waiting to join', 'off'];
  if (st.draining) return ['draining', 'idle'];
  if (!st.ready) return ['not ready', 'bad'];
  if (st.lastReport && now - new Date(st.lastReport).getTime() > 10 * 60 * 1000) return ['silent', 'idle'];
  return ['ready', 'ok'];
}
