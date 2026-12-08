// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// What the views know of sandboxes and templates, apart from React.

export const PHASES = ['Running', 'Pending', 'Paused', 'Hibernated', 'Failed', 'Lost', 'Expired'];

// key is a sandbox's namespace and name.
export const key = (o) => o.metadata.namespace + '/' + o.metadata.name;

// params is what a sandbox is: its resolved parameters once the control
// plane fixed them, its spec before.
export function params(s) {
  return (s.status && s.status.resolved) || s.spec || {};
}

export function phaseOf(s) {
  return (s.status && s.status.phase) || 'Pending';
}

export function phaseCounts(list) {
  const c = Object.fromEntries(PHASES.map((p) => [p, 0]));
  for (const s of list || []) c[phaseOf(s)] = (c[phaseOf(s)] || 0) + 1;
  return c;
}

// readyCondition is a sandbox's Ready condition, if it has one.
export function readyCondition(s) {
  return ((s.status && s.status.conditions) || []).find((c) => c.type === 'Ready');
}

// problem is what a person should read about a sandbox that is not well:
// the Ready condition's message of a sandbox that failed or was lost.
export function problem(s) {
  const p = phaseOf(s);
  const c = readyCondition(s);
  if ((p === 'Failed' || p === 'Lost') && c) return c.message || c.reason;
  const b = ((s.status && s.status.conditions) || []).find((x) => x.type === 'CredentialsServed' && x.status === 'False');
  if (b) return b.message || b.reason;
  return '';
}

export function sizeWords(p) {
  const r = (p && p.resources) || {};
  const parts = [];
  if (r.cpu) parts.push(r.cpu + ' vCPU');
  if (r.memory) parts.push(r.memory);
  if (r.disk) parts.push(r.disk + ' disk');
  return parts.join(' · ') || 'default size';
}

export function egressWords(e) {
  if (!e) return 'the internet';
  if (e.none) return 'nothing';
  const parts = [];
  if (e.domains && e.domains.length) parts.push(e.domains.length === 1 ? e.domains[0] : e.domains.length + ' domains');
  if (e.blocks && e.blocks.length) parts.push(e.blocks.length === 1 ? e.blocks[0].cidr : e.blocks.length + ' address blocks');
  return parts.join(', ') || 'the internet';
}

export function idleWords(i) {
  if (!i) return 'defaults';
  const parts = [];
  if (i.pauseAfter) parts.push('pause ' + i.pauseAfter);
  if (i.hibernateAfter) parts.push('hibernate ' + i.hibernateAfter);
  if (i.expireAfter) parts.push('expire ' + i.expireAfter);
  return parts.join(' · ') || 'defaults';
}

// ------------------------------------------------------------- the form --

// emptyForm is the form of SandboxParameters (a sandbox's or a
// template's), as strings.
export function emptyForm() {
  return {
    image: '', pullSecrets: '', cpu: '', memory: '', disk: '', workdir: '', env: '', command: '',
    egress: 'internet', domains: '', blocks: '', credentials: [], pauseAfter: '', hibernateAfter: '', expireAfter: '',
  };
}

const lines = (s) => s.split('\n').map((l) => l.trim()).filter(Boolean);
const words = (s) => s.split(/[\s,]+/).map((l) => l.trim()).filter(Boolean);

// formToParams makes SandboxParameters of a form, leaving out what is
// empty, and returns the problems it found.
export function formToParams(f) {
  const p = {};
  const errs = [];
  if (f.image.trim()) p.image = f.image.trim();
  const ps = words(f.pullSecrets);
  if (ps.length) p.imagePullSecrets = ps.map((name) => ({ name }));
  const r = {};
  if (f.cpu.trim()) {
    const n = Number(f.cpu);
    if (!Number.isInteger(n) || n < 1 || n > 16) errs.push('vCPUs: a whole number from 1 to 16');
    else r.cpu = n;
  }
  const qty = /^[0-9]+(\.[0-9]+)?(Ki|Mi|Gi|Ti|k|M|G|T)?$/;
  if (f.memory.trim()) { if (!qty.test(f.memory.trim())) errs.push('memory: a quantity like 2Gi'); else r.memory = f.memory.trim(); }
  if (f.disk.trim()) { if (!qty.test(f.disk.trim())) errs.push('disk: a quantity like 10Gi'); else r.disk = f.disk.trim(); }
  if (Object.keys(r).length) p.resources = r;
  if (f.workdir.trim()) p.workdir = f.workdir.trim();
  const env = [];
  for (const l of lines(f.env)) {
    const i = l.indexOf('=');
    if (i <= 0) { errs.push(`environment: "${l}" is no NAME=value`); continue; }
    env.push({ name: l.slice(0, i), value: l.slice(i + 1) });
  }
  if (env.length) p.env = env;
  const cmd = lines(f.command);
  if (cmd.length) p.command = cmd;
  if (f.egress === 'none') p.egress = { none: true };
  if (f.egress === 'some') {
    const e = {};
    const d = words(f.domains);
    if (d.length) e.domains = d;
    const blocks = [];
    for (const l of lines(f.blocks)) {
      const [cidr, ...rest] = l.split(/\s+/);
      const ex = rest.join(' ').replace(/^except\s*/i, '');
      blocks.push(ex ? { cidr, except: words(ex) } : { cidr });
    }
    if (blocks.length) e.blocks = blocks;
    if (!e.domains && !e.blocks) errs.push('egress: name domains or address blocks, or choose none');
    p.egress = e;
  }
  if (f.credentials.length) p.credentials = [...f.credentials];
  const dur = /^([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$/;
  const idle = {};
  for (const k of ['pauseAfter', 'hibernateAfter', 'expireAfter']) {
    const v = f[k].trim();
    if (!v) continue;
    if (!dur.test(v)) errs.push(`${k}: a duration like 5m, 1h or 168h`);
    else idle[k] = v;
  }
  if (Object.keys(idle).length) p.idle = idle;
  return { params: p, errs };
}

// paramsToForm is the form of SandboxParameters.
export function paramsToForm(p = {}) {
  const f = emptyForm();
  f.image = p.image || '';
  f.pullSecrets = (p.imagePullSecrets || []).map((s) => s.name).join(', ');
  const r = p.resources || {};
  f.cpu = r.cpu ? String(r.cpu) : '';
  f.memory = r.memory || '';
  f.disk = r.disk || '';
  f.workdir = p.workdir || '';
  f.env = (p.env || []).map((e) => `${e.name}=${e.value || ''}`).join('\n');
  f.command = (p.command || []).join('\n');
  if (p.egress && p.egress.none) f.egress = 'none';
  else if (p.egress && ((p.egress.domains || []).length || (p.egress.blocks || []).length)) {
    f.egress = 'some';
    f.domains = (p.egress.domains || []).join('\n');
    f.blocks = (p.egress.blocks || []).map((b) => b.cidr + (b.except && b.except.length ? ' except ' + b.except.join(', ') : '')).join('\n');
  }
  f.credentials = [...(p.credentials || [])];
  const i = p.idle || {};
  f.pauseAfter = i.pauseAfter || '';
  f.hibernateAfter = i.hibernateAfter || '';
  f.expireAfter = i.expireAfter || '';
  return f;
}

// NAME is a valid object name.
export const NAME = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/;

// callParts splits a ToolCall event's message, "<tool>: <what> → <end>"
// or "<tool> → <end>" (internal/sandbox/calls.go), into its tool and the
// rest; a message of another shape has no tool.
export function callParts(msg) {
  const m = /^([\w.-]+)(?:: | (?=→))([\s\S]*)$/.exec(msg || '');
  return m ? { tool: m[1], rest: m[2] } : { tool: '', rest: msg || '' };
}
