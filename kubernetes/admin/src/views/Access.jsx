// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import React, { useCallback, useState } from 'react';
import { RBAC, core, issueKubeconfig, kube, rbac } from '../api.js';
import { Icon } from '../Icon.jsx';
import { Ago, ArmButton, CopyBtn, Empty, ErrBox, PageHead, useCan, useNow, usePoll } from '../components.jsx';
import { fmtDate, until } from '../format.js';
import { ALL } from '../routes.js';
import { NAME } from '../sandboxes.js';
import {
  AGENT_ROLES, CONTROL_PLANE, LIFETIMES, ROLES, SECRET_READER, createServiceAccount, grant, isSandboxRole, rolesOf, subjectIs,
} from '../access.js';
import { PickNamespace } from './Templates.jsx';

// Access is who may do what with a namespace's sandboxes: its service
// accounts (an agent's identity) with their roles and kubeconfigs, the
// role bindings of the sandboxes' roles to people and groups, and the
// control plane's right to the namespace's Secrets. What the person may
// change here is what RBAC lets them: Kubernetes refuses a binding of a
// role whose rights they do not hold themselves.
export function Access({ route, navigate }) {
  if (route.ns === ALL) return <PickNamespace title="Access" />;
  return <AccessOf ns={route.ns} navigate={navigate} />;
}

function AccessOf({ ns }) {
  const [sas, setSas] = useState(null);
  const [bindings, setBindings] = useState([]);
  const [err, setErr] = useState('');
  const [rbErr, setRbErr] = useState('');
  const now = useNow(10000);
  const canSa = useCan('create', 'serviceaccounts', ns, '');
  const canRb = useCan('create', 'rolebindings', ns, RBAC);
  const canToken = useCan('create', 'serviceaccounts', ns, '', 'token');

  const load = useCallback(async () => {
    try {
      setSas(await kube.list(core('serviceaccounts', ns)));
      setErr('');
    } catch (e) {
      setErr(e.message);
      return false;
    }
    try {
      setBindings((await kube.list(rbac(ns))).filter(isSandboxRole));
      setRbErr('');
    } catch (e) {
      setRbErr(e.status === 403 ? 'Your user may not list the role bindings of this namespace.' : e.message);
    }
    return true;
  }, [ns]);
  const [, reload] = usePoll(load, 15000);

  const act = async (fn) => {
    setErr('');
    try { await fn(); } catch (e) { setErr(e.message); }
    reload();
  };

  const people = bindings.flatMap((b) => (b.subjects || []).filter((s) => s.kind !== 'ServiceAccount' || s.namespace !== ns)
    .filter((s) => !(subjectIs(s, CONTROL_PLANE.kind, CONTROL_PLANE.name, CONTROL_PLANE.namespace)))
    .map((s) => ({ binding: b, subject: s })));
  const cpBinding = bindings.find((b) => b.roleRef.name === SECRET_READER &&
    (b.subjects || []).some((s) => subjectIs(s, CONTROL_PLANE.kind, CONTROL_PLANE.name, CONTROL_PLANE.namespace)));

  return (
    <div className="page">
      <PageHead title="Access" sub={<>to the sandboxes of namespace <b className="mono">{ns}</b></>} />
      <ErrBox err={err} onClose={() => setErr('')} />
      <section className="pane">
        <div className="pane-toolbar"><h3>Service accounts</h3><span className="spacer" />
          <span className="muted small">an agent's identity in the namespace: its token reaches the API server and the door</span></div>
        {canSa !== false && canRb !== false && <NewServiceAccount ns={ns} onDone={reload} />}
        {sas && (sas.length === 0 ? <Empty icon="users" title="No service accounts" /> : (
          <table className="table">
            <thead><tr><th>Name</th><th>Sandbox roles</th><th>Created</th><th /></tr></thead>
            <tbody>
              {sas.map((sa) => (
                <SaRow key={sa.metadata.name} ns={ns} sa={sa} now={now} canToken={canToken} canRb={canRb}
                  roles={rolesOf(bindings, 'ServiceAccount', sa.metadata.name, ns).filter((r) => r !== SECRET_READER)}
                  onGrant={(roles) => act(() => grant(ns, { kind: 'ServiceAccount', name: sa.metadata.name, namespace: ns }, roles))}
                  onRevoke={(role) => act(() => revoke(ns, bindings, { kind: 'ServiceAccount', name: sa.metadata.name, namespace: ns }, role))}
                  onDelete={() => act(() => kube.del(core('serviceaccounts', ns, sa.metadata.name)))} />
              ))}
            </tbody>
          </table>
        ))}
      </section>

      <section className="pane">
        <div className="pane-toolbar"><h3>People and groups</h3><span className="spacer" />
          <span className="muted small">role bindings of the sandboxes' roles to users and groups of the cluster's authentication</span></div>
        {rbErr && <div className="notice small">{rbErr}</div>}
        {canRb !== false && <NewSubjectBinding ns={ns} onDone={reload} setErr={setErr} />}
        {people.length === 0 ? <p className="muted small pad">No person or group is bound to a sandbox role here.</p> : (
          <table className="table">
            <thead><tr><th>Kind</th><th>Name</th><th>Role</th><th>Binding</th><th /></tr></thead>
            <tbody>
              {people.map(({ binding: b, subject: s }) => (
                <tr key={b.metadata.name + s.kind + s.name}>
                  <td>{s.kind}</td>
                  <td className="mono">{s.namespace ? s.namespace + '/' : ''}{s.name}</td>
                  <td className="mono">{b.roleRef.name}</td>
                  <td className="mono small muted">{b.metadata.name}</td>
                  <td className="actions">{canRb !== false && (
                    <ArmButton className="ghost danger small" armedText="Remove?" onClick={() => act(() => kube.del(rbac(ns, b.metadata.name)))}>
                      <Icon name="trash" size={13} /></ArmButton>)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </section>

      <section className="pane pad">
        <h3>Control plane</h3>
        <p className="small">
          {cpBinding
            ? <><Icon name="check" size={13} className="ok" /> The control plane may read this namespace's Secrets (role binding <span className="mono">{cpBinding.metadata.name}</span>):
              the pull secrets of private images and the Secrets of HTTP credentials work.</>
            : <><Icon name="alert" size={13} className="warn" /> The control plane may not read this namespace's Secrets: a private image's pull secret and
              an HTTP credential's Secret do not work until it may.</>}
        </p>
        {canRb !== false && (cpBinding
          ? <ArmButton className="danger small" armedText="Revoke it?" onClick={() => act(() => kube.del(rbac(ns, cpBinding.metadata.name)))}>Revoke</ArmButton>
          : <button className="small" onClick={() => act(() => grant(ns, CONTROL_PLANE, [SECRET_READER]))}><Icon name="key" size={13} /> Let it read the Secrets</button>)}
      </section>
    </div>
  );
}

// revoke removes a subject from the bindings of a role: a binding of the
// subject alone goes, one shared with others loses the subject.
async function revoke(ns, bindings, subject, role) {
  for (const b of bindings.filter((x) => x.roleRef.name === role)) {
    const subs = b.subjects || [];
    if (!subs.some((s) => subjectIs(s, subject.kind, subject.name, subject.namespace))) continue;
    if (subs.length === 1) await kube.del(rbac(ns, b.metadata.name));
    else await kube.replace(rbac(ns, b.metadata.name), { ...b, subjects: subs.filter((s) => !subjectIs(s, subject.kind, subject.name, subject.namespace)) });
  }
}

function SaRow({ ns, sa, roles, now, canToken, canRb, onGrant, onRevoke, onDelete }) {
  const [adding, setAdding] = useState(false);
  const [issuing, setIssuing] = useState(false);
  const name = sa.metadata.name;
  const missing = ROLES.filter((r) => !roles.includes(r.name));
  return (
    <>
      <tr>
        <td className="mono strong">{name}</td>
        <td>
          {roles.length === 0 && <span className="muted small">none</span>}
          {roles.map((r) => (
            <span key={r} className="chip role">{r}
              {canRb !== false && <button className="chip-x" title={'Revoke ' + r} onClick={() => onRevoke(r)}><Icon name="x" size={10} /></button>}
            </span>
          ))}
          {canRb !== false && missing.length > 0 && (adding ? (
            <select autoFocus className="small" value="" onBlur={() => setAdding(false)} onChange={(e) => { setAdding(false); if (e.target.value) onGrant([e.target.value]); }}>
              <option value="">grant…</option>
              {missing.map((r) => <option key={r.name} value={r.name}>{r.name} — {r.what}</option>)}
            </select>
          ) : <button className="ghost small" onClick={() => setAdding(true)}><Icon name="plus" size={12} /> role</button>)}
        </td>
        <td className="small"><Ago t={sa.metadata.creationTimestamp} now={now} /></td>
        <td className="actions nowrap">
          {canToken !== false && <button className="small" onClick={() => setIssuing(!issuing)}><Icon name="key" size={13} /> Kubeconfig</button>}
          {name !== 'default' && (
            <ArmButton className="ghost danger small" armedText="Delete?" onClick={onDelete} title="Delete the service account (its tokens stop working)">
              <Icon name="trash" size={13} /></ArmButton>)}
        </td>
      </tr>
      {issuing && <tr className="sub"><td colSpan={4}><IssueKubeconfig ns={ns} sa={name} /></td></tr>}
    </>
  );
}

// IssueKubeconfig makes a kubeconfig of a service account, to hand to an
// agent or a person of the tenant. Its token is shown once.
function IssueKubeconfig({ ns, sa }) {
  const [life, setLife] = useState(86400);
  const [out, setOut] = useState(null);
  const [err, setErr] = useState('');
  const [busy, setBusy] = useState(false);
  const issue = async () => {
    setBusy(true);
    setErr('');
    try { setOut(await issueKubeconfig(ns, sa, life)); } catch (e) { setErr(e.message); } finally { setBusy(false); }
  };
  const download = () => {
    const url = URL.createObjectURL(new Blob([out.kubeconfig], { type: 'application/yaml' }));
    const a = document.createElement('a');
    a.href = url;
    a.download = `${sa}@${ns}.kubeconfig`;
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  };
  return (
    <div className="issue">
      {!out && (
        <div className="row">
          <span className="small">A kubeconfig of <b className="mono">{ns}/{sa}</b>, valid for</span>
          <select value={life} onChange={(e) => setLife(Number(e.target.value))}>
            {LIFETIMES.map(([l, s]) => <option key={s} value={s}>{l}</option>)}
          </select>
          <button className="primary small" disabled={busy} onClick={issue}><Icon name="key" size={13} /> {busy ? 'Issuing…' : 'Issue'}</button>
          <span className="muted small">The token cannot be revoked before its end, except by deleting the service account.</span>
        </div>
      )}
      <ErrBox err={err} />
      {out && (
        <>
          <div className="row">
            <span className="small">Ends <b title={fmtDate(out.expires)}>{until(out.expires)}</b> ({fmtDate(out.expires)}). It is shown once: keep it now.</span>
            <span className="spacer" />
            <CopyBtn text={out.kubeconfig} title="Copy the kubeconfig" />
            <button className="small" onClick={download}><Icon name="file" size={13} /> Download</button>
          </div>
          <pre className="code small secret">{out.kubeconfig}</pre>
        </>
      )}
    </div>
  );
}

function NewServiceAccount({ ns, onDone }) {
  const [open, setOpen] = useState(false);
  const [name, setName] = useState('');
  const [roles, setRoles] = useState(AGENT_ROLES);
  const [err, setErr] = useState('');
  const [busy, setBusy] = useState(false);
  if (!open) return <div className="pad-x"><button className="primary small" onClick={() => setOpen(true)}><Icon name="plus" size={13} /> New service account</button></div>;
  const create = async (e) => {
    e.preventDefault();
    setBusy(true);
    setErr('');
    try {
      await createServiceAccount(ns, name);
      await grant(ns, { kind: 'ServiceAccount', name, namespace: ns }, roles);
      setOpen(false);
      setName('');
      onDone();
    } catch (e2) {
      setErr(e2.message);
    } finally {
      setBusy(false);
    }
  };
  return (
    <form className="inline-form" onSubmit={create}>
      <label className="field"><span>Name</span>
        <input autoFocus className="mono" value={name} onChange={(e) => setName(e.target.value.trim())} placeholder="agent" /></label>
      <div className="field"><span>Roles</span>
        <div className="checks">
          {ROLES.map((r) => (
            <label key={r.name} className="check" title={r.what}>
              <input type="checkbox" checked={roles.includes(r.name)} onChange={(e) => setRoles(e.target.checked ? [...roles, r.name] : roles.filter((x) => x !== r.name))} />
              <span className="mono">{r.name}</span> <span className="muted small">{r.what}</span>
            </label>
          ))}
        </div>
      </div>
      <ErrBox err={err} />
      <div className="row">
        <button type="button" className="ghost" onClick={() => setOpen(false)}>Cancel</button>
        <button className="primary" disabled={busy || !NAME.test(name)}><Icon name="check" size={13} /> Create</button>
      </div>
    </form>
  );
}

function NewSubjectBinding({ ns, onDone, setErr }) {
  const [open, setOpen] = useState(false);
  const [kind, setKind] = useState('User');
  const [name, setName] = useState('');
  const [role, setRole] = useState('sandbox-editor');
  const [busy, setBusy] = useState(false);
  if (!open) return <div className="pad-x"><button className="small" onClick={() => setOpen(true)}><Icon name="plus" size={13} /> Bind a role</button></div>;
  const create = async (e) => {
    e.preventDefault();
    setBusy(true);
    try {
      let subject = { kind, name };
      if (kind === 'ServiceAccount') {
        const [sns, sname] = name.includes('/') ? name.split('/') : [ns, name];
        subject = { kind, name: sname, namespace: sns };
      }
      await grant(ns, subject, [role]);
      setOpen(false);
      setName('');
      onDone();
    } catch (e2) {
      setErr(e2.message);
    } finally {
      setBusy(false);
    }
  };
  return (
    <form className="inline-form row" onSubmit={create}>
      <select value={kind} onChange={(e) => setKind(e.target.value)}>
        <option>User</option><option>Group</option><option value="ServiceAccount">ServiceAccount (ns/name)</option>
      </select>
      <input className="mono" autoFocus value={name} onChange={(e) => setName(e.target.value)} placeholder={kind === 'Group' ? 'team-a-devs' : kind === 'User' ? 'jane@example.com' : 'other-ns/agent'} />
      <select value={role} onChange={(e) => setRole(e.target.value)}>
        {ROLES.map((r) => <option key={r.name} value={r.name}>{r.name}</option>)}
      </select>
      <button className="primary" disabled={busy || !name.trim()}>Bind</button>
      <button type="button" className="ghost" onClick={() => setOpen(false)}>Cancel</button>
    </form>
  );
}
