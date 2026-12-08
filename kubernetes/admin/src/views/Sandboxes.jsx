// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import React, { useCallback, useEffect, useMemo, useState } from 'react';
import { core, kube, res } from '../api.js';
import { Icon } from '../Icon.jsx';
import {
  Ago, ArmButton, Empty, ErrBox, Fact, LiveBadge, Link, PageHead, Phase, useCan, useNow, usePoll, YamlView,
} from '../components.jsx';
import { shortImage, until } from '../format.js';
import { ALL, nodePath, nsPath, sandboxPath } from '../routes.js';
import { useNamespaces } from '../namespaces.jsx';
import {
  NAME, PHASES, egressWords, emptyForm, formToParams, idleWords, key, paramsToForm, phaseCounts, phaseOf, params, problem, sizeWords,
} from '../sandboxes.js';
import { ParamsForm } from './ParamsForm.jsx';
import { SandboxPage } from './SandboxPage.jsx';

// The sandboxes of a namespace, or of all of them: their list, the create
// form, and a sandbox's page.
export function Sandboxes({ route, navigate, session }) {
  const ns = route.ns;
  if (route.name === 'new' && ns !== ALL) return <NewSandbox ns={ns} navigate={navigate} />;
  if (route.name) return <SandboxPage key={ns + '/' + route.name} ns={ns} name={route.name} tab={route.tab || 'overview'} navigate={navigate} session={session} />;
  return <SandboxList ns={ns} navigate={navigate} search={route.search} />;
}

function SandboxList({ ns, navigate, search }) {
  const all = ns === ALL;
  const [items, setItems] = useState(null);
  const [err, setErr] = useState('');
  const [forbidden, setForbidden] = useState(false);
  const [q, setQ] = useState(search.get('q') || '');
  const [phase, setPhase] = useState(search.get('phase') || '');
  const nss = useNamespaces();
  const now = useNow(5000);
  const canCreate = useCan('create', 'sandboxes', all ? '' : ns);
  const canDelete = useCan('delete', 'sandboxes', all ? '' : ns);

  const load = useCallback(async () => {
    try {
      const list = await kube.list(res('sandboxes', all ? '' : ns));
      setItems(list);
      setErr('');
      setForbidden(false);
    } catch (e) {
      if (e.status === 403) setForbidden(true);
      setErr(e.message);
      return false;
    }
    if (!all) nss.remember(ns);
    return true;
  }, [ns, all]); // eslint-disable-line react-hooks/exhaustive-deps
  const [lastOk, reload] = usePoll(load, 4000);

  const del = async (s) => {
    try {
      await kube.del(res('sandboxes', s.metadata.namespace, s.metadata.name));
    } catch (e) {
      setErr(e.message);
    }
    reload();
  };

  const counts = phaseCounts(items);
  const shown = useMemo(() => (items || [])
    .filter((s) => !phase || phaseOf(s) === phase)
    .filter((s) => {
      const t = q.trim().toLowerCase();
      if (!t) return true;
      const p = params(s);
      return [s.metadata.name, s.metadata.namespace, p.image, s.status && s.status.node, s.spec.template]
        .some((x) => x && x.toLowerCase().includes(t));
    })
    .sort((a, b) => (a.metadata.namespace + a.metadata.name).localeCompare(b.metadata.namespace + b.metadata.name)), [items, phase, q]);

  return (
    <div className="page">
      <PageHead title="Sandboxes"
        sub={all ? 'in all namespaces you may list' : <>in namespace <b className="mono">{ns}</b></>}
        state={items && <LiveBadge lastOk={lastOk} now={now} />}
        actions={!all && (
          <Link to={sandboxPath(ns, 'new')} navigate={navigate} className={'button primary' + (canCreate === false ? ' disabled' : '')}
            title={canCreate === false ? 'Your user may not create sandboxes here' : ''}><Icon name="plus" size={14} /> New sandbox</Link>
        )}>
        {items && (
          <div className="facts">
            <Fact n={items.length}>sandbox{items.length === 1 ? '' : 'es'}</Fact>
            {PHASES.filter((p) => counts[p]).map((p) => (
              <button key={p} className={'fact-btn' + (phase === p ? ' on' : '')} onClick={() => setPhase(phase === p ? '' : p)}>
                <Phase phase={p} /> <b>{counts[p]}</b>
              </button>
            ))}
          </div>
        )}
      </PageHead>
      {forbidden && all ? (
        <Empty icon="lock" title="Your user may not list sandboxes across namespaces">
          Choose a namespace in the switcher above{nss.contextNs ? <> — the kubeconfig's is{' '}
            <Link to={nsPath(nss.contextNs)} navigate={navigate} className="mono">{nss.contextNs}</Link></> : ''}.
        </Empty>
      ) : <ErrBox err={err} />}
      {items && (
        <section className="pane">
          <div className="pane-toolbar">
            <div className="search"><Icon name="search" size={14} />
              <input placeholder="Filter by name, image, node, template…" value={q} onChange={(e) => setQ(e.target.value)} />
            </div>
            {phase && <button className="ghost small" onClick={() => setPhase('')}><Icon name="x" size={12} /> {phase}</button>}
            <span className="spacer" />
            <span className="muted small">{shown.length} shown</span>
          </div>
          {shown.length === 0 ? (
            <Empty icon="box" title={items.length ? 'No sandbox matches' : 'No sandboxes yet'}>
              {!items.length && !all && 'Make one here, or apply a Sandbox with kubectl.'}
            </Empty>
          ) : (
            <table className="table hover">
              <thead><tr>
                {all && <th>Namespace</th>}<th>Name</th><th>Phase</th><th>Image</th><th>Size</th><th>Node</th>
                <th>Last use</th><th>Expires</th><th>Age</th><th />
              </tr></thead>
              <tbody>
                {shown.map((s) => {
                  const p = params(s);
                  const st = s.status || {};
                  const why = problem(s);
                  return (
                    <tr key={key(s)} onClick={() => navigate(sandboxPath(s.metadata.namespace, s.metadata.name))}>
                      {all && <td><Link to={nsPath(s.metadata.namespace)} navigate={navigate} className="mono">{s.metadata.namespace}</Link></td>}
                      <td>
                        <Link to={sandboxPath(s.metadata.namespace, s.metadata.name)} navigate={navigate} className="mono strong">{s.metadata.name}</Link>
                        {s.spec.template && <span className="chip" title="template">{s.spec.template}</span>}
                        {s.metadata.deletionTimestamp && <span className="chip warn">deleting</span>}
                      </td>
                      <td><Phase phase={phaseOf(s)} />{why && <div className="small bad trunc" title={why}>{why}</div>}</td>
                      <td className="mono small trunc" title={st.image || p.image}>{shortImage(p.image)}</td>
                      <td className="small nowrap">{sizeWords(p)}</td>
                      <td className="mono small">{st.node
                        ? <Link to={nodePath(st.node)} navigate={navigate}>{st.node}</Link> : <span className="muted">—</span>}</td>
                      <td className="small nowrap"><Ago t={st.lastActiveTime} now={now} /></td>
                      <td className="small nowrap">{st.expiresAt ? until(st.expiresAt, now) : <span className="muted">—</span>}</td>
                      <td className="small nowrap"><Ago t={s.metadata.creationTimestamp} now={now} /></td>
                      <td className="actions">
                        {canDelete !== false && (
                          <ArmButton className="ghost danger small" armedText="Delete?" onClick={() => del(s)} title="Delete the sandbox">
                            <Icon name="trash" size={13} />
                          </ArmButton>
                        )}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          )}
        </section>
      )}
    </div>
  );
}

// NewSandbox makes a sandbox: a template of the namespace, or none, and
// the fields that override it.
function NewSandbox({ ns, navigate }) {
  const [name, setName] = useState('');
  const [template, setTemplate] = useState('');
  const [templates, setTemplates] = useState([]);
  const [credentials, setCredentials] = useState([]);
  const [form, setForm] = useState(emptyForm);
  const [err, setErr] = useState('');
  const [busy, setBusy] = useState(false);
  const [showYaml, setShowYaml] = useState(false);

  useEffect(() => {
    kube.list(res('sandboxtemplates', ns)).then(setTemplates).catch(() => setTemplates([]));
    kube.list(res('httpcredentials', ns)).then(setCredentials).catch(() => setCredentials([]));
  }, [ns]);

  const tpl = templates.find((t) => t.metadata.name === template);
  const inherited = useMemo(() => {
    if (!tpl) return {};
    const f = paramsToForm(tpl.spec);
    return { ...f, egressWords: egressWords(tpl.spec.egress) };
  }, [tpl]);

  const { params: p, errs } = formToParams(form);
  const nameOk = !name || NAME.test(name);
  const obj = {
    apiVersion: 'sandbox.feos.neonephos.org/v1alpha1', kind: 'Sandbox',
    metadata: name ? { name, namespace: ns } : { generateName: (template || 'sandbox') + '-', namespace: ns },
    spec: { ...(template ? { template } : {}), ...p },
  };
  const missingImage = !template && !p.image;

  const create = async (e) => {
    e.preventDefault();
    setBusy(true);
    setErr('');
    try {
      const made = await kube.create(res('sandboxes', ns), obj);
      navigate(sandboxPath(ns, made.metadata.name), { replace: true });
    } catch (e2) {
      setErr(e2.message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="page narrow">
      <PageHead title="New sandbox" sub={<>in namespace <b className="mono">{ns}</b></>}
        actions={<Link to={nsPath(ns)} navigate={navigate} className="button ghost"><Icon name="arrowLeft" size={14} /> Sandboxes</Link>} />
      <form onSubmit={create} className="pane pad">
        <div className="form-row">
          <label className="field span2">
            <span>Name</span>
            <input className="mono" value={name} onChange={(e) => setName(e.target.value.trim())} placeholder={`empty: ${(template || 'sandbox')}-xxxxx`} />
            {!nameOk && <small className="bad">lower-case letters, digits and dashes</small>}
          </label>
          <label className="field span2">
            <span>Template</span>
            <select value={template} onChange={(e) => setTemplate(e.target.value)}>
              <option value="">none — every field here</option>
              {templates.map((t) => <option key={t.metadata.name} value={t.metadata.name}>{t.metadata.name} ({shortImage(t.spec.image) || 'no image'})</option>)}
            </select>
            {tpl && <small>{sizeWords(tpl.spec)} · egress {egressWords(tpl.spec.egress)} · idle {idleWords(tpl.spec.idle)}. Fields set below win.</small>}
          </label>
        </div>
        <ParamsForm form={form} set={setForm} credentials={credentials} inherited={inherited} imageRequired={!template} />
        {errs.length > 0 && <ErrBox err={errs.join('; ')} />}
        <ErrBox err={err} onClose={() => setErr('')} />
        <div className="row">
          <button type="button" className="ghost" onClick={() => setShowYaml(!showYaml)}><Icon name="file" size={14} /> {showYaml ? 'Hide' : 'Show'} manifest</button>
          <span className="spacer" />
          <button className="primary" disabled={busy || errs.length > 0 || !nameOk || missingImage}
            title={missingImage ? 'Name an image or a template' : ''}>
            <Icon name="plus" size={14} /> {busy ? 'Creating…' : 'Create sandbox'}
          </button>
        </div>
        {showYaml && <YamlView value={obj} note="The Sandbox this form creates." className="inline" />}
      </form>
    </div>
  );
}

// ServiceAccounts lists a namespace's service accounts, for calls.
export function useServiceAccounts(ns) {
  const [sas, setSas] = useState(null);
  useEffect(() => {
    let alive = true;
    kube.list(core('serviceaccounts', ns)).then((l) => alive && setSas(l.map((s) => s.metadata.name)))
      .catch(() => alive && setSas([]));
    return () => { alive = false; };
  }, [ns]);
  return sas;
}
