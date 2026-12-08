// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// ago is how long ago a time was, in the largest whole unit.
export function ago(t, now = Date.now()) {
  if (!t) return '—';
  const ms = now - new Date(t).getTime();
  if (Number.isNaN(ms)) return '—';
  return dur(Math.abs(ms)) + (ms >= 0 ? ' ago' : ' from now');
}

// until is how long until a time.
export function until(t, now = Date.now()) {
  if (!t) return '—';
  const ms = new Date(t).getTime() - now;
  if (Number.isNaN(ms)) return '—';
  return ms >= 0 ? 'in ' + dur(ms) : dur(-ms) + ' ago';
}

// dur is a duration in ms as its largest unit or two.
export function dur(ms) {
  const s = Math.floor(ms / 1000);
  if (s < 60) return s + 's';
  const m = Math.floor(s / 60);
  if (m < 60) return m + 'm' + (s % 60 && m < 10 ? ' ' + (s % 60) + 's' : '');
  const h = Math.floor(m / 60);
  if (h < 24) return h + 'h' + (m % 60 ? ' ' + (m % 60) + 'm' : '');
  const d = Math.floor(h / 24);
  return d + 'd' + (h % 24 ? ' ' + (h % 24) + 'h' : '');
}

// zulu is a time in UTC to the millisecond: 2026-12-02T23:48:44.123Z.
export function zulu(t) {
  if (!t) return '—';
  const d = new Date(t);
  return Number.isNaN(d.getTime()) ? '—' : d.toISOString();
}

export function fmtDate(t) {
  if (!t) return '—';
  const d = new Date(t);
  if (Number.isNaN(d.getTime())) return '—';
  return d.toLocaleString(undefined, { year: 'numeric', month: 'short', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit' });
}

export function fmtBytes(n) {
  if (n == null || n === '') return '—';
  n = Number(n);
  const u = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return (n >= 10 || i === 0 ? Math.round(n) : n.toFixed(1)) + ' ' + u[i];
}

// quantity parses a Kubernetes quantity into bytes (or units).
export function quantity(q) {
  if (q == null || q === '') return null;
  const m = String(q).match(/^([0-9.]+)\s*([KMGTPE]i?|[mk]?)$/);
  if (!m) return null;
  const mult = { '': 1, m: 1e-3, k: 1e3, K: 1e3, M: 1e6, G: 1e9, T: 1e12, P: 1e15, E: 1e18,
    Ki: 1024, Mi: 1024 ** 2, Gi: 1024 ** 3, Ti: 1024 ** 4, Pi: 1024 ** 5, Ei: 1024 ** 6 };
  return parseFloat(m[1]) * (mult[m[2]] || 1);
}

// shortImage drops a digest's tail and a registry's docker.io prefix.
export function shortImage(img) {
  if (!img) return '';
  let s = img.replace(/^docker\.io\/(library\/)?/, '');
  const at = s.indexOf('@sha256:');
  if (at >= 0) s = s.slice(0, at) + '@' + s.slice(at + 8, at + 8 + 12);
  return s;
}

// toYAML writes a JSON value as YAML, for reading (block style, strings
// quoted where YAML would read them as something else).
export function toYAML(v) {
  return yamlLines(v).map(yamlLineText).join('\n');
}

export function yamlLineText(l) {
  return '  '.repeat(l.indent) + l.toks.map((t) => t[1]).join('');
}

// yamlLines writes a JSON value as the lines of toYAML, for showing: each
// line has its indent (in steps of two spaces) and its tokens, [class,
// text], with class k (a key), p (punctuation), s (a string), n (a number),
// b (true, false, null), e ({} or []) or '' (a space). A line that opens a
// map, a list, a list's item or a block of text carries fold: {id, kind, n,
// depth}, its id the value's path (so that it stays when the value is read
// again), and every line lists in anc the folds it sits in.
export function yamlLines(root) {
  const out = [];
  const push = (indent, toks, anc, fold) => {
    const l = { indent, toks, anc };
    if (fold) l.fold = fold;
    out.push(l);
    return l;
  };
  const mkFold = (kind, v, anc, path) => ({ id: path.join('\u0000'), kind, depth: anc.length,
    n: kind === 'text' ? v.replace(/\n$/, '').split('\n').length : kind === 'list' ? v.length : Object.keys(v).length });

  // value ends the line toks with x, or opens a fold for x's lines below it.
  const value = (x, toks, indent, anc, lead, path) => {
    const lineIndent = lead ? lead.indent : indent;
    const lineAnc = lead ? lead.anc : anc;
    if (isObj(x) && Object.keys(x).length || Array.isArray(x) && x.length) {
      const kind = Array.isArray(x) ? 'list' : 'map';
      const fold = lead ? null : mkFold(kind, x, anc, path);
      push(lineIndent, toks, lineAnc, lead ? lead.fold : fold);
      const inner = fold ? [...anc, fold.id] : anc;
      block(x, kind === 'list' ? indent : indent + 1, inner, null, path);
      return;
    }
    if (typeof x === 'string' && x.includes('\n')) {
      const fold = lead ? null : mkFold('text', x, anc, path);
      push(lineIndent, [...toks, ['', ' '], ['p', '|']], lineAnc, lead ? lead.fold : fold);
      const inner = fold ? [...anc, fold.id] : anc;
      for (const t of x.replace(/\n$/, '').split('\n')) push(indent + 1, [['s', t]], inner);
      return;
    }
    push(lineIndent, [...toks, ['', ' '], scalarTok(x)], lineAnc, lead && lead.fold);
  };

  // block writes a non-empty map or list; lead, for a map that is a list's
  // item, is the item's line ("- "), which its first key goes on.
  const block = (v, indent, anc, lead, path) => {
    if (!Array.isArray(v)) {
      Object.keys(v).forEach((k, i) => {
        const l = i === 0 ? lead : null;
        value(v[k], [...(l ? l.toks : []), ['k', scalar(k)], ['p', ':']], indent, anc, l, [...path, k]);
      });
      return;
    }
    v.forEach((x, i) => {
      const at = [...path, String(i)];
      if (isObj(x) && Object.keys(x).length) {
        const fold = mkFold('item', x, anc, at);
        block(x, indent + 1, [...anc, fold.id], { indent, toks: [['p', '- ']], anc, fold }, at);
      } else if (Array.isArray(x) && x.length) {
        const fold = mkFold('list', x, anc, at);
        push(indent, [['p', '-']], anc, fold);
        block(x, indent + 1, [...anc, fold.id], null, at);
      } else if (typeof x === 'string' && x.includes('\n')) {
        const fold = mkFold('text', x, anc, at);
        push(indent, [['p', '-'], ['', ' '], ['p', '|']], anc, fold);
        for (const t of x.replace(/\n$/, '').split('\n')) push(indent + 1, [['s', t]], [...anc, fold.id]);
      } else {
        push(indent, [['p', '-'], ['', ' '], scalarTok(x)], anc);
      }
    });
  };

  if (isObj(root) && Object.keys(root).length || Array.isArray(root) && root.length) block(root, 0, [], null, []);
  else if (typeof root === 'string' && root.includes('\n')) {
    push(0, [['p', '|']], []);
    for (const t of root.replace(/\n$/, '').split('\n')) push(0, [['s', t]], []);
  } else push(0, [scalarTok(root)], []);
  return out;
}

function scalarTok(v) {
  if (v === null || v === undefined) return ['b', 'null'];
  if (Array.isArray(v)) return ['e', '[]'];
  if (isObj(v) || (v && typeof v === 'object')) return ['e', '{}'];
  if (typeof v === 'boolean') return ['b', String(v)];
  if (typeof v === 'number') return ['n', String(v)];
  return ['s', scalar(v)];
}

function isObj(v) { return v && typeof v === 'object' && !Array.isArray(v); }

function scalar(v) {
  if (typeof v !== 'string') return String(v);
  if (v === '' || /^[\s]|[\s]$|^[-?:,[\]{}#&*!|>'"%@`]|: | #|^(true|false|null|yes|no|on|off|~)$|^[0-9.+-]/i.test(v)) {
    return JSON.stringify(v);
  }
  return v;
}
