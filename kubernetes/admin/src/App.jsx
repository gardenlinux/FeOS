// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import React, { useCallback, useEffect, useRef, useState } from 'react';
import { auth, onSignedOut } from './api.js';
import { Icon } from './Icon.jsx';
import { BrandMark, Link } from './components.jsx';
import { lastUsed, list as keptList, unseal } from './vault.js';
import { UserMenu } from './UserMenu.jsx';
import { ALL, nsPath, parsePath } from './routes.js';
import { NamespacesProvider, isSystem, useNamespaces } from './namespaces.jsx';
import { SignIn } from './views/SignIn.jsx';
import { Overview } from './views/Overview.jsx';
import { Namespaces } from './views/Namespaces.jsx';
import { Sandboxes } from './views/Sandboxes.jsx';
import { Templates } from './views/Templates.jsx';
import { Credentials } from './views/Credentials.jsx';
import { Secrets } from './views/Secrets.jsx';
import { Nodes } from './views/Nodes.jsx';
import { Access } from './views/Access.jsx';

// The admin UI of the sandboxes on Kubernetes. Signed out, it asks for a
// kubeconfig; signed in, everything it shows comes from the cluster's API
// server, through the backend, with the kubeconfig's credentials.

function useRoute() {
  const [path, setPath] = useState(() => location.pathname + location.search);
  useEffect(() => {
    const onPop = () => setPath(location.pathname + location.search);
    window.addEventListener('popstate', onPop);
    return () => window.removeEventListener('popstate', onPop);
  }, []);
  const navigate = useCallback((to, { replace = false } = {}) => {
    if (to === location.pathname + location.search) return;
    if (replace) history.replaceState(null, '', to); else history.pushState(null, '', to);
    if (to.split('?')[0] !== location.pathname) window.scrollTo(0, 0);
    setPath(to);
  }, []);
  return [parsePath(path), navigate];
}

export default function App() {
  const [state, setState] = useState({ phase: 'loading' });
  const [route, navigate] = useRoute();

  // check asks for the session; without one, it signs in with the
  // kubeconfig this browser kept and used last.
  const check = useCallback(async () => {
    try {
      const s = await auth.session();
      setState({ phase: 'in', session: s });
      return;
    } catch (e) {
      if (e.status !== 401) { setState({ phase: 'error', error: e.message }); return; }
    }
    // Kept kubeconfigs sign in by themselves: the last used first, then
    // the others, before the sign-in shows.
    const kept = keptList().filter((e) => !e.sealExpires || new Date(e.sealExpires) > new Date());
    const last = lastUsed();
    const order = [...kept].sort((a, b) => (b.ref === last?.ref) - (a.ref === last?.ref));
    let failed = '';
    for (const e of order) {
      try {
        setState({ phase: 'in', session: await unseal(e) });
        return;
      } catch (x) {
        if (!failed) failed = `The kept kubeconfig ${e.context} did not sign in: ${x.message}`;
      }
    }
    if (failed) { setState({ phase: 'out', notice: failed }); return; }
    setState({ phase: 'out' });
  }, []);
  useEffect(() => { check(); }, [check]);
  // A sign-in that ends on the way is made again with a kept kubeconfig.
  // Polls that fail at once sign in once.
  const again = useRef(null);
  // Only while signed in: a late answer after signing out does not sign
  // in again.
  const phase = useRef(state.phase);
  phase.current = state.phase;
  useEffect(() => onSignedOut(() => {
    if (phase.current !== 'in' || again.current) return;
    again.current = check().finally(() => { again.current = null; });
  }), [check]);
  const [adding, setAdding] = useState(false);

  if (state.phase === 'loading') return <div className="login"><p className="muted">Signing in…</p></div>;
  if (state.phase === 'error') {
    return (
      <div className="login"><div className="login-card">
        <Brand big />
        <p className="error">The backend cannot be reached: {state.error}</p>
        <button className="primary" onClick={check}><Icon name="refresh" size={14} /> Try again</button>
      </div></div>
    );
  }
  // switched takes a new session: another user or cluster, so the pages
  // start afresh, in its namespace.
  const switched = (s, { keepRoute = false } = {}) => {
    setAdding(false);
    setState({ phase: 'in', session: s });
    if (!keepRoute) navigate(s.namespace ? nsPath(s.namespace) : '/', { replace: true });
  };
  if (state.phase === 'out') {
    return <SignIn notice={state.notice} onSignedIn={(s) => switched(s, { keepRoute: location.pathname !== '/' })} />;
  }
  if (adding) return <SignIn adding onCancel={() => setAdding(false)} onSignedIn={(s) => switched(s)} />;
  const session = state.session;
  const signOut = async () => {
    phase.current = 'out';
    setState({ phase: 'out', notice: keptList().length ? 'Signed out. The kubeconfigs kept in this browser stay until you forget them.' : '' });
    navigate('/', { replace: true });
    try { await auth.logout(); } catch { /* the cookie ends anyway */ }
  };
  return (
    <NamespacesProvider key={session.ref + session.expires} session={session}>
      <Shell key={session.ref} route={route} navigate={navigate} session={session} onSignOut={signOut}
        onSwitch={(s) => switched(s)} onAdd={() => setAdding(true)}>
        {route.view === 'overview' && <Overview navigate={navigate} session={session} />}
        {route.view === 'namespaces' && <Namespaces navigate={navigate} />}
        {route.view === 'sandboxes' && <Sandboxes key={route.ns} route={route} navigate={navigate} session={session} />}
        {route.view === 'templates' && <Templates key={route.ns} route={route} navigate={navigate} />}
        {route.view === 'credentials' && <Credentials key={route.ns} route={route} navigate={navigate} />}
        {route.view === 'secrets' && <Secrets key={route.ns} route={route} navigate={navigate} />}
        {route.view === 'access' && <Access key={route.ns} route={route} navigate={navigate} session={session} />}
        {route.view === 'nodes' && <Nodes route={route} navigate={navigate} />}
      </Shell>
    </NamespacesProvider>
  );
}

function Brand({ big }) {
  return (
    <span className={big ? 'login-brand' : 'brand-inner'}>
      <BrandMark size={big ? 36 : 26} />
      <span className={big ? 'login-name' : 'brand-name'}>Fe<b>OS</b></span>
      <span className="brand-tag">sandboxes · admin</span>
    </span>
  );
}

function Shell({ route, navigate, session, onSignOut, onSwitch, onAdd, children }) {
  const nss = useNamespaces();
  // The namespace the side bar's tenant section is about: the route's, or
  // the last one chosen.
  const [lastNs, setLastNs] = useState(() => sessionStorage.getItem('feos-admin-ns') || session.namespace || '');
  useEffect(() => {
    if (route.ns && route.ns !== ALL) {
      setLastNs(route.ns);
      try { sessionStorage.setItem('feos-admin-ns', route.ns); } catch { /* none */ }
    }
  }, [route.ns]);
  const ns = route.ns || lastNs || ALL;
  const nav = (to, icon, label, on) => (
    <Link to={to} navigate={navigate} className={'nav-item' + (on ? ' on' : '')}><Icon name={icon} size={16} /> {label}</Link>
  );
  const kindOn = (kind) => route.view === kind;
  return (
    <div className="app">
      <aside className="sidebar">
        <Link to="/" navigate={navigate} className="brand"><Brand /></Link>
        {nav('/', 'dashboard', 'Overview', route.view === 'overview')}
        {nav('/namespaces', 'building', 'Namespaces', route.view === 'namespaces')}
        <div className="nav-label">
          Namespace <span className="nav-ns mono" title={ns === ALL ? 'all namespaces' : ns}>{ns === ALL ? 'all' : ns}</span>
        </div>
        {nav(nsPath(ns, 'sandboxes'), 'box', 'Sandboxes', kindOn('sandboxes'))}
        {nav(nsPath(ns === ALL ? lastNs || ALL : ns, 'templates'), 'layers', 'Templates', kindOn('templates'))}
        {nav(nsPath(ns === ALL ? lastNs || ALL : ns, 'credentials'), 'key', 'HTTP credentials', kindOn('credentials'))}
        {nav(nsPath(ns === ALL ? lastNs || ALL : ns, 'secrets'), 'lock', 'Secrets', kindOn('secrets'))}
        {nav(nsPath(ns === ALL ? lastNs || ALL : ns, 'access'), 'users', 'Access', kindOn('access'))}
        <div className="nav-label">Cluster</div>
        {nav('/nodes', 'server', 'Nodes', route.view === 'nodes')}
        <span className="spacer" />
        <a href="/docs/" target="_blank" rel="noopener" className="nav-item" title="How the sandboxes work, in a new tab">
          <Icon name="book" size={16} /> Architecture <Icon name="link" size={12} />
        </a>
      </aside>
      <div className="main">
        <header className="topbar">
          <NsSwitcher route={route} navigate={navigate} current={ns} nss={nss} />
          <span className="spacer" />
          <UserMenu session={session} onSignOut={onSignOut} onSwitch={onSwitch} onAdd={onAdd} />
        </header>
        <main className="content">{children}</main>
      </div>
    </div>
  );
}

// NsSwitcher picks the namespace: from the cluster's list, or typed in by
// a person who may not list namespaces.
function NsSwitcher({ route, navigate, current, nss }) {
  const [open, setOpen] = useState(false);
  const [q, setQ] = useState('');
  const [showSystem, setShowSystem] = useState(false);
  const ref = useRef(null);
  useEffect(() => {
    if (!open) return undefined;
    const close = (e) => { if (ref.current && !ref.current.contains(e.target)) setOpen(false); };
    document.addEventListener('mousedown', close);
    return () => document.removeEventListener('mousedown', close);
  }, [open]);
  const kind = ['sandboxes', 'templates', 'credentials', 'secrets', 'access'].includes(route.view) ? route.view : 'sandboxes';
  const go = (ns) => {
    setOpen(false);
    setQ('');
    if (ns !== ALL) nss.remember(ns);
    navigate(nsPath(ns, ns === ALL ? 'sandboxes' : kind));
  };
  const names = nss.names.filter((n) => (showSystem || !isSystem(n) || n === current) && n.includes(q.trim()));
  const typed = q.trim();
  const valid = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/.test(typed);
  return (
    <div className="switcher" ref={ref}>
      <button className={'switch' + (open ? ' on' : '')} onClick={() => setOpen(!open)}>
        <Icon name="building" size={15} />
        <span className="switch-name mono">{current === ALL ? 'all namespaces' : current}</span>
        <Icon name="chevronDown" size={14} />
      </button>
      {open && (
        <div className="switch-menu">
          <input autoFocus className="switch-filter" placeholder={nss.canList ? 'Filter namespaces…' : 'Type a namespace…'}
            value={q} onChange={(e) => setQ(e.target.value)}
            onKeyDown={(e) => { if (e.key === 'Enter' && valid) go(names.includes(typed) || !nss.canList ? typed : names[0] || typed); }} />
          <div className="switch-list">
            <button className={'switch-item' + (current === ALL ? ' on' : '')} onClick={() => go(ALL)}>
              <Icon name="layers" size={14} /> all namespaces
            </button>
            {names.map((n) => (
              <button key={n} className={'switch-item' + (n === current ? ' on' : '')} onClick={() => go(n)}>
                <Icon name="building" size={14} /> <span className="mono">{n}</span>
                {n === nss.contextNs && <span className="chip">context</span>}
              </button>
            ))}
            {typed && valid && !names.includes(typed) && (
              <button className="switch-item" onClick={() => go(typed)}>
                <Icon name="arrowRight" size={14} /> open <span className="mono">{typed}</span>
              </button>
            )}
          </div>
          <div className="switch-foot small muted">
            {nss.canList === false
              ? 'Your user may not list namespaces: type the one to open.'
              : <label className="check"><input type="checkbox" checked={showSystem} onChange={(e) => setShowSystem(e.target.checked)} /> show system namespaces</label>}
          </div>
        </div>
      )}
    </div>
  );
}
