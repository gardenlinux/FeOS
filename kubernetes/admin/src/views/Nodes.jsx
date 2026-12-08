// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import React, { useCallback, useState } from 'react';
import { core, kube, res } from '../api.js';
import { Icon } from '../Icon.jsx';
import {
  Ago, ArmButton, Dot, Empty, ErrBox, Fact, KV, LiveBadge, Link, PageHead, Phase, useCan, useNow, usePoll,
} from '../components.jsx';
import { fmtBytes, fmtDate, shortImage, until } from '../format.js';
import { nodePath, sandboxPath } from '../routes.js';
import { SHARE, kubeNodeFor, nodeLoad, nodeState } from '../nodes.js';
import { phaseOf } from '../sandboxes.js';
import { Yaml } from './SandboxPage.jsx';

// The cluster's sandbox nodes: the SandboxNodes the control plane keeps,
// with what is booked on them; a node's page drains it by cordoning its
// Kubernetes node, which moves its sandboxes away through hibernation.
export function Nodes({ route, navigate }) {
  const [nodes, setNodes] = useState(null);
  const [kubeNodes, setKubeNodes] = useState([]);
  const [sandboxes, setSandboxes] = useState([]);
  const [sbxErr, setSbxErr] = useState('');
  const [err, setErr] = useState('');
  const now = useNow(5000);
  const load = useCallback(async () => {
    try {
      setNodes(await kube.list(res('sandboxnodes')));
      setErr('');
    } catch (e) {
      setErr(e.status === 403 ? 'Your user may not list sandbox nodes: they are the cluster\'s, not a namespace\'s.' : e.message);
      return false;
    }
    kube.list(core('nodes')).then(setKubeNodes).catch(() => setKubeNodes([]));
    kube.list(res('sandboxes')).then((l) => { setSandboxes(l); setSbxErr(''); })
      .catch((e) => setSbxErr(e.status === 403 ? 'Your user may not list sandboxes across namespaces: the bookings are unknown.' : e.message));
    return true;
  }, []);
  const [lastOk, reload] = usePoll(load, 5000);

  if (route.name) {
    const n = nodes && nodes.find((x) => x.metadata.name === route.name);
    return <NodePage name={route.name} node={n} loading={!nodes} kubeNode={n && kubeNodeFor(n.metadata.name, kubeNodes)}
      sandboxes={sandboxes} err={err || sbxErr} now={now} navigate={navigate} reload={reload} lastOk={lastOk} />;
  }
  const list = nodes || [];
  const ready = list.filter((n) => nodeState(n, now)[1] === 'ok').length;
  const draining = list.filter((n) => n.status && n.status.draining).length;
  const versions = [...new Set(list.map((n) => n.status && n.status.feosVersion).filter(Boolean))];
  return (
    <div className="page">
      <PageHead title="Nodes" sub="the cluster's workers that run FeOS"
        state={nodes && <LiveBadge lastOk={lastOk} now={now} />}>
        {nodes && (
          <div className="facts">
            <Fact n={list.length}>node{list.length === 1 ? '' : 's'}</Fact>
            <Fact n={ready} className="ok">ready</Fact>
            {draining > 0 && <Fact n={draining} className="warn">draining</Fact>}
            {versions.length > 0 && <span className={'fact' + (versions.length > 1 ? ' warn' : '')}>FeOS {versions.join(', ')}</span>}
          </div>
        )}
      </PageHead>
      <ErrBox err={err} />
      {sbxErr && <div className="notice small">{sbxErr}</div>}
      {nodes && list.length === 0 && <Empty icon="server" title="No sandbox nodes">A node of the pool joins once feos-node runs on it.</Empty>}
      {list.length > 0 && (
        <section className="pane">
          <table className="table hover">
            <thead><tr><th>Node</th><th>State</th><th>Sandboxes</th><th>Memory booked</th><th>vCPUs booked</th><th>Disk</th><th>FeOS</th><th>Last report</th><th>Joined</th></tr></thead>
            <tbody>
              {list.map((n) => {
                const st = n.status || {};
                const [word, tone] = nodeState(n, now);
                const l = nodeLoad(n, sandboxes);
                return (
                  <tr key={n.metadata.name} onClick={() => navigate(nodePath(n.metadata.name))}>
                    <td className="mono strong">{n.metadata.name}</td>
                    <td><Dot tone={tone} /> {word}</td>
                    <td>{l.booking}<span className="muted small"> / {l.on.length}</span></td>
                    <td className="bar-cell"><Bar pct={l.memPct} /><span className="small">{fmtBytes(l.mem)} / {fmtBytes(l.memCap)}</span></td>
                    <td className="small">{l.cpu} / {st.cpuCores || '—'}</td>
                    <td className="small">{fmtBytes(st.diskBytes)}</td>
                    <td className="mono small">{st.feosVersion || '—'}</td>
                    <td className="small"><Ago t={st.lastReport} now={now} /></td>
                    <td className="small"><Ago t={st.joined} now={now} /></td>
                  </tr>
                );
              })}
            </tbody>
          </table>
          <div className="pane-foot small muted">Memory booked: the sandboxes that are pending, running or paused, against {SHARE * 100} % of the node's memory, as the control plane places. vCPUs are not bounded.</div>
        </section>
      )}
    </div>
  );
}

export function Bar({ pct }) {
  const tone = pct > 90 ? 'bad' : pct > 70 ? 'warn' : 'ok';
  return <span className="bar"><span className={'bar-fill ' + tone} style={{ width: pct + '%' }} /></span>;
}

function NodePage({ name, node, loading, kubeNode, sandboxes, err, now, navigate, reload, lastOk }) {
  const [busy, setBusy] = useState(false);
  const [actErr, setActErr] = useState('');
  const canPatch = useCan('patch', 'nodes', '', '');
  const back = <Link to="/nodes" navigate={navigate} className="button ghost"><Icon name="arrowLeft" size={14} /> Nodes</Link>;
  if (!node) {
    return <div className="page"><PageHead title={name} actions={back} /><ErrBox err={err} />
      {!loading && <Empty icon="server" title="No such node" />}</div>;
  }
  const st = node.status || {};
  const [word, tone] = nodeState(node, now);
  const l = nodeLoad(node, sandboxes);
  const cordoned = kubeNode ? !!kubeNode.spec.unschedulable : !!st.draining;
  const cordon = async (on) => {
    setBusy(true);
    setActErr('');
    try {
      await kube.mergePatch(core('nodes', '', kubeNode.metadata.name), { spec: { unschedulable: on ? true : null } });
      reload();
    } catch (e) {
      setActErr(e.message);
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="page">
      <PageHead title={<span className="mono">{name}</span>} state={<><span className="phase"><Dot tone={tone} />{word}</span> <LiveBadge lastOk={lastOk} now={now} /></>}
        actions={<>
          {back}
          {kubeNode && canPatch !== false && (cordoned
            ? <button onClick={() => cordon(false)} disabled={busy}><Icon name="undo" size={14} /> Uncordon</button>
            : <ArmButton className="danger" armedText={`Drain ${l.booking} sandbox${l.booking === 1 ? '' : 'es'}?`} onClick={() => cordon(true)} disabled={busy}>
              <Icon name="pause" size={14} /> Cordon &amp; drain</ArmButton>)}
        </>}
        sub={kubeNode ? <>Kubernetes node <span className="mono">{kubeNode.metadata.name}</span></> : 'no Kubernetes node of this name is visible to you'} />
      <ErrBox err={err} />
      <ErrBox err={actErr} onClose={() => setActErr('')} />
      {cordoned && <div className="notice">The node is cordoned: its sandboxes hibernate and come back on another node at their next call; no new sandbox is placed here.</div>}
      <div className="grid2">
        <section className="pane pad">
          <h3>Capacity</h3>
          <KV rows={[
            ['vCPUs', `${st.cpuCores || '—'} (${l.cpu} booked)`],
            ['Memory', <>{fmtBytes(st.memoryBytes)} <span className="muted">· {SHARE * 100} % bookable</span></>],
            ['Booked', <span className="bar-cell"><Bar pct={l.memPct} /> {fmtBytes(l.mem)} / {fmtBytes(l.memCap)}</span>],
            ['Disk', fmtBytes(st.diskBytes)],
            ['Pod prefix', st.podPrefix && <span className="mono small">{st.podPrefix}</span>],
          ]} />
        </section>
        <section className="pane pad">
          <h3>Node</h3>
          <KV rows={[
            ['FeOS', st.feosVersion && <span className="mono">{st.feosVersion}</span>],
            ['Kernel', st.kernel && <span className="mono small">{st.kernel}</span>],
            ['Object store', st.objectStore && <span className="mono small">{st.objectStore}</span>],
            ['Joined', <span title={fmtDate(st.joined)}><Ago t={st.joined} now={now} /></span>],
            ['Last report', <Ago t={st.lastReport} now={now} />],
            ['Certificate', st.certificateNotAfter && <span title={fmtDate(st.certificateNotAfter)}>ends {until(st.certificateNotAfter, now)}</span>],
            ['Serials', st.serials && <span className="mono small">{st.serials.join(', ')}</span>],
          ]} />
        </section>
        <section className="pane span2">
          <div className="pane-toolbar"><h3>Sandboxes on it</h3><span className="spacer" /><span className="muted small">{l.on.length} (hibernated ones were here last)</span></div>
          {l.on.length === 0 ? <p className="muted small pad">None.</p> : (
            <table className="table hover">
              <thead><tr><th>Namespace</th><th>Name</th><th>Phase</th><th>Image</th><th>vCPU</th><th>Memory</th><th>Last use</th></tr></thead>
              <tbody>
                {l.on.map((s) => {
                  const r = (s.status.resolved && s.status.resolved.resources) || {};
                  return (
                    <tr key={s.metadata.namespace + '/' + s.metadata.name} onClick={() => navigate(sandboxPath(s.metadata.namespace, s.metadata.name))}>
                      <td className="mono">{s.metadata.namespace}</td>
                      <td className="mono strong">{s.metadata.name}</td>
                      <td><Phase phase={phaseOf(s)} /></td>
                      <td className="mono small">{shortImage(s.status.resolved && s.status.resolved.image)}</td>
                      <td>{r.cpu || '—'}</td>
                      <td>{r.memory || '—'}</td>
                      <td className="small"><Ago t={s.status.lastActiveTime} now={now} /></td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          )}
        </section>
        <div className="span2"><Yaml obj={node} /></div>
      </div>
    </div>
  );
}
