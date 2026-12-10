// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import React, { useCallback, useState } from 'react';
import { core, kube, res } from '../api.js';
import { Icon } from '../Icon.jsx';
import { Ago, Dot, Empty, ErrBox, LiveBadge, Link, PageHead, Phase, useNow, usePoll } from '../components.jsx';
import { fmtBytes } from '../format.js';
import { nodePath, nsPath, sandboxPath } from '../routes.js';
import { useNamespaces } from '../namespaces.jsx';
import { PHASES, phaseCounts, phaseOf, problem } from '../sandboxes.js';
import { nodeLoad, nodeState } from '../nodes.js';
import { Bar } from './Nodes.jsx';

// Overview is the installation at a glance: the sandboxes by phase, those
// in trouble, the nodes and their room, and the control plane's replicas.
// A person who may see less sees less.
export function Overview({ navigate, session }) {
  const [sbx, setSbx] = useState(null);
  const [nodes, setNodes] = useState(null);
  const [pods, setPods] = useState(null);
  const [errs, setErrs] = useState({});
  const nss = useNamespaces();
  const now = useNow(5000);
  const load = useCallback(async () => {
    const e = {};
    await Promise.all([
      kube.list(res('sandboxes')).then(setSbx).catch((x) => { e.sbx = x; setSbx(null); }),
      kube.list(res('sandboxnodes')).then(setNodes).catch((x) => { e.nodes = x; setNodes(null); }),
      kube.list(core('pods', session.sandboxAPINamespace)).then(setPods).catch((x) => { e.pods = x; setPods(null); }),
    ]);
    setErrs(e);
    return Object.keys(e).length < 3;
  }, [session.sandboxAPINamespace]);
  const [lastOk] = usePoll(load, 5000);
  const counts = phaseCounts(sbx);
  const trouble = (sbx || []).filter((s) => ['Failed', 'Lost'].includes(phaseOf(s)) || problem(s));
  const recent = [...(sbx || [])].sort((a, b) => new Date(b.metadata.creationTimestamp) - new Date(a.metadata.creationTimestamp)).slice(0, 8);
  const cms = (pods || []).filter((p) => (p.metadata.labels || {}).app === 'feos-controller-manager');
  const feosNodes = (pods || []).filter((p) => (p.metadata.labels || {}).app === 'feos-node');
  const tenants = new Set((sbx || []).map((s) => s.metadata.namespace));
  const mem = (nodes || []).reduce((a, n) => { const l = nodeLoad(n, sbx); return { used: a.used + l.mem, cap: a.cap + l.memCap }; }, { used: 0, cap: 0 });

  const forbidden = (e) => e && e.status === 403;
  return (
    <div className="page">
      <PageHead title="Overview" sub={<>signed in as <b className="mono">{session.user}</b>{session.groups && session.groups.length ? <span className="muted"> · {session.groups.filter((g) => g !== 'system:authenticated').join(', ')}</span> : ''}</>}
        state={<LiveBadge lastOk={lastOk} now={now} />} />
      {forbidden(errs.sbx) && (
        <div className="notice">
          Your user may not list sandboxes across namespaces: work in a namespace{nss.contextNs && <> — the kubeconfig's is{' '}
            <Link to={nsPath(nss.contextNs)} navigate={navigate} className="mono">{nss.contextNs}</Link></>}.
        </div>
      )}
      {errs.sbx && !forbidden(errs.sbx) && <ErrBox err={errs.sbx.message} />}
      <div className="tiles">
        {sbx && (
          <Link to={nsPath('')} navigate={navigate} className="tile">
            <div className="tile-label"><Icon name="box" size={14} /> Sandboxes</div>
            <div className="tile-n">{sbx.length}</div>
            <div className="tile-sub">{PHASES.filter((p) => counts[p]).map((p) => <span key={p} className="phase-count"><Phase phase={p} /> {counts[p]}</span>)}</div>
          </Link>
        )}
        {sbx && (
          <Link to="/namespaces" navigate={navigate} className="tile">
            <div className="tile-label"><Icon name="building" size={14} /> Namespaces with sandboxes</div>
            <div className="tile-n">{tenants.size}</div>
            <div className="tile-sub muted">{nss.names.length} namespaces {nss.canList ? 'in the cluster' : 'known'}</div>
          </Link>
        )}
        {nodes && (
          <Link to="/nodes" navigate={navigate} className="tile">
            <div className="tile-label"><Icon name="server" size={14} /> Nodes</div>
            <div className="tile-n">{nodes.filter((n) => nodeState(n, now)[1] === 'ok').length}<span className="tile-of"> / {nodes.length} ready</span></div>
            <div className="tile-sub"><Bar pct={mem.cap ? (100 * mem.used) / mem.cap : 0} /> {fmtBytes(mem.used)} of {fmtBytes(mem.cap)} memory booked</div>
          </Link>
        )}
        {pods && (
          <div className="tile">
            <div className="tile-label"><Icon name="shield" size={14} /> Control plane</div>
            <div className="tile-n">{cms.filter((p) => p.status.phase === 'Running').length}<span className="tile-of"> / {cms.length} replicas</span></div>
            <div className="tile-sub">{cms.map((p) => (
              <div key={p.metadata.name} className="small mono">
                <Dot tone={p.status.phase === 'Running' ? 'ok' : 'bad'} /> {p.metadata.name.replace(/^feos-controller-manager-/, '')}
                {(p.metadata.labels || {})['sandbox.feos.neonephos.org/leader'] === 'true' && <span className="chip">leader</span>}
              </div>))}
              <div className="small muted">{feosNodes.filter((p) => p.status.phase === 'Running').length} / {feosNodes.length} feos-node pods running</div>
            </div>
          </div>
        )}
      </div>

      {sbx && (
        <div className="grid2">
          <section className="pane">
            <div className="pane-toolbar"><h3>Needs a look</h3><span className="spacer" /><span className="muted small">{trouble.length}</span></div>
            {trouble.length === 0 ? <p className="muted small pad"><Icon name="check" size={13} className="ok" /> Nothing failed or lost.</p> : (
              <table className="table hover compact"><tbody>
                {trouble.map((s) => (
                  <tr key={s.metadata.namespace + s.metadata.name} onClick={() => navigate(sandboxPath(s.metadata.namespace, s.metadata.name))}>
                    <td className="mono small">{s.metadata.namespace}/<b>{s.metadata.name}</b></td>
                    <td><Phase phase={phaseOf(s)} /></td>
                    <td className="small trunc" title={problem(s)}>{problem(s)}</td>
                  </tr>))}
              </tbody></table>
            )}
          </section>
          <section className="pane">
            <div className="pane-toolbar"><h3>Newest sandboxes</h3></div>
            {recent.length === 0 ? <Empty icon="box" title="No sandboxes" /> : (
              <table className="table hover compact"><tbody>
                {recent.map((s) => (
                  <tr key={s.metadata.namespace + s.metadata.name} onClick={() => navigate(sandboxPath(s.metadata.namespace, s.metadata.name))}>
                    <td className="mono small">{s.metadata.namespace}/<b>{s.metadata.name}</b></td>
                    <td><Phase phase={phaseOf(s)} /></td>
                    <td className="mono small">{s.status && s.status.node ? <Link to={nodePath(s.status.node)} navigate={navigate}>{s.status.node}</Link> : ''}</td>
                    <td className="small"><Ago t={s.metadata.creationTimestamp} now={now} /></td>
                  </tr>))}
              </tbody></table>
            )}
          </section>
        </div>
      )}
    </div>
  );
}
