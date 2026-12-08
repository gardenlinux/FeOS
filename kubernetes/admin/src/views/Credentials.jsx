// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import React, { useCallback, useEffect, useMemo, useState } from 'react';
import { core, kube, res } from '../api.js';
import { Icon } from '../Icon.jsx';
import { Ago, ArmButton, Conditions, Dot, Empty, ErrBox, KV, Link, PageHead, useCan, useNow, usePoll } from '../components.jsx';
import { ALL, nsPath, sandboxPath } from '../routes.js';
import { NAME, params } from '../sandboxes.js';
import { b64, credentialToForm, emptyCredentialForm, formToCredential, refsOf, whereCalled } from '../secrets.js';
import { PickNamespace } from './Templates.jsx';
import { Yaml } from './SandboxPage.jsx';

// The HTTP credentials of a namespace (ADR 0070): an API and the Secret
// that admits to it, which sandboxes use without holding it. A
// credential's form names a key of a Secret, or takes a new value into
// the credential's own Secret; it never shows a value.
export function Credentials({ route, navigate }) {
  if (route.ns === ALL) return <PickNamespace title="HTTP credentials" />;
  if (route.name === 'new') return <CredentialEdit ns={route.ns} navigate={navigate} />;
  if (route.name && route.tab === 'edit') return <CredentialEditOf ns={route.ns} name={route.name} navigate={navigate} />;
  return <CredentialsOf ns={route.ns} sel={route.name} navigate={navigate} />;
}

// SecretRef is a Secret's key as a link to the Secret.
function SecretRef({ ns, r, navigate }) {
  return <><Link to={nsPath(ns, 'secrets', r.name)} navigate={navigate} className="mono">{r.name}</Link><span className="muted mono">/{r.key}</span></>;
}

function Auth({ ns, c, navigate }) {
  if (!c) return '—';
  const at = (r) => <SecretRef ns={ns} r={r} navigate={navigate} />;
  if (c.bearer) return <>bearer from {at(c.bearer)}</>;
  if (c.basic) return <>basic <span className="mono">{c.basic.user}</span>, password from {at(c.basic.passwordRef)}</>;
  if (c.headers) return c.headers.map((h, i) => <React.Fragment key={h.name}>{i > 0 && '; '}<span className="mono">{h.name}</span> from {at(h.secretRef)}</React.Fragment>);
  return '—';
}

function secretsOf(c) {
  return refsOf(c).map((r) => r.name);
}

function served(b) {
  const c = ((b.status && b.status.conditions) || [])[0];
  return c ? c.status === 'True' : null;
}

function CredentialsOf({ ns, sel, navigate }) {
  const [items, setItems] = useState(null);
  const [sandboxes, setSandboxes] = useState([]);
  const [secrets, setSecrets] = useState(null);
  const [err, setErr] = useState('');
  const now = useNow(10000);
  const canDelete = useCan('delete', 'httpcredentials', ns);
  const canCreate = useCan('create', 'httpcredentials', ns);
  const canUpdate = useCan('update', 'httpcredentials', ns);
  const load = useCallback(async () => {
    try {
      const [b, s] = await Promise.all([kube.list(res('httpcredentials', ns)), kube.list(res('sandboxes', ns)).catch(() => [])]);
      setItems(b);
      setSandboxes(s);
      setErr('');
      // Only the Secrets' names, to tell a missing one.
      kube.list(core('secrets', ns)).then((l) => setSecrets(new Set(l.map((x) => x.metadata.name)))).catch(() => setSecrets(null));
    } catch (e) {
      setErr(e.message);
      return false;
    }
    return true;
  }, [ns]);
  usePoll(load, 10000);
  const users = (n) => sandboxes.filter((s) => (params(s).credentials || []).includes(n));
  const del = async (n) => {
    try { await kube.del(res('httpcredentials', ns, n)); navigate(nsPath(ns, 'credentials')); load(); } catch (e) { setErr(e.message); }
  };
  const b = sel && items ? items.find((x) => x.metadata.name === sel) : null;
  return (
    <div className="page">
      <PageHead title="HTTP credentials" sub={<>in namespace <b className="mono">{ns}</b> · an API and the Secret that admits to it, which sandboxes use without holding it</>}
        actions={<Link to={nsPath(ns, 'credentials', 'new')} navigate={navigate} className={'button primary' + (canCreate === false ? ' disabled' : '')}>
          <Icon name="plus" size={14} /> New credential</Link>} />
      <ErrBox err={err} />
      {items && items.length === 0 && (
        <Empty icon="key" title="No HTTP credentials">
          An HTTP credential pairs an API with the Secret that admits to it: a sandbox calls the API and its node adds the secret on the way.
          The control plane reads the Secrets of a namespace that let it (Namespaces, or the role <span className="mono">feos-sandboxes-secret-reader</span> here).
          {canCreate !== false && <div className="row" style={{ justifyContent: 'center' }}>
            <Link to={nsPath(ns, 'credentials', 'new')} navigate={navigate} className="button primary"><Icon name="plus" size={14} /> New credential</Link></div>}
        </Empty>
      )}
      {items && items.length > 0 && (
        <section className="pane">
          <table className="table hover">
            <thead><tr><th>Name</th><th>Upstream</th><th>Paths</th><th>Auth</th><th>Served</th><th>Sandboxes</th><th>Age</th></tr></thead>
            <tbody>
              {items.map((x) => {
                const ok = served(x);
                const missing = secrets ? secretsOf(x.spec.auth).filter((n) => !secrets.has(n)) : [];
                return (
                  <tr key={x.metadata.name} className={sel === x.metadata.name ? 'on' : ''}
                    onClick={() => navigate(nsPath(ns, 'credentials', sel === x.metadata.name ? '' : x.metadata.name))}>
                    <td className="mono strong">{x.metadata.name}</td>
                    <td className="mono small">{x.spec.upstream}</td>
                    <td className="mono small">{(x.spec.paths || []).join(', ') || <span className="muted">every path</span>}</td>
                    <td className="small"><Auth ns={ns} c={x.spec.auth} navigate={navigate} />
                      {missing.length > 0 && <div className="bad small">Secret {missing.join(', ')} missing</div>}</td>
                    <td>{ok == null ? <span className="muted">—</span> : <><Dot tone={ok ? 'ok' : 'bad'} /> {ok ? 'yes' : 'no'}</>}</td>
                    <td>{users(x.metadata.name).length}</td>
                    <td className="small"><Ago t={x.metadata.creationTimestamp} now={now} /></td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </section>
      )}
      {b && (
        <div className="grid2">
          <section className="pane pad">
            <h3 className="row"><span className="mono">{b.metadata.name}</span><span className="spacer" />
              {canUpdate !== false && <Link to={nsPath(ns, 'credentials', b.metadata.name, 'edit')} navigate={navigate} className="button small"><Icon name="settings" size={13} /> Edit</Link>}
              {canDelete !== false && <ArmButton className="danger small" armedText="Delete it?" onClick={() => del(b.metadata.name)}><Icon name="trash" size={13} /> Delete</ArmButton>}
            </h3>
            <KV rows={[
              ['Upstream', <span className="mono">{b.spec.upstream}</span>],
              ['Mode', b.spec.mode || 'Name'],
              ['In a sandbox', <span className="mono">{whereCalled(b)}</span>],
              ['Paths', (b.spec.paths || []).join(', ') || 'every path'],
              ['Auth', <Auth ns={ns} c={b.spec.auth} navigate={navigate} />],
              ['Own CA', b.spec.caPEM ? 'yes' : 'no (WebPKI)'],
            ]} />
            <h3>Conditions</h3>
            <Conditions conditions={b.status && b.status.conditions} now={now} />
          </section>
          <section className="pane pad">
            <h3>Sandboxes that name it</h3>
            {users(b.metadata.name).length === 0 ? <p className="muted small">None.</p> : (
              <ul className="plain">{users(b.metadata.name).map((s) => (
                <li key={s.metadata.name}><Link to={sandboxPath(ns, s.metadata.name)} navigate={navigate} className="mono">{s.metadata.name}</Link>
                  {' '}<span className="muted small">{(s.status && s.status.phase) || 'Pending'}</span></li>))}
              </ul>
            )}
          </section>
          <div className="span2"><Yaml obj={b} /></div>
        </div>
      )}
    </div>
  );
}

function CredentialEditOf({ ns, name, navigate }) {
  const [b, setB] = useState(null);
  const [err, setErr] = useState('');
  useEffect(() => { kube.get(res('httpcredentials', ns, name)).then(setB).catch((e) => setErr(e.message)); }, [ns, name]);
  if (!b) return <div className="page"><ErrBox err={err} /></div>;
  return <CredentialEdit ns={ns} navigate={navigate} existing={b} />;
}

// putSecret writes values (key → text) into a Secret of the namespace:
// it makes the Secret, or sets the keys of the one there and keeps the
// others.
async function putSecret(ns, name, credential, values) {
  const data = Object.fromEntries(Object.entries(values).map(([k, v]) => [k, b64(v)]));
  let s;
  try {
    s = await kube.get(core('secrets', ns, name));
  } catch (e) {
    if (e.status !== 404) throw e;
    await kube.create(core('secrets', ns), {
      apiVersion: 'v1', kind: 'Secret', type: 'Opaque', data,
      metadata: { name, namespace: ns, annotations: { 'sandbox.feos.neonephos.org/credential-of': credential } },
    });
    return;
  }
  await kube.replace(core('secrets', ns, name), { ...s, data: { ...(s.data || {}), ...data }, stringData: undefined });
}

function CredentialEdit({ ns, navigate, existing }) {
  const [form, setForm] = useState(() => (existing ? credentialToForm(existing) : emptyCredentialForm()));
  const [secrets, setSecrets] = useState(null);
  const [err, setErr] = useState('');
  const [busy, setBusy] = useState(false);
  useEffect(() => { kube.list(core('secrets', ns)).then(setSecrets).catch(() => setSecrets([])); }, [ns]);
  const { spec, values, secret, errs } = useMemo(() => formToCredential(form), [form]);
  const set = (patch) => setForm({ ...form, ...patch });
  const save = async (e) => {
    e.preventDefault();
    setBusy(true);
    setErr('');
    try {
      if (Object.keys(values).length) await putSecret(ns, secret, form.name, values);
      if (existing) {
        await kube.replace(res('httpcredentials', ns, form.name), { ...existing, spec });
      } else {
        await kube.create(res('httpcredentials', ns), {
          apiVersion: 'sandbox.feos.neonephos.org/v1alpha1', kind: 'HTTPCredential', metadata: { name: form.name, namespace: ns }, spec,
        });
      }
      navigate(nsPath(ns, 'credentials', form.name), { replace: true });
    } catch (e2) {
      setErr(e2.message);
    } finally {
      setBusy(false);
    }
  };
  const host = (form.upstream.match(/^https:\/\/([^/:?#@]+)/) || [])[1] || 'the upstream';
  return (
    <div className="page narrow">
      <PageHead title={existing ? <>Edit credential <span className="mono">{form.name}</span></> : 'New HTTP credential'} sub={<>in namespace <b className="mono">{ns}</b></>}
        actions={<Link to={nsPath(ns, 'credentials', existing ? form.name : '')} navigate={navigate} className="button ghost"><Icon name="arrowLeft" size={14} /> Back</Link>} />
      <form className="pane pad" onSubmit={save} autoComplete="off">
        <div className="form-grid">
          <fieldset className="form-section">
            <legend>API</legend>
            <div className="form-row">
              {!existing && (
                <label className="field"><span>Name <em>required</em></span>
                  <input className="mono" value={form.name} onChange={(e) => set({ name: e.target.value.trim() })} placeholder="github" />
                  {form.name && !NAME.test(form.name) && <small className="bad">lower-case letters, digits and dashes</small>}
                </label>
              )}
              <label className={'field ' + (existing ? 'span4' : 'span2')}><span>Upstream <em>required</em></span>
                <input className="mono" value={form.upstream} onChange={(e) => set({ upstream: e.target.value.trim() })} placeholder="https://api.github.com" />
                <small>An origin over TLS, without a path.</small>
              </label>
              <div className="field span4"><span>How a sandbox reaches it</span>
                <div className="seg">
                  {[['Name', 'By its name'], ['Intercept', 'At its own address']].map(([v, l]) => (
                    <label key={v} className={form.mode === v ? 'on' : ''}>
                      <input type="radio" name="mode" checked={form.mode === v} onChange={() => set({ mode: v })} /> {l}
                    </label>
                  ))}
                </div>
                <small>{form.mode === 'Intercept'
                  ? <>The sandbox calls <span className="mono">https://{host}/…</span> as it would anyway; its node answers with a certificate of the sandbox's own CA, which its containers trust, and adds the credential. Port 443 only.</>
                  : <>The sandbox calls <span className="mono">http://{form.name || '<name>'}/…</span>; its node adds the credential and dials the upstream over TLS.</>}</small>
              </div>
              <label className="field span2"><span>Paths</span>
                <textarea className="mono" rows={2} value={form.paths} onChange={(e) => set({ paths: e.target.value })} placeholder={'/repos/team-a/\none prefix per line; empty: every path'} />
              </label>
              <label className="field span2"><span>CA of the upstream</span>
                <textarea className="mono" rows={2} value={form.caPEM} onChange={(e) => set({ caPEM: e.target.value })} placeholder="PEM; empty: the WebPKI's" />
              </label>
            </div>
          </fieldset>
          <fieldset className="form-section">
            <legend>Authentication</legend>
            <div className="form-row">
              <div className="field span4">
                <div className="seg">
                  {[['bearer', 'Bearer token'], ['headers', 'Headers'], ['basic', 'User and password']].map(([v, l]) => (
                    <label key={v} className={form.kind === v ? 'on' : ''}>
                      <input type="radio" name="kind" checked={form.kind === v} onChange={() => set({ kind: v })} /> {l}
                    </label>
                  ))}
                </div>
              </div>
              {form.kind === 'bearer' && (
                <div className="field span4"><span>Token</span>
                  <RefField r={form.bearer} onChange={(r) => set({ bearer: r })} secrets={secrets} own={form.name ? secret : ""} ownKey="token" />
                  <small>Sent as <span className="mono">Authorization: Bearer …</span></small>
                </div>
              )}
              {form.kind === 'basic' && <>
                <label className="field span4"><span>User</span>
                  <input className="mono" value={form.user} onChange={(e) => set({ user: e.target.value })} /></label>
                <div className="field span4"><span>Password</span>
                  <RefField r={form.password} onChange={(r) => set({ password: r })} secrets={secrets} own={form.name ? secret : ""} ownKey="password" /></div>
              </>}
              {form.kind === 'headers' && (
                <div className="field span4">
                  <div className="kv-rows">
                    {form.headers.map((h, i) => {
                      const put = (patch) => set({ headers: form.headers.map((x, j) => (j === i ? { ...x, ...patch } : x)) });
                      return (
                        <div key={i} className="kv-row">
                          <input className="mono" value={h.name} placeholder="X-API-Key" onChange={(e) => put({ name: e.target.value })} />
                          <RefField r={h.ref} onChange={(r) => put({ ref: r })} secrets={secrets} own={form.name ? secret : ""}
                            ownKey={(h.name.trim().toLowerCase().replace(/[^-._a-z0-9]/g, '-')) || 'header'} />
                          <button type="button" className="ghost icon-btn" title="Remove the header"
                            onClick={() => set({ headers: form.headers.filter((_, j) => j !== i) })}><Icon name="x" size={14} /></button>
                        </div>
                      );
                    })}
                    <div><button type="button" className="small" onClick={() => set({ headers: [...form.headers, { name: '', ref: { source: 'new', secret: '', key: '', value: '' } }] })}>
                      <Icon name="plus" size={12} /> Header</button></div>
                  </div>
                </div>
              )}
            </div>
          </fieldset>
        </div>
        {errs.length > 0 && (form.name || existing) && <ErrBox err={errs.join('; ')} />}
        <ErrBox err={err} onClose={() => setErr('')} />
        <div className="row"><span className="spacer" />
          <button className="primary" disabled={busy || errs.length > 0}>
            <Icon name="check" size={14} /> {busy ? 'Saving…' : existing ? 'Save' : 'Create credential'}
          </button>
        </div>
      </form>
    </div>
  );
}

// RefField is the secret part of an HTTP credential's auth: a new value,
// kept in the credential's own Secret, or a key of a Secret of the
// namespace.
function RefField({ r, onChange, secrets, own, ownKey }) {
  const picked = (secrets || []).find((s) => s.metadata.name === r.secret);
  const keys = picked ? Object.keys(picked.data || {}).sort() : [];
  return (
    <div className="ref">
      <div className="seg">
        {[['new', 'New value'], ['existing', 'From a Secret']].map(([v, l]) => (
          <label key={v} className={r.source === v ? 'on' : ''}>
            <input type="radio" checked={r.source === v} onChange={() => onChange({ ...r, source: v })} /> {l}
          </label>
        ))}
      </div>
      {r.source === 'new' ? <>
        <input className="mono" type="password" autoComplete="new-password" value={r.value} placeholder="the value"
          onChange={(e) => onChange({ ...r, value: e.target.value })} />
        <small>Kept in the Secret <span className="mono">{own || '<name>-auth'}</span>, key <span className="mono">{ownKey}</span>.</small>
      </> : (
        <div className="ref-pick">
          <select className="mono" value={r.secret} onChange={(e) => {
            const s = (secrets || []).find((x) => x.metadata.name === e.target.value);
            const ks = s ? Object.keys(s.data || {}) : [];
            onChange({ ...r, secret: e.target.value, key: ks.length === 1 ? ks[0] : '' });
          }}>
            <option value="">{secrets == null ? 'loading…' : 'a Secret…'}</option>
            {r.secret && !picked && secrets && <option value={r.secret}>{r.secret} (missing)</option>}
            {(secrets || []).map((s) => <option key={s.metadata.name} value={s.metadata.name}>{s.metadata.name}</option>)}
          </select>
          <select className="mono" value={r.key} onChange={(e) => onChange({ ...r, key: e.target.value })} disabled={!r.secret}>
            <option value="">a key…</option>
            {r.key && !keys.includes(r.key) && <option value={r.key}>{r.key} (missing)</option>}
            {keys.map((k) => <option key={k} value={k}>{k}</option>)}
          </select>
        </div>
      )}
    </div>
  );
}
