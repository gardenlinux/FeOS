// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import React, { useCallback, useEffect, useMemo, useState } from 'react';
import { kube, res } from '../api.js';
import { Icon } from '../Icon.jsx';
import { Ago, ArmButton, Empty, ErrBox, KV, Link, PageHead, useCan, useNow, usePoll } from '../components.jsx';
import { shortImage } from '../format.js';
import { ALL, nsPath, sandboxPath } from '../routes.js';
import { NAME, egressWords, emptyForm, formToParams, idleWords, paramsToForm, sizeWords } from '../sandboxes.js';
import { ParamsForm } from './ParamsForm.jsx';
import { Yaml } from './SandboxPage.jsx';

// The templates of a namespace: what its sandboxes of one purpose share.
// A template's change reaches the sandboxes made after it; a sandbox keeps
// what its template was when it was made.
export function Templates({ route, navigate }) {
  const ns = route.ns;
  if (ns === ALL) return <PickNamespace title="Templates" />;
  if (route.name === 'new') return <TemplateEdit ns={ns} navigate={navigate} />;
  if (route.name) return <TemplatePage ns={ns} name={route.name} edit={route.tab === 'edit'} navigate={navigate} />;
  return <TemplateList ns={ns} navigate={navigate} />;
}

export function PickNamespace({ title }) {
  return (
    <div className="page">
      <PageHead title={title} />
      <Empty icon="building" title="Choose a namespace">{title} belong to a namespace: pick one in the switcher above.</Empty>
    </div>
  );
}

function TemplateList({ ns, navigate }) {
  const [items, setItems] = useState(null);
  const [sandboxes, setSandboxes] = useState([]);
  const [err, setErr] = useState('');
  const now = useNow(10000);
  const canCreate = useCan('create', 'sandboxtemplates', ns);
  const load = useCallback(async () => {
    try {
      const [t, s] = await Promise.all([kube.list(res('sandboxtemplates', ns)), kube.list(res('sandboxes', ns)).catch(() => [])]);
      setItems(t);
      setSandboxes(s);
      setErr('');
    } catch (e) {
      setErr(e.message);
      return false;
    }
    return true;
  }, [ns]);
  usePoll(load, 10000);
  const uses = (n) => sandboxes.filter((s) => s.spec.template === n).length;
  return (
    <div className="page">
      <PageHead title="Templates" sub={<>in namespace <b className="mono">{ns}</b></>}
        actions={<Link to={nsPath(ns, 'templates', 'new')} navigate={navigate} className={'button primary' + (canCreate === false ? ' disabled' : '')}>
          <Icon name="plus" size={14} /> New template</Link>} />
      <ErrBox err={err} />
      {items && (items.length === 0 ? <Empty icon="layers" title="No templates">A template holds what the sandboxes of one purpose share.</Empty> : (
        <section className="pane">
          <table className="table hover">
            <thead><tr><th>Name</th><th>Image</th><th>Size</th><th>Egress</th><th>Idle</th><th>Sandboxes</th><th>Age</th></tr></thead>
            <tbody>
              {items.map((t) => (
                <tr key={t.metadata.name} onClick={() => navigate(nsPath(ns, 'templates', t.metadata.name))}>
                  <td className="mono strong">{t.metadata.name}</td>
                  <td className="mono small">{shortImage(t.spec.image) || <span className="muted">—</span>}</td>
                  <td className="small">{sizeWords(t.spec)}</td>
                  <td className="small">{egressWords(t.spec.egress)}</td>
                  <td className="small">{idleWords(t.spec.idle)}</td>
                  <td>{uses(t.metadata.name)}</td>
                  <td className="small"><Ago t={t.metadata.creationTimestamp} now={now} /></td>
                </tr>
              ))}
            </tbody>
          </table>
        </section>
      ))}
    </div>
  );
}

function TemplatePage({ ns, name, edit, navigate }) {
  const [t, setT] = useState(null);
  const [sandboxes, setSandboxes] = useState([]);
  const [err, setErr] = useState('');
  const now = useNow(10000);
  const canUpdate = useCan('update', 'sandboxtemplates', ns);
  const canDelete = useCan('delete', 'sandboxtemplates', ns);
  const load = useCallback(async () => {
    try {
      setT(await kube.get(res('sandboxtemplates', ns, name)));
      setSandboxes((await kube.list(res('sandboxes', ns)).catch(() => [])).filter((s) => s.spec.template === name));
      setErr('');
    } catch (e) {
      setErr(e.message);
    }
  }, [ns, name]);
  useEffect(() => { load(); }, [load]);
  if (edit && t) return <TemplateEdit ns={ns} navigate={navigate} existing={t} />;
  const del = async () => {
    try { await kube.del(res('sandboxtemplates', ns, name)); navigate(nsPath(ns, 'templates')); } catch (e) { setErr(e.message); }
  };
  const p = (t && t.spec) || {};
  return (
    <div className="page">
      <PageHead title={<><span className="muted mono small-title">{ns} /</span> <span className="mono">{name}</span></>}
        sub="template"
        actions={<>
          <Link to={nsPath(ns, 'templates')} navigate={navigate} className="button ghost"><Icon name="arrowLeft" size={14} /> Templates</Link>
          {t && canUpdate !== false && <Link to={nsPath(ns, 'templates', name, 'edit')} navigate={navigate} className="button"><Icon name="settings" size={14} /> Edit</Link>}
          {t && canDelete !== false && <ArmButton className="danger" armedText="Delete it?" onClick={del}><Icon name="trash" size={14} /> Delete</ArmButton>}
          {t && <Link to={sandboxPath(ns, 'new')} navigate={navigate} className="button primary"><Icon name="plus" size={14} /> Sandbox</Link>}
        </>} />
      <ErrBox err={err} />
      {t && (
        <div className="grid2">
          <section className="pane pad">
            <h3>Parameters</h3>
            <KV rows={[
              ['Image', p.image && <span className="mono small break">{p.image}</span>],
              ['Pull secrets', p.imagePullSecrets && <span className="mono">{p.imagePullSecrets.map((x) => x.name).join(', ')}</span>],
              ['Size', sizeWords(p)],
              ['Workdir', p.workdir && <span className="mono">{p.workdir}</span>],
              ['Command', p.command && <span className="mono small">{p.command.join(' ')}</span>],
              ['Environment', p.env && <span className="mono small">{p.env.map((e) => e.name).join(', ')}</span>],
              ['Egress', egressWords(p.egress)],
              ['HTTP credentials', p.credentials && <span className="mono">{p.credentials.join(', ')}</span>],
              ['Idle', idleWords(p.idle)],
            ]} />
          </section>
          <section className="pane pad">
            <h3>Sandboxes made from it</h3>
            {sandboxes.length === 0 ? <p className="muted small">None.</p> : (
              <ul className="plain">
                {sandboxes.map((s) => (
                  <li key={s.metadata.name}><Link to={sandboxPath(ns, s.metadata.name)} navigate={navigate} className="mono">{s.metadata.name}</Link>
                    {' '}<span className="muted small">{(s.status && s.status.phase) || 'Pending'} · <Ago t={s.metadata.creationTimestamp} now={now} /></span></li>
                ))}
              </ul>
            )}
            <p className="small muted">A sandbox keeps what this template was when it was made: a change here reaches only new ones.</p>
          </section>
          <div className="span2"><Yaml obj={t} /></div>
        </div>
      )}
    </div>
  );
}

function TemplateEdit({ ns, navigate, existing }) {
  const [name, setName] = useState(existing ? existing.metadata.name : '');
  const [form, setForm] = useState(() => (existing ? paramsToForm(existing.spec) : emptyForm()));
  const [credentials, setCredentials] = useState([]);
  const [err, setErr] = useState('');
  const [busy, setBusy] = useState(false);
  useEffect(() => { kube.list(res('httpcredentials', ns)).then(setCredentials).catch(() => setCredentials([])); }, [ns]);
  const { params: p, errs } = useMemo(() => formToParams(form), [form]);
  const save = async (e) => {
    e.preventDefault();
    setBusy(true);
    setErr('');
    try {
      if (existing) {
        await kube.replace(res('sandboxtemplates', ns, name), { ...existing, spec: p });
      } else {
        await kube.create(res('sandboxtemplates', ns), {
          apiVersion: 'sandbox.feos.neonephos.org/v1alpha1', kind: 'SandboxTemplate', metadata: { name, namespace: ns }, spec: p,
        });
      }
      navigate(nsPath(ns, 'templates', name), { replace: true });
    } catch (e2) {
      setErr(e2.message);
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="page narrow">
      <PageHead title={existing ? <>Edit template <span className="mono">{name}</span></> : 'New template'} sub={<>in namespace <b className="mono">{ns}</b></>}
        actions={<Link to={nsPath(ns, 'templates', existing ? name : '')} navigate={navigate} className="button ghost"><Icon name="arrowLeft" size={14} /> Back</Link>} />
      <form className="pane pad" onSubmit={save}>
        {!existing && (
          <div className="form-row">
            <label className="field span2"><span>Name <em>required</em></span>
              <input className="mono" value={name} onChange={(e) => setName(e.target.value.trim())} placeholder="python" />
              {name && !NAME.test(name) && <small className="bad">lower-case letters, digits and dashes</small>}
            </label>
          </div>
        )}
        <ParamsForm form={form} set={setForm} credentials={credentials} />
        {errs.length > 0 && <ErrBox err={errs.join('; ')} />}
        <ErrBox err={err} onClose={() => setErr('')} />
        <div className="row"><span className="spacer" />
          <button className="primary" disabled={busy || errs.length > 0 || !NAME.test(name)}>
            <Icon name="check" size={14} /> {busy ? 'Saving…' : existing ? 'Save' : 'Create template'}
          </button>
        </div>
      </form>
    </div>
  );
}
