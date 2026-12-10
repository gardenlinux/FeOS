// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { SELF, core, kube, res, sandboxAPI } from '../api.js';
import { serviceAccountOf } from '../access.js';
import { Icon } from '../Icon.jsx';
import {
  Ago, ArmButton, Conditions, CopyBtn, Empty, ErrBox, KV, LiveBadge, Link, PageHead, Phase, Tabs, useCan, useNow, usePoll, YamlView,
} from '../components.jsx';
import { ago, fmtDate, until, zulu } from '../format.js';
import { explorerPath, nodePath, nsPath, sandboxPath } from '../routes.js';
import { callParts, egressWords, idleWords, params, phaseOf, problem, sizeWords } from '../sandboxes.js';
import { useServiceAccounts } from './Sandboxes.jsx';
import { Timeline } from './Timeline.jsx';
import { eventCount, eventTime } from '../timeline.js';

const TABS = [
  { key: 'overview', label: 'Overview', icon: 'dashboard' },
  { key: 'console', label: 'Console', icon: 'terminal' },
  { key: 'files', label: 'Files', icon: 'folder' },
  { key: 'events', label: 'Events', icon: 'history' },
  { key: 'yaml', label: 'YAML', icon: 'file' },
];

// isCall: the event of one call, of which a sandbox may have many.
const isCall = (e) => e.reason === 'ToolCall';

// REASON_ICONS mark the reasons of a sandbox's life; others get one by
// their type.
const REASON_ICONS = {
  // the phases (Running says how: started, resumed or restored)
  Pending: 'refresh', Running: 'play', Paused: 'pause', Hibernated: 'moon', Expired: 'history',
  // the operations between them, which begin with their own event
  Starting: 'play', Restoring: 'undo', Resuming: 'play', Pausing: 'pause', Hibernating: 'moon',
  // what happened between them
  ToolCall: 'terminal', ToolCallsDropped: 'alert',
  // Warnings
  Failed: 'alert', Lost: 'alert', CreateFailed: 'alert', PauseFailed: 'pause', ResumeFailed: 'play',
  HibernateFailed: 'moon', RestoreFailed: 'undo',
};

// useSandboxEvents are the Kubernetes Events of a sandbox, newest first:
// those of its kind and name whose UID is this sandbox's, so that a
// deleted sandbox of the same name does not show.
function useSandboxEvents(ns, name, uid) {
  const [events, setEvents] = useState(null);
  const [err, setErr] = useState('');
  const load = useCallback(async () => {
    try {
      const fs = `involvedObject.kind=Sandbox,involvedObject.name=${name}`;
      const l = await kube.list(core('events', ns) + '?fieldSelector=' + encodeURIComponent(fs));
      setEvents(l.filter((e) => !uid || !e.involvedObject.uid || e.involvedObject.uid === uid)
        .sort((a, b) => new Date(eventTime(b)) - new Date(eventTime(a))));
      setErr('');
    } catch (e) {
      setErr(e.status === 403 ? 'Your user may not list the events of this namespace.' : e.message);
      return false;
    }
    return true;
  }, [ns, name, uid]);
  usePoll(load, 5000);
  return [events, err];
}

// SandboxPage is one sandbox: what it is and where, a console and its
// files through the sandbox API, and its object.
export function SandboxPage({ ns, name, tab, navigate, session }) {
  const [s, setS] = useState(null);
  const [err, setErr] = useState('');
  const [gone, setGone] = useState(false);
  const now = useNow(1000);
  const canDelete = useCan('delete', 'sandboxes', ns);
  // The service account calls go as, shared by the console and the files.
  const [sa, setSa] = useState('');

  const load = useCallback(async () => {
    try {
      setS(await kube.get(res('sandboxes', ns, name)));
      setErr('');
    } catch (e) {
      if (e.status === 404) setGone(true);
      setErr(e.message);
      return false;
    }
    return true;
  }, [ns, name]);
  const [lastOk] = usePoll(load, 3000);

  const del = async () => {
    try {
      await kube.del(res('sandboxes', ns, name));
      navigate(nsPath(ns));
    } catch (e) {
      setErr(e.message);
    }
  };

  const back = <Link to={nsPath(ns)} navigate={navigate} className="button ghost"><Icon name="arrowLeft" size={14} /> Sandboxes</Link>;
  if (gone) {
    return <div className="page"><PageHead title={name} actions={back} />
      <Empty icon="box" title="No such sandbox">There is no sandbox <span className="mono">{name}</span> in {ns} (any more).</Empty></div>;
  }
  if (!s) return <div className="page"><PageHead title={name} actions={back} /><ErrBox err={err} />{!err && <p className="muted">Loading…</p>}</div>;

  const p = params(s);
  return (
    <div className="page">
      <SandboxBody s={s} ns={ns} name={name} tab={tab} navigate={navigate} session={session} now={now} lastOk={lastOk}
        canDelete={canDelete} del={del} back={back} err={err} sa={sa} setSa={setSa} p={p} />
    </div>
  );
}

function SandboxBody({ s, ns, name, tab, navigate, session, now, lastOk, canDelete, del, back, err, sa, setSa, p }) {
  const [events, eventsErr] = useSandboxEvents(ns, name, s.metadata.uid);
  const me = useMemo(() => serviceAccountOf(session && session.user), [session]);
  const warnings = (events || []).filter((e) => e.type === 'Warning').length;
  const tabs = TABS.map((t) => (t.key === 'events' && events && events.length ? { ...t, badge: warnings ? `${warnings} ⚠` : events.length } : t));
  return (
    <>
      <PageHead
        title={<><span className="muted mono small-title">{ns} /</span> <span className="mono">{name}</span></>}
        state={<><Phase phase={phaseOf(s)} /> <LiveBadge lastOk={lastOk} now={now} /></>}
        actions={<>
          {back}
          <a href={explorerPath(ns, name)} target="_blank" rel="noopener" className="button ghost"
            title="The sandbox API's routes and this sandbox's MCP endpoint, to read and try with a service account's token, in a new tab">
            <Icon name="plug" size={14} /> API explorer <Icon name="link" size={12} />
          </a>
          {canDelete !== false && <ArmButton className="danger" armedText="Delete it?" onClick={del}><Icon name="trash" size={14} /> Delete</ArmButton>}
        </>}
        sub={<span className="muted">{p.image} · {sizeWords(p)}</span>} />
      <ErrBox err={err} />
      {problem(s) && <div className="errbox"><Icon name="alert" size={15} /> {problem(s)}</div>}
      <Tabs tabs={tabs} active={tab} onSelect={(t) => navigate(sandboxPath(ns, name, t === 'overview' ? '' : t), { replace: true })} />
      {tab === 'overview' && <Overview s={s} now={now} navigate={navigate} session={session}
        events={events} onEvents={() => navigate(sandboxPath(ns, name, 'events'), { replace: true })} />}
      {tab === 'events' && <EventsTab events={events} err={eventsErr} now={now} />}
      {tab === 'console' && <Console ns={ns} name={name} phase={phaseOf(s)} sa={sa} setSa={setSa} me={me} />}
      {tab === 'files' && <Files ns={ns} name={name} sa={sa} setSa={setSa} workdir={p.workdir} me={me} />}
      {tab === 'yaml' && <Yaml obj={s} />}
    </>
  );
}

// EventsTab is all events, the calls shown or not: on a time line, and
// as a list. An event picked on the one is marked on the other.
function EventsTab({ events, err, now }) {
  const [calls, setCalls] = useState(() => localStorage.getItem('feos-admin-event-calls') !== '0');
  const [sel, setSel] = useState(null);
  const n = (events || []).filter(isCall).length;
  const toggle = () => {
    localStorage.setItem('feos-admin-event-calls', calls ? '0' : '1');
    setCalls(!calls);
  };
  const pick = (uid) => {
    setSel(uid);
    if (uid) {
      requestAnimationFrame(() => {
        const el = document.querySelector(`[data-ev="${CSS.escape(uid)}"]`);
        if (el) el.scrollIntoView({ block: 'nearest', behavior: 'smooth' });
      });
    }
  };
  return (
    <>
      {events && events.length > 0 && <Timeline events={events} calls={calls} now={now} selected={sel} onSelect={pick} />}
      {n > 0 && (
        <div className="row ev-filter">
          <label className="check"><input type="checkbox" checked={calls} onChange={toggle} /> show the {n} tool call{n === 1 ? '' : 's'}</label>
        </div>
      )}
      <Events events={events && (calls ? events : events.filter((e) => !isCall(e)))} err={err} now={now} limit={500}
        selected={sel} onSelect={(uid) => setSel(uid === sel ? null : uid)} />
    </>
  );
}

function EventIcon({ e }) {
  const name = REASON_ICONS[e.reason] || (e.type === 'Warning' ? 'alert' : 'activity');
  return <span className={'ev-icon' + (e.type === 'Warning' ? ' warn' : '')}><Icon name={name} size={13} /></span>;
}

// Events is a sandbox's life as its Events tell it: start, pause,
// hibernation and its checkpoint, restore, the calls of each active
// phase, newest first.
function Events({ events, err, now, limit = 0, compact = false, selected = null, onSelect = null }) {
  if (err) return <ErrBox err={err} />;
  if (!events) return <p className="muted small pad">Loading…</p>;
  if (events.length === 0) return <Empty icon="history" title="No events">The cluster keeps events for an hour by default.</Empty>;
  const shown = limit ? events.slice(0, limit) : events;
  return (
    <section className={compact ? '' : 'pane'}>
      <ol className="events">
        {shown.map((e) => {
          const n = eventCount(e);
          const comp = e.reportingComponent || (e.source && e.source.component) || '';
          const call = isCall(e) ? callParts(e.message) : null;
          const msg = call ? call.rest : e.message;
          return (
            <li key={e.metadata.uid} data-ev={e.metadata.uid} onClick={onSelect ? () => onSelect(e.metadata.uid) : undefined}
              className={'event' + (e.type === 'Warning' ? ' warning' : '') + (isCall(e) ? ' call' : '')
                + (onSelect ? ' pickable' : '') + (selected === e.metadata.uid ? ' sel' : '')}>
              <EventIcon e={e} />
              <div className="ev-body">
                <div className="ev-head">
                  <b>{e.reason}</b>
                  {call && call.tool && <i className="ev-tool">{call.tool}</i>}
                  {n > 1 && <span className="chip" title={`seen ${n} times since ${zulu(e.firstTimestamp || e.eventTime)}`}>×{n}</span>}
                  {e.type === 'Warning' && <span className="chip warn">Warning</span>}
                  <span className="spacer" />
                  <span className="small muted nowrap mono" title={ago(eventTime(e), now)}>{zulu(eventTime(e))}</span>
                </div>
                {msg && <div className="ev-msg">{msg}</div>}
                {!compact && comp && <div className="small muted mono">{comp}{e.reportingInstance ? ' · ' + e.reportingInstance : ''}</div>}
              </div>
            </li>
          );
        })}
      </ol>
    </section>
  );
}

function Overview({ s, now, navigate, session, events, onEvents }) {
  const st = s.status || {};
  const p = params(s);
  const cp = st.checkpoint;
  const ep = st.endpoints || {};
  return (
    <div className="grid2">
      <section className="pane pad">
        <h3>Sandbox</h3>
        <KV rows={[
          ['Phase', <Phase phase={phaseOf(s)} />],
          ['Node', st.node && <Link to={nodePath(st.node)} navigate={navigate} className="mono">{st.node}</Link>],
          ['Pod', st.podID && <span className="mono small">{st.podID}</span>],
          ['Image', <span className="mono small break">{st.image || p.image}</span>],
          ['Size', sizeWords(p)],
          ['Workdir', p.workdir && <span className="mono">{p.workdir}</span>],
          ['Command', p.command && <span className="mono small">{p.command.join(' ')}</span>],
          ['Environment', p.env && p.env.length ? <span className="mono small">{p.env.map((e) => e.name).join(', ')}</span> : null],
          ['Pull secrets', p.imagePullSecrets && p.imagePullSecrets.length ? <span className="mono">{p.imagePullSecrets.map((x) => x.name).join(', ')}</span> : null],
          ['Created', <span title={fmtDate(s.metadata.creationTimestamp)}><Ago t={s.metadata.creationTimestamp} now={now} /></span>],
        ]} />
      </section>
      <section className="pane pad">
        <h3>Life</h3>
        <KV rows={[
          ['Last use', <Ago t={st.lastActiveTime} now={now} />],
          ['Idle', idleWords(p.idle)],
          ['Expires', st.expiresAt && <span title={fmtDate(st.expiresAt)}>{until(st.expiresAt, now)}</span>],
          ['Checkpoint', cp ? <span>epoch {cp.epoch || 0}{cp.memory ? ', with memory' : ', disk only'} · <Ago t={cp.time} now={now} /></span> : null],
          ['Checkpoint key', cp && <span className="mono small break">{cp.headKey}</span>],
          ['Object store', cp && cp.objectStore && <span className="mono small">{cp.objectStore}</span>],
          ['Incarnation', st.incarnation && <span className="mono small">{st.incarnation}</span>],
        ]} />
      </section>
      <section className="pane pad">
        <h3>Network</h3>
        <KV rows={[
          ['Egress', egressWords(p.egress)],
          ['Domains', p.egress && p.egress.domains && <span className="mono small">{p.egress.domains.join(', ')}</span>],
          ['Blocks', p.egress && p.egress.blocks && <span className="mono small">{p.egress.blocks.map((b) => b.cidr + (b.except ? ' except ' + b.except.join(', ') : '')).join('; ')}</span>],
          ['HTTP credentials', p.credentials && p.credentials.length ? p.credentials.map((b) => (
            <Link key={b} to={nsPath(s.metadata.namespace, 'credentials', b)} navigate={navigate} className="mono chip-link">{b}</Link>)) : null],
          ['Credentials version', st.credentialsVersion && <span className="mono small">{st.credentialsVersion}</span>],
        ]} />
      </section>
      <section className="pane pad">
        <h3>Endpoints</h3>
        <KV rows={[
          ['In the cluster', ep.cluster && <span className="mono small break">{ep.cluster} <CopyBtn text={ep.cluster} /></span>],
          ['Outside', ep.external && <span className="mono small break">{ep.external} <CopyBtn text={ep.external} /></span>],
          ['MCP', ep.cluster && <span className="mono small break">{ep.cluster}/mcp <CopyBtn text={ep.cluster + '/mcp'} /></span>],
        ]} />
        <div className="small muted">From your machine:</div>
        <pre className="code small">{`kubectl sandbox exec ${s.metadata.name} -n ${s.metadata.namespace} -- uname -a\nkubectl sandbox mcp ${s.metadata.name} -n ${s.metadata.namespace}`}</pre>
      </section>
      <section className="pane pad span2">
        <h3>Conditions</h3>
        <Conditions conditions={st.conditions} now={now} />
      </section>
      {events && events.length > 0 && (
        <section className="pane pad span2">
          <h3 className="row">Latest events<span className="spacer" /><button className="ghost small" onClick={onEvents}>All {events.length} <Icon name="arrowRight" size={12} /></button></h3>
          <Events events={events.filter((e) => !isCall(e))} now={now} limit={5} compact />
        </section>
      )}
    </div>
  );
}

// SaPicker chooses the service account that calls go as: one of the
// namespace, or the person's own when they signed in as one and may
// request its tokens. The sandbox API takes a service account's token,
// never a person's.
function SaPicker({ ns, sa, setSa, me }) {
  const sas = useServiceAccounts(ns);
  const canSelf = useCan('create', 'serviceaccounts', me ? me.namespace : '', '', 'token', me ? me.name : '');
  const self = me && canSelf;
  const theirs = sa && sa !== SELF ? sa : '';
  const canToken = useCan('create', 'serviceaccounts', ns, '', 'token', theirs);
  useEffect(() => {
    if (sa || !sas || (me && canSelf === null)) return;
    setSa(sas.includes('agent') ? 'agent' : self ? SELF : (sas.find((x) => x !== 'default') || sas[0] || ''));
  }, [sas, sa, setSa, me, canSelf, self]);
  const meName = me ? `${me.namespace}/${me.name}` : '';
  return (
    <label className="inline-field">
      <span className="muted small">as service account</span>
      {sas && (sas.length > 0 || self) ? (
        <select value={sa} onChange={(e) => setSa(e.target.value)} className="mono">
          {self && <option value={SELF}>yourself ({meName})</option>}
          {sas.map((x) => <option key={x} value={x}>{x}</option>)}
        </select>
      ) : <input className="mono" value={sa} onChange={(e) => setSa(e.target.value.trim())} placeholder="agent" size={14} />}
      {theirs && canToken === false && (
        <span className="small warn" title="The sandbox API takes a service account's token for its audience; the backend requests one with your credentials.">
          <Icon name="alert" size={12} /> your user may not request tokens of {theirs} (serviceaccounts/token)
        </span>)}
    </label>
  );
}

function Console({ ns, name, phase, sa, setSa, me }) {
  const [cmd, setCmd] = useState('');
  const [runs, setRuns] = useState([]);
  const [busy, setBusy] = useState(false);
  const [hist, setHist] = useState(-1);
  const out = useRef(null);
  useEffect(() => { if (out.current) out.current.scrollTop = out.current.scrollHeight; }, [runs]);

  const run = async (command) => {
    if (!command.trim() || !sa) return;
    setBusy(true);
    const start = Date.now();
    const entry = { id: start, command, pending: true };
    setRuns((r) => [...r, entry]);
    let done;
    try {
      const a = await sandboxAPI.exec(ns, name, sa, command);
      done = { ...entry, pending: false, exitCode: a.exitCode, output: a.output, truncated: a.truncated, ms: Date.now() - start };
    } catch (e) {
      done = { ...entry, pending: false, error: e.message, ms: Date.now() - start };
    }
    setRuns((r) => r.map((x) => (x.id === start ? done : x)));
    setBusy(false);
    setCmd('');
    setHist(-1);
  };
  const cmds = runs.map((r) => r.command);
  const onKey = (e) => {
    if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); run(cmd); }
    if (e.key === 'ArrowUp' && cmds.length && !cmd.includes('\n')) {
      e.preventDefault();
      const i = hist < 0 ? cmds.length - 1 : Math.max(0, hist - 1);
      setHist(i);
      setCmd(cmds[i]);
    }
    if (e.key === 'ArrowDown' && hist >= 0) {
      e.preventDefault();
      const i = hist + 1;
      if (i >= cmds.length) { setHist(-1); setCmd(''); } else { setHist(i); setCmd(cmds[i]); }
    }
  };
  const sleeping = phase === 'Paused' || phase === 'Hibernated';
  return (
    <section className="pane fill">
      <div className="pane-toolbar">
        <SaPicker ns={ns} sa={sa} setSa={setSa} me={me} />
        <span className="spacer" />
        {sleeping && <span className="small muted"><Icon name="moon" size={12} /> {phase}: the next command wakes it</span>}
        {runs.length > 0 && <button className="ghost small" onClick={() => setRuns([])}>Clear</button>}
      </div>
      <div className="console" ref={out}>
        {runs.length === 0 && <div className="muted small">Each command runs with <span className="mono">bash -c</span> in the sandbox,
          through the sandbox API, with a token of the service account above (it needs <span className="mono">sandboxes/exec</span>).
          Enter runs, Shift+Enter breaks the line, ↑ recalls.</div>}
        {runs.map((r) => (
          <div key={r.id} className="run">
            <div className="run-cmd"><span className="prompt">$</span> <span>{r.command}</span>
              {!r.pending && r.error == null && <span className={'exit ' + (r.exitCode === 0 ? 'ok' : 'bad')}>exit {r.exitCode} · {r.ms} ms</span>}
            </div>
            {r.pending && <div className="muted">running…</div>}
            {r.error && <div className="bad">{r.error}</div>}
            {r.output && <pre>{r.output}</pre>}
            {r.truncated && <div className="warn small">output truncated</div>}
          </div>
        ))}
      </div>
      <div className="console-input">
        <span className="prompt">$</span>
        <textarea rows={Math.min(6, cmd.split('\n').length)} value={cmd} onChange={(e) => setCmd(e.target.value)} onKeyDown={onKey}
          placeholder={sa ? 'uname -a' : 'choose a service account'} disabled={busy || !sa} spellCheck={false} autoFocus />
        <button className="primary" onClick={() => run(cmd)} disabled={busy || !cmd.trim() || !sa}><Icon name="play" size={13} /> Run</button>
      </div>
    </section>
  );
}

// Files browses the sandbox's files with the sandbox API's ls and read.
function Files({ ns, name, sa, setSa, workdir, me }) {
  const [path, setPath] = useState(workdir || '/');
  const [input, setInput] = useState(workdir || '/');
  const [listing, setListing] = useState(null);
  const [file, setFile] = useState(null);
  const [err, setErr] = useState('');
  const [busy, setBusy] = useState(false);

  const open = useCallback(async (p, asFile = false) => {
    if (!sa) return;
    setBusy(true);
    setErr('');
    try {
      // An entry without the slash of a directory may still be one: ls
      // does not follow a symbolic link (/lib → usr/lib), so it is opened
      // as a directory first, and read as a file when it is none.
      if (!asFile) {
        const a = await sandboxAPI.dir(ns, name, sa, p);
        if (a.exitCode === 0) {
          setListing({ path: p, text: a.output || '' });
          setFile(null);
          setPath(p);
          setInput(p);
          setBusy(false);
          return;
        }
      }
      const f = await sandboxAPI.read(ns, name, sa, p);
      setFile({ path: p, text: f.output || '', truncated: f.truncated, image: f.image });
      setInput(p);
    } catch (e) {
      setErr(e.message);
    } finally {
      setBusy(false);
    }
  }, [ns, name, sa]);
  useEffect(() => { if (sa) open(path); }, [sa]); // eslint-disable-line react-hooks/exhaustive-deps

  const entries = listing ? parseLs(listing.text) : [];
  const up = path === '/' ? null : path.replace(/\/[^/]+\/?$/, '') || '/';
  const join = (n) => (path.endsWith('/') ? path : path + '/') + n;
  return (
    <section className="pane fill">
      <div className="pane-toolbar">
        <SaPicker ns={ns} sa={sa} setSa={setSa} me={me} />
        <form className="path-form" onSubmit={(e) => { e.preventDefault(); open(input); }}>
          <input className="mono" value={input} onChange={(e) => setInput(e.target.value)} />
          <button className="ghost" disabled={busy || !sa}>Open</button>
          <button type="button" className="ghost" disabled={busy || !sa} onClick={() => open(input, true)}>Read file</button>
        </form>
      </div>
      <ErrBox err={err} />
      <div className="files">
        <div className="file-list">
          {up && <button className="file-entry" onClick={() => open(up)}><Icon name="arrowLeft" size={13} /> ..</button>}
          {entries.map((e) => (
            <button key={e.name} className={'file-entry' + (file && file.path === join(e.name) ? ' on' : '')}
              onClick={() => open(join(e.name))}>
              <Icon name={e.dir ? 'folder' : 'file'} size={13} /> <span className="mono">{e.name}</span>
              {e.size && <span className="muted small">{e.size}</span>}
            </button>
          ))}
          {listing && entries.length === 0 && <pre className="small">{listing.text || '(empty)'}</pre>}
        </div>
        <div className="file-view">
          {file ? (
            <>
              <div className="file-head mono small">{file.path} <CopyBtn text={file.text} title="Copy the content" /></div>
              {file.image
                ? <img alt={file.path} src={`data:${file.image.mediaType};base64,${file.image.data}`} />
                : <pre>{file.text}</pre>}
              {file.truncated && <div className="warn small">truncated</div>}
            </>
          ) : <div className="muted small pad">Choose a file.</div>}
        </div>
      </div>
    </section>
  );
}

// parseLs reads the sandbox API's ls output: one entry a line, a directory
// with a trailing slash, an optional size after the name.
export function parseLs(text) {
  const out = [];
  for (const raw of text.split('\n')) {
    const l = raw.trimEnd();
    if (!l || /^total\b/.test(l) || /^\(/.test(l)) continue;
    const m = l.match(/^(.*?)(\/)?(?:\s{2,}|\t)(.+)$/);
    let name = m ? m[1] : l;
    let dir = m ? !!m[2] : false;
    const size = m ? m[3] : '';
    if (!m && name.endsWith('/')) { dir = true; name = name.slice(0, -1); }
    name = name.trim();
    if (name && name !== '.' && name !== '..') out.push({ name, dir, size });
  }
  return out;
}

function Yaml({ obj }) {
  const clean = useMemo(() => {
    const c = JSON.parse(JSON.stringify(obj));
    if (c.metadata) delete c.metadata.managedFields;
    return c;
  }, [obj]);
  return <YamlView value={clean} note="The object as the API server has it (without managedFields)." />;
}

export { Yaml };
