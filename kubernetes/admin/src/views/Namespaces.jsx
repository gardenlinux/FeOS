// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import React, { useCallback, useMemo, useState } from 'react';
import { kube, res } from '../api.js';
import { Icon } from '../Icon.jsx';
import { Ago, Empty, ErrBox, Link, PageHead, Phase, useCan, useNow, usePoll } from '../components.jsx';
import { nsPath } from '../routes.js';
import { isSystem, useNamespaces } from '../namespaces.jsx';
import { NAME, PHASES, phaseCounts } from '../sandboxes.js';
import { AGENT_ROLES, createTenant } from '../access.js';

// Namespaces are the tenants: each one's sandboxes, templates, HTTP
// credentials and access. Who may create namespaces makes a tenant here: the
// namespace, its agent's service account with the sandbox roles, and the
// control plane's right to its Secrets.
export function Namespaces({ navigate }) {
  const nss = useNamespaces();
  const [sandboxes, setSandboxes] = useState(null);
  const [showSystem, setShowSystem] = useState(false);
  const [q, setQ] = useState('');
  const now = useNow(30000);
  const canCreate = useCan('create', 'namespaces', '', '');
  const load = useCallback(async () => {
    try { setSandboxes(await kube.list(res('sandboxes'))); } catch { setSandboxes(null); }
    return true;
  }, []);
  usePoll(load, 15000);

  const byNs = useMemo(() => {
    const m = {};
    for (const s of sandboxes || []) (m[s.metadata.namespace] = m[s.metadata.namespace] || []).push(s);
    return m;
  }, [sandboxes]);

  const rows = (nss.canList ? nss.listed : nss.names.map((name) => ({ name })))
    .filter((n) => showSystem || !isSystem(n.name) || byNs[n.name])
    .filter((n) => n.name.includes(q.trim()))
    .sort((a, b) => ((byNs[b.name] || []).length - (byNs[a.name] || []).length) || a.name.localeCompare(b.name));

  return (
    <div className="page">
      <PageHead title="Namespaces" sub="the tenants: each holds its sandboxes, templates, HTTP credentials and who may use them" />
      <ErrBox err={nss.err} />
      {canCreate && <NewTenant navigate={navigate} onDone={nss.reload} />}
      {nss.canList === false && (
        <div className="notice small">Your user may not list namespaces. These are the kubeconfig's and those you opened; open another with the switcher above.</div>
      )}
      <section className="pane">
        <div className="pane-toolbar">
          <div className="search"><Icon name="search" size={14} /><input placeholder="Filter…" value={q} onChange={(e) => setQ(e.target.value)} /></div>
          <span className="spacer" />
          {nss.canList && <label className="check small"><input type="checkbox" checked={showSystem} onChange={(e) => setShowSystem(e.target.checked)} /> system namespaces</label>}
        </div>
        {rows.length === 0 ? <Empty icon="building" title="No namespaces" /> : (
          <table className="table hover">
            <thead><tr><th>Namespace</th><th>Sandboxes</th><th>Phases</th><th>Created</th><th /></tr></thead>
            <tbody>
              {rows.map((n) => {
                const list = byNs[n.name] || [];
                const c = phaseCounts(list);
                return (
                  <tr key={n.name} onClick={() => { nss.remember(n.name); navigate(nsPath(n.name)); }}>
                    <td><span className="mono strong">{n.name}</span>
                      {n.name === nss.contextNs && <span className="chip">context</span>}
                      {n.labels && n.labels['sandbox.feos.neonephos.org/tenant'] && <span className="chip">tenant</span>}
                      {n.phase === 'Terminating' && <span className="chip warn">terminating</span>}</td>
                    <td>{sandboxes ? list.length : <span className="muted">—</span>}</td>
                    <td>{PHASES.filter((p) => c[p]).map((p) => <span key={p} className="phase-count"><Phase phase={p} /> {c[p]}</span>)}</td>
                    <td className="small">{n.created ? <Ago t={n.created} now={now} /> : <span className="muted">—</span>}</td>
                    <td className="actions nowrap">
                      <Link to={nsPath(n.name, 'access')} navigate={navigate} className="button ghost small"><Icon name="users" size={13} /> Access</Link>
                      {!nss.canList && n.name !== nss.contextNs && <button className="ghost small" onClick={(e) => { e.stopPropagation(); nss.forget(n.name); }}>Forget</button>}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}
      </section>
    </div>
  );
}

function NewTenant({ navigate, onDone }) {
  const [open, setOpen] = useState(false);
  const [name, setName] = useState('');
  const [agent, setAgent] = useState('agent');
  const [withAgent, setWithAgent] = useState(true);
  const [secrets, setSecrets] = useState(true);
  const [err, setErr] = useState('');
  const [busy, setBusy] = useState(false);
  if (!open) {
    return <div className="row"><button className="primary" onClick={() => setOpen(true)}><Icon name="plus" size={14} /> New namespace</button></div>;
  }
  const create = async (e) => {
    e.preventDefault();
    setBusy(true);
    setErr('');
    try {
      await createTenant(name, { agent: withAgent ? agent : '', secrets });
      onDone();
      navigate(nsPath(name, 'access'));
    } catch (e2) {
      setErr(e2.message);
    } finally {
      setBusy(false);
    }
  };
  const ok = NAME.test(name) && name.length <= 63 && (!withAgent || NAME.test(agent));
  return (
    <form className="pane pad" onSubmit={create}>
      <h3>New namespace</h3>
      <div className="form-row">
        <label className="field span2"><span>Name <em>required</em></span>
          <input autoFocus className="mono" value={name} onChange={(e) => setName(e.target.value.trim())} placeholder="team-a" /></label>
      </div>
      <label className="check"><input type="checkbox" checked={withAgent} onChange={(e) => setWithAgent(e.target.checked)} />
        a service account <input className="mono tiny" value={agent} onChange={(e) => setAgent(e.target.value.trim())} disabled={!withAgent} /> with the roles{' '}
        <span className="mono">{AGENT_ROLES.join(', ')}</span>: an agent's identity, to make sandboxes and work in them</label>
      <label className="check"><input type="checkbox" checked={secrets} onChange={(e) => setSecrets(e.target.checked)} />
        let the control plane read the namespace's Secrets (pull secrets, the Secrets of HTTP credentials)</label>
      <ErrBox err={err} />
      <div className="row"><span className="spacer" />
        <button type="button" className="ghost" onClick={() => setOpen(false)}>Cancel</button>
        <button className="primary" disabled={busy || !ok}><Icon name="check" size={14} /> {busy ? 'Creating…' : 'Create'}</button>
      </div>
    </form>
  );
}
