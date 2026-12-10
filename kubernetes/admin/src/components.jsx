// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Icon } from './Icon.jsx';
import { ago, fmtDate, yamlLineText, yamlLines } from './format.js';
import { kube } from './api.js';
import { useNewVersion } from './update.js';

export function BrandMark({ size = 26 }) {
  return (
    <svg className="brand-mark" viewBox="0 0 100 100" width={size} height={size} aria-hidden="true">
      <polyline className="brand-run" points="10,46 10,27 50,4 90,27 50,50 10,27" />
      <polyline className="brand-os" points="90,54 90,73 50,96 10,73" />
      <polyline className="brand-os" points="50,64 50,96" />
    </svg>
  );
}

// useNow re-renders every intervalMs, for relative times.
export function useNow(intervalMs = 1000) {
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), intervalMs);
    return () => clearInterval(t);
  }, [intervalMs]);
  return now;
}

// usePoll runs load at once and every ms while the page is visible, and
// returns when it last succeeded and a function to run it now.
export function usePoll(load, ms) {
  const [lastOk, setLastOk] = useState(0);
  const ref = useRef(load);
  ref.current = load;
  const run = useCallback(async () => {
    try {
      const ok = await ref.current();
      if (ok !== false) setLastOk(Date.now());
    } catch {
      // the load reports its own error
    }
  }, []);
  useEffect(() => {
    let alive = true;
    let t;
    const tick = async () => {
      if (!alive) return;
      if (document.visibilityState !== 'hidden') await run();
      if (alive) t = setTimeout(tick, ms);
    };
    tick();
    return () => { alive = false; clearTimeout(t); };
  }, [run, ms]);
  return [lastOk, run];
}

// useCan asks once whether the person may do verb on a resource.
export function useCan(verb, resource, ns, group, sub, name = '') {
  const [allowed, setAllowed] = useState(null);
  useEffect(() => {
    let alive = true;
    setAllowed(null);
    kube.can(verb, resource, ns, group, sub, name).then((a) => alive && setAllowed(a)).catch(() => alive && setAllowed(false));
    return () => { alive = false; };
  }, [verb, resource, ns, group, sub, name]);
  return allowed;
}

export function useTheme() {
  const [theme, setTheme] = useState(() => document.documentElement.dataset.theme || 'dark');
  const toggle = () => {
    const t = theme === 'dark' ? 'light' : 'dark';
    document.documentElement.dataset.theme = t;
    try { localStorage.setItem('feos-admin-theme', t); } catch { /* none */ }
    setTheme(t);
  };
  return [theme, toggle];
}

// The phases of a sandbox, each as a tone.
export const PHASE_TONE = {
  Running: 'ok', Pending: 'busy', Paused: 'idle', Hibernated: 'sleep', Expired: 'off', Failed: 'bad', Lost: 'bad',
};

export function Dot({ tone = 'off', title }) {
  return <span className={'dot dot-' + tone} title={title} />;
}

export function Phase({ phase }) {
  const p = phase || 'Pending';
  return <span className={'phase phase-' + (PHASE_TONE[p] || 'off')}><Dot tone={PHASE_TONE[p] || 'off'} />{p}</span>;
}

export function Ago({ t, now }) {
  if (!t) return <span className="muted">—</span>;
  return <span title={fmtDate(t)}>{ago(t, now)}</span>;
}

export function ErrBox({ err, onClose }) {
  if (!err) return null;
  return (
    <div className="errbox" role="alert">
      <Icon name="alert" size={15} />
      <span>{String(err)}</span>
      {onClose && <button className="ghost icon-btn" onClick={onClose} title="Dismiss"><Icon name="x" size={14} /></button>}
    </div>
  );
}

// LiveBadge says that a page polls and how fresh its data is.
export function LiveBadge({ lastOk, now }) {
  const stale = lastOk && now - lastOk > 20000;
  return (
    <span className={'live' + (stale ? ' stale' : '')} title={lastOk ? 'updated ' + ago(lastOk, now) : 'loading'}>
      <span className="live-dot" /> {stale ? 'stale' : 'live'}
    </span>
  );
}

// ArmButton asks for a second click before it acts.
export function ArmButton({ onClick, children, armedText = 'Click to confirm', className = 'danger', disabled, title }) {
  const [armed, setArmed] = useState(false);
  useEffect(() => {
    if (!armed) return undefined;
    const t = setTimeout(() => setArmed(false), 4000);
    return () => clearTimeout(t);
  }, [armed]);
  return (
    <button className={className + (armed ? ' armed' : '')} disabled={disabled} title={title}
      onClick={(e) => { e.stopPropagation(); if (armed) { setArmed(false); onClick(); } else setArmed(true); }}>
      {armed ? armedText : children}
    </button>
  );
}

export function CopyBtn({ text, title = 'Copy' }) {
  const [done, setDone] = useState(false);
  return (
    <button className="ghost icon-btn" title={title} onClick={async (e) => {
      e.stopPropagation();
      try { await navigator.clipboard.writeText(text); setDone(true); setTimeout(() => setDone(false), 1200); } catch { /* none */ }
    }}><Icon name={done ? 'check' : 'copy'} size={13} /></button>
  );
}

export function PageHead({ title, sub, state, actions, children }) {
  return (
    <div className="page-head">
      <div className="page-title">
        <h1>{title}</h1>
        {state}
        <span className="spacer" />
        {actions}
      </div>
      {sub && <div className="page-sub">{sub}</div>}
      {children}
    </div>
  );
}

export function Fact({ n, children, className = '' }) {
  return <span className={'fact ' + className}><b>{n}</b> {children}</span>;
}

export function Tabs({ tabs, active, onSelect }) {
  return (
    <div className="tabs" role="tablist">
      {tabs.map((t) => (
        <button key={t.key} role="tab" aria-selected={active === t.key} className={'tab' + (active === t.key ? ' on' : '')}
          onClick={() => onSelect(t.key)}>
          {t.icon && <Icon name={t.icon} size={14} />} {t.label}
          {t.badge != null && <span className="tab-badge">{t.badge}</span>}
        </button>
      ))}
    </div>
  );
}

// KV is a definition list of facts.
export function KV({ rows }) {
  return (
    <dl className="kv">
      {rows.filter(Boolean).map(([k, v]) => (
        <React.Fragment key={k}>
          <dt>{k}</dt>
          <dd>{v == null || v === '' ? <span className="muted">—</span> : v}</dd>
        </React.Fragment>
      ))}
    </dl>
  );
}

export function Empty({ icon = 'inbox', title, children }) {
  return (
    <div className="empty">
      <Icon name={icon} size={28} />
      <div className="empty-title">{title}</div>
      {children && <div className="muted small">{children}</div>}
    </div>
  );
}

// PickNamespace stands for a view of one namespace's objects while the
// switcher is on all namespaces.
export function PickNamespace({ title }) {
  return (
    <div className="page">
      <PageHead title={title} />
      <Empty icon="building" title="Choose a namespace">{title} belong to a namespace: pick one in the switcher above.</Empty>
    </div>
  );
}

// Link is an anchor that navigates in the app.
export function Link({ to, navigate, children, className, title }) {
  return (
    <a href={to} className={className} title={title} onClick={(e) => {
      if (e.metaKey || e.ctrlKey || e.shiftKey || e.button !== 0) return;
      e.preventDefault();
      e.stopPropagation();
      navigate(to);
    }}>{children}</a>
  );
}

export function Conditions({ conditions, now }) {
  if (!conditions || conditions.length === 0) return <p className="muted small">No conditions.</p>;
  return (
    <table className="table compact">
      <thead><tr><th>Type</th><th>Status</th><th>Reason</th><th>Message</th><th>Since</th></tr></thead>
      <tbody>
        {conditions.map((c) => (
          <tr key={c.type}>
            <td className="mono">{c.type}</td>
            <td><Dot tone={c.status === 'True' ? 'ok' : c.status === 'False' ? 'bad' : 'off'} /> {c.status}</td>
            <td className="mono small">{c.reason}</td>
            <td className="small">{c.message || <span className="muted">—</span>}</td>
            <td className="small nowrap"><Ago t={c.lastTransitionTime} now={now} /></td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

const FOLD_WORDS = { map: ['key', 'keys'], item: ['key', 'keys'], list: ['item', 'items'], text: ['line', 'lines'] };

// YamlView shows a JSON value as YAML, coloured, its maps, lists and blocks
// of text folding at the chevron in the gutter. The folds stay as they are
// when the value is read again (they are kept by the value's paths); Copy
// takes the whole text, folded or not.
export function YamlView({ value, note, className = '' }) {
  const lines = useMemo(() => yamlLines(value), [value]);
  const text = useMemo(() => lines.map(yamlLineText).join('\n'), [lines]);
  const [folded, setFolded] = useState(() => new Set());
  const anyFold = lines.some((l) => l.fold);
  const toggle = (id) => setFolded((f) => {
    const n = new Set(f);
    if (n.has(id)) n.delete(id); else n.add(id);
    return n;
  });
  const top = Math.min(...lines.filter((l) => l.fold).map((l) => l.fold.depth));
  return (
    <section className={'pane yaml-pane ' + className}>
      <div className="pane-toolbar">
        {note && <span className="muted small">{note}</span>}
        <span className="spacer" />
        {anyFold && <>
          <button type="button" className="ghost small" onClick={() => setFolded(new Set())} title="Unfold everything">
            <Icon name="chevronDown" size={13} /> Expand all</button>
          <button type="button" className="ghost small" title="Fold down to the top level"
            onClick={() => setFolded(new Set(lines.filter((l) => l.fold && l.fold.depth === top).map((l) => l.fold.id)))}>
            <Icon name="chevronRight" size={13} /> Collapse all</button>
        </>}
        <CopyBtn text={text} title="Copy YAML" />
      </div>
      <div className="code yaml" role="tree">
        {lines.map((l, i) => {
          if (l.anc.some((id) => folded.has(id))) return null;
          const closed = l.fold && folded.has(l.fold.id);
          const dash = l.toks[0] && l.toks[0][0] === 'p' && l.toks[0][1].startsWith('-') ? 2 : 0;
          const hang = l.indent * 2 + dash + 2;
          return (
            <div key={i} className={'yl' + (l.fold ? ' foldable' : '')} role="treeitem"
              aria-expanded={l.fold ? !closed : undefined}>
              <span className="yl-gut">
                {l.fold && <button type="button" className="yl-fold" tabIndex={-1}
                  aria-label={closed ? 'Expand' : 'Collapse'} onClick={() => toggle(l.fold.id)}>
                  <Icon name={closed ? 'chevronRight' : 'chevronDown'} size={12} /></button>}
              </span>
              <span className="yl-text" style={{ paddingLeft: hang + 'ch', textIndent: -hang + 'ch' }}>
                {'  '.repeat(l.indent)}
                {l.toks.map(([c, t], j) => c ? <span key={j} className={'y-' + c}>{t}</span> : t)}
                {closed && <button type="button" className="yl-more" onClick={() => toggle(l.fold.id)}
                  title="Expand">{' '}{l.fold.n} {FOLD_WORDS[l.fold.kind][l.fold.n === 1 ? 0 : 1]}</button>}
              </span>
            </div>
          );
        })}
      </div>
    </section>
  );
}

const LATER = 30 * 60_000; // ms that Later hides the note about a new version

// UpdateNote says, at the foot of every page, that the server has a newer
// UI than this page runs, with a button that loads it. Later hides it for
// half an hour.
export function UpdateNote() {
  const fresh = useNewVersion();
  const [hidden, setHidden] = useState(false);
  useEffect(() => {
    if (!hidden) return undefined;
    const t = setTimeout(() => setHidden(false), LATER);
    return () => clearTimeout(t);
  }, [hidden]);
  if (!fresh || hidden) return null;
  return (
    <div className="update-note" role="status" aria-live="polite">
      <Icon name="refresh" size={16} />
      <div className="update-text">
        <b>A new version of the admin UI is out.</b>
        <span className="muted small">Reload the page to use it.</span>
      </div>
      <button type="button" className="primary small" onClick={() => location.reload()}>
        <Icon name="refresh" size={13} /> Reload</button>
      <button type="button" className="ghost icon-btn" title="Later" aria-label="Later" onClick={() => setHidden(true)}>
        <Icon name="x" size={14} /></button>
    </div>
  );
}
