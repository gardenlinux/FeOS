// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import React, { useCallback, useEffect, useMemo, useState } from 'react';
import { core, kube, res } from '../api.js';
import { Icon } from '../Icon.jsx';
import { Ago, ArmButton, CopyBtn, Empty, ErrBox, KV, Link, PageHead, useCan, useNow, usePoll } from '../components.jsx';
import { ALL, nsPath, sandboxPath } from '../routes.js';
import { NAME } from '../sandboxes.js';
import { DOCKER_KEY, PULL, emptySecretForm, formToData, secretToForm, typeWords, unb64, usesOf } from '../secrets.js';
import { PickNamespace } from './Templates.jsx';

// The Secrets of a namespace: the pull secrets of its images and the
// Secrets of its HTTP credentials. A list has their keys, not their
// values; a value is read only when a person reveals it, and only if the
// person may get the Secret.
export function Secrets({ route, navigate }) {
  const ns = route.ns;
  if (ns === ALL) return <PickNamespace title="Secrets" />;
  if (route.name === 'new') return <SecretEdit ns={ns} navigate={navigate} />;
  if (route.name) return <SecretPage ns={ns} name={route.name} edit={route.tab === 'edit'} navigate={navigate} />;
  return <SecretList ns={ns} navigate={navigate} />;
}

// useUsers loads what may name a namespace's Secrets.
function useUsers(ns) {
  const [users, setUsers] = useState({ credentials: [], templates: [], sandboxes: [] });
  const load = useCallback(async () => {
    const opt = (p) => kube.list(p).catch(() => []);
    const [credentials, templates, sandboxes] = await Promise.all([
      opt(res('httpcredentials', ns)), opt(res('sandboxtemplates', ns)), opt(res('sandboxes', ns))]);
    setUsers({ credentials, templates, sandboxes });
  }, [ns]);
  return [users, load];
}

function UsedBy({ ns, uses, navigate, empty = '—' }) {
  const n = uses.credentials.length + uses.templates.length + uses.sandboxes.length;
  if (n === 0) return <span className="muted">{empty}</span>;
  return (
    <span onClick={(e) => e.stopPropagation()}>
      {uses.credentials.map((b) => <Link key={'b' + b} to={nsPath(ns, 'credentials', b)} navigate={navigate} className="chip chip-link"><Icon name="key" size={11} /> {b}</Link>)}
      {uses.templates.map((t) => <Link key={'t' + t} to={nsPath(ns, 'templates', t)} navigate={navigate} className="chip chip-link"><Icon name="layers" size={11} /> {t}</Link>)}
      {uses.sandboxes.length > 0 && <span className="chip"><Icon name="box" size={11} /> {uses.sandboxes.length} sandbox{uses.sandboxes.length > 1 ? 'es' : ''}</span>}
    </span>
  );
}

function SecretList({ ns, navigate }) {
  const [items, setItems] = useState(null);
  const [err, setErr] = useState('');
  const [users, loadUsers] = useUsers(ns);
  const now = useNow(10000);
  const canCreate = useCan('create', 'secrets', ns, '');
  const load = useCallback(async () => {
    try {
      const [s] = await Promise.all([kube.list(core('secrets', ns)), loadUsers()]);
      setItems(s.sort((a, b) => a.metadata.name.localeCompare(b.metadata.name)));
      setErr('');
    } catch (e) {
      setErr(e.message);
      return false;
    }
    return true;
  }, [ns, loadUsers]);
  usePoll(load, 10000);
  return (
    <div className="page">
      <PageHead title="Secrets" sub={<>in namespace <b className="mono">{ns}</b> · pull secrets and the secrets of HTTP credentials</>}
        actions={<Link to={nsPath(ns, 'secrets', 'new')} navigate={navigate} className={'button primary' + (canCreate === false ? ' disabled' : '')}>
          <Icon name="plus" size={14} /> New secret</Link>} />
      <ErrBox err={err} />
      {items && (items.length === 0 ? <Empty icon="lock" title="No Secrets">A Secret holds a pull secret of an image or the secret of an HTTP credential.</Empty> : (
        <section className="pane">
          <table className="table hover">
            <thead><tr><th>Name</th><th>Type</th><th>Keys</th><th>Used by</th><th>Age</th></tr></thead>
            <tbody>
              {items.map((s) => (
                <tr key={s.metadata.name} onClick={() => navigate(nsPath(ns, 'secrets', s.metadata.name))}>
                  <td className="mono strong">{s.metadata.name}</td>
                  <td className="small">{typeWords(s.type)}</td>
                  <td className="mono small">{Object.keys(s.data || {}).sort().join(', ') || <span className="muted">none</span>}</td>
                  <td className="small"><UsedBy ns={ns} uses={usesOf(s.metadata.name, users)} navigate={navigate} /></td>
                  <td className="small"><Ago t={s.metadata.creationTimestamp} now={now} /></td>
                </tr>
              ))}
            </tbody>
          </table>
        </section>
      ))}
    </div>
  );
}

// listed is one Secret as a list has it: its keys without their values.
async function listed(ns, name) {
  const l = await kube.list(core('secrets', ns) + '?fieldSelector=' + encodeURIComponent('metadata.name=' + name));
  if (l.length === 0) {
    const e = new Error(`no Secret ${name} in ${ns}`);
    e.status = 404;
    throw e;
  }
  return l[0];
}

function SecretPage({ ns, name, edit, navigate }) {
  const [s, setS] = useState(null);
  const [err, setErr] = useState('');
  const [users, loadUsers] = useUsers(ns);
  // shown are the values revealed, by key.
  const [shown, setShown] = useState({});
  const now = useNow(10000);
  const canGet = useCan('get', 'secrets', ns, '');
  const canUpdate = useCan('update', 'secrets', ns, '');
  const canDelete = useCan('delete', 'secrets', ns, '');
  const load = useCallback(async () => {
    try {
      const [x] = await Promise.all([listed(ns, name), loadUsers()]);
      setS(x);
      setErr('');
    } catch (e) {
      setErr(e.message);
    }
  }, [ns, name, loadUsers]);
  useEffect(() => { load(); }, [load]);
  if (edit && s) return <SecretEdit ns={ns} navigate={navigate} existing={s} />;
  const reveal = async (k) => {
    try {
      const full = await kube.get(core('secrets', ns, name));
      const v = unb64((full.data || {})[k]);
      setShown((x) => ({ ...x, [k]: k === DOCKER_KEY ? pretty(v) : v }));
    } catch (e) {
      setErr(e.message);
    }
  };
  const del = async () => {
    try { await kube.del(core('secrets', ns, name)); navigate(nsPath(ns, 'secrets')); } catch (e) { setErr(e.message); }
  };
  const uses = s ? usesOf(name, users) : null;
  const keys = s ? Object.keys(s.data || {}).sort() : [];
  return (
    <div className="page">
      <PageHead title={<><span className="muted mono small-title">{ns} /</span> <span className="mono">{name}</span></>}
        sub={s ? typeWords(s.type) : 'secret'}
        actions={<>
          <Link to={nsPath(ns, 'secrets')} navigate={navigate} className="button ghost"><Icon name="arrowLeft" size={14} /> Secrets</Link>
          {s && canUpdate !== false && <Link to={nsPath(ns, 'secrets', name, 'edit')} navigate={navigate} className="button"><Icon name="settings" size={14} /> Edit</Link>}
          {s && canDelete !== false && <ArmButton className="danger" armedText={uses && (uses.credentials.length || uses.templates.length || uses.sandboxes.length) ? 'In use. Delete it?' : 'Delete it?'} onClick={del}><Icon name="trash" size={14} /> Delete</ArmButton>}
        </>} />
      <ErrBox err={err} onClose={() => setErr('')} />
      {s && (
        <div className="grid2">
          <section className="pane">
            <div className="pane-toolbar"><h3>Keys</h3></div>
            {keys.length === 0 ? <p className="muted small pad-x">No keys.</p> : (
              <table className="table">
                <tbody>
                  {keys.map((k) => (
                    <tr key={k}>
                      <td className="mono strong nowrap">{k}</td>
                      <td className="wide">
                        {shown[k] == null
                          ? <span className="muted mono">••••••••</span>
                          : <pre className="code secret">{shown[k]}</pre>}
                      </td>
                      <td className="nowrap">
                        {shown[k] == null
                          ? canGet !== false && <button className="small" onClick={() => reveal(k)}><Icon name="search" size={12} /> Reveal</button>
                          : <><CopyBtn text={shown[k]} /> <button className="small ghost" onClick={() => setShown((x) => ({ ...x, [k]: null }))}>Hide</button></>}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
          </section>
          <section className="pane pad">
            <KV rows={[
              ['Type', <span className="mono">{s.type || 'Opaque'}</span>],
              ['Made', <Ago t={s.metadata.creationTimestamp} now={now} />],
              ['Used by', <UsedBy ns={ns} uses={uses} navigate={navigate} empty="nothing in this namespace" />],
            ]} />
            {uses.sandboxes.length > 0 && (
              <ul className="plain small">{uses.sandboxes.map((x) => (
                <li key={x}><Link to={sandboxPath(ns, x)} navigate={navigate} className="mono">{x}</Link></li>))}
              </ul>
            )}
            <p className="small muted">A changed value reaches the sandboxes whose HTTP credentials name it without a restart; a pull secret counts when an image is pulled.</p>
          </section>
        </div>
      )}
    </div>
  );
}

function pretty(json) {
  try { return JSON.stringify(JSON.parse(json), null, 2); } catch { return json; }
}

function SecretEdit({ ns, navigate, existing }) {
  const [form, setForm] = useState(() => (existing ? secretToForm(existing) : emptySecretForm()));
  const [err, setErr] = useState('');
  const [busy, setBusy] = useState(false);
  const pull = form.type === PULL;
  const had = useMemo(() => Object.fromEntries(Object.keys((existing && existing.data) || {}).map((k) => [k, 'x'])), [existing]);
  // The check runs over placeholders of the values a row keeps; save
  // takes them from the Secret itself.
  const { errs } = useMemo(() => formToData(form, had), [form, had]);
  const setRow = (i, patch) => setForm({ ...form, rows: form.rows.map((r, j) => (j === i ? { ...r, ...patch } : r)) });
  const save = async (e) => {
    e.preventDefault();
    setBusy(true);
    setErr('');
    try {
      if (existing) {
        const full = await kube.get(core('secrets', ns, form.name));
        const { data, errs: es } = formToData(form, full.data || {});
        if (es.length) throw new Error(es.join('; '));
        await kube.replace(core('secrets', ns, form.name), { ...full, data, stringData: undefined });
      } else {
        const { data } = formToData(form);
        await kube.create(core('secrets', ns), {
          apiVersion: 'v1', kind: 'Secret', metadata: { name: form.name, namespace: ns }, type: form.type, data,
        });
      }
      navigate(nsPath(ns, 'secrets', form.name), { replace: true });
    } catch (e2) {
      setErr(e2.message);
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="page narrow">
      <PageHead title={existing ? <>Edit secret <span className="mono">{form.name}</span></> : 'New secret'} sub={<>in namespace <b className="mono">{ns}</b></>}
        actions={<Link to={nsPath(ns, 'secrets', existing ? form.name : '')} navigate={navigate} className="button ghost"><Icon name="arrowLeft" size={14} /> Back</Link>} />
      <form className="pane pad" onSubmit={save} autoComplete="off">
        <div className="form-grid">
          <fieldset className="form-section">
            <legend>Secret</legend>
            <div className="form-row">
              {!existing && (
                <label className="field span2"><span>Name <em>required</em></span>
                  <input className="mono" value={form.name} onChange={(e) => setForm({ ...form, name: e.target.value.trim() })} placeholder="github-token" />
                  {form.name && !NAME.test(form.name) && <small className="bad">lower-case letters, digits and dashes</small>}
                </label>
              )}
              <div className="field span2"><span>Type</span>
                {existing ? <span className="mono">{form.type}</span> : (
                  <div className="seg">
                    {[['Opaque', 'Keys and values'], [PULL, 'Pull secret']].map(([v, l]) => (
                      <label key={v} className={form.type === v ? 'on' : ''}>
                        <input type="radio" name="type" checked={form.type === v} onChange={() => setForm({ ...form, type: v })} /> {l}
                      </label>
                    ))}
                  </div>
                )}
              </div>
            </div>
          </fieldset>
          {pull ? (
            <fieldset className="form-section">
              <legend>Registry</legend>
              <div className="form-row">
                <label className="field span4"><span>Registry</span>
                  <input className="mono" value={form.registry} onChange={(e) => setForm({ ...form, registry: e.target.value })} placeholder="ghcr.io" /></label>
                <label className="field span2"><span>User</span>
                  <input className="mono" value={form.username} onChange={(e) => setForm({ ...form, username: e.target.value })} /></label>
                <label className="field span2"><span>Password or token</span>
                  <input className="mono" type="password" autoComplete="new-password" value={form.password} onChange={(e) => setForm({ ...form, password: e.target.value })} /></label>
                {existing && <small className="field span4">Left empty, the pull secret stays as it is.</small>}
              </div>
            </fieldset>
          ) : (
            <fieldset className="form-section">
              <legend>Keys</legend>
              <div className="kv-rows">
                {form.rows.map((r, i) => (
                  <div key={i} className="kv-row">
                    <input className="mono" value={r.key} placeholder="key" onChange={(e) => setRow(i, { key: e.target.value })} />
                    {r.value == null ? (
                      <div className="kv-kept">
                        <span className="muted mono">•••••••• unchanged</span>
                        <button type="button" className="small" onClick={() => setRow(i, { value: '' })}>Replace</button>
                      </div>
                    ) : (
                      <textarea className="mono" rows={1} value={r.value} placeholder="value"
                        onChange={(e) => setRow(i, { value: e.target.value })} />
                    )}
                    <button type="button" className="ghost icon-btn" title="Remove the key"
                      onClick={() => setForm({ ...form, rows: form.rows.filter((_, j) => j !== i) })}><Icon name="x" size={14} /></button>
                  </div>
                ))}
                <div><button type="button" className="small" onClick={() => setForm({ ...form, rows: [...form.rows, { key: '', value: '', from: '' }] })}>
                  <Icon name="plus" size={12} /> Key</button></div>
              </div>
            </fieldset>
          )}
        </div>
        {errs.length > 0 && (form.name || existing) && <ErrBox err={errs.join('; ')} />}
        <ErrBox err={err} onClose={() => setErr('')} />
        <div className="row"><span className="spacer" />
          <button className="primary" disabled={busy || errs.length > 0}>
            <Icon name="check" size={14} /> {busy ? 'Saving…' : existing ? 'Save' : 'Create secret'}
          </button>
        </div>
      </form>
    </div>
  );
}
