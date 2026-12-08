// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import React, { useEffect, useState } from 'react';
import { auth } from '../api.js';
import { Icon } from '../Icon.jsx';
import { Ago, BrandMark, ErrBox } from '../components.jsx';
import { available, devicePublic, forget, hostOf, keep, list, shortUser, unseal } from '../vault.js';

// SignIn signs in with a kubeconfig this browser keeps (vault.js), or
// takes a new one, pasted or as a file, and one of its contexts. A new
// kubeconfig goes to the backend once, which keeps only the chosen
// context's credentials, in its memory, for the session; kept, the
// browser holds only its seal. adding: from the user menu, to add one
// more (onCancel goes back).
export function SignIn({ notice, onSignedIn, onCancel, adding = false }) {
  const [kept, setKept] = useState(list);
  const canKeep = available();
  const [remember, setRemember] = useState(canKeep);
  const [text, setText] = useState('');
  const [contexts, setContexts] = useState(null);
  const [chosen, setChosen] = useState('');
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState('');
  const [drag, setDrag] = useState(false);

  const readFile = async (f) => {
    if (!f) return;
    if (f.size > 1 << 20) { setErr('That file is larger than 1 MiB: no kubeconfig.'); return; }
    setText(await f.text());
    setContexts(null);
    setErr('');
  };

  useEffect(() => {
    const on = () => setKept(list());
    window.addEventListener('feos-admin-kubeconfigs', on);
    return () => window.removeEventListener('feos-admin-kubeconfigs', on);
  }, []);

  const login = async (ctx) => {
    setBusy(true);
    setErr('');
    try {
      const device = remember ? await devicePublic() : '';
      const s = await auth.login(text, ctx, device);
      if (s.seal) keep(s);
      delete s.seal;
      setText('');
      onSignedIn(s);
    } catch (e) {
      setErr(e.message);
    } finally {
      setBusy(false);
    }
  };

  const next = async (e) => {
    e.preventDefault();
    setBusy(true);
    setErr('');
    try {
      const { contexts: cs } = await auth.contexts(text);
      const usable = cs.filter((c) => !c.problem);
      if (cs.length === 1 && usable.length === 1) { setBusy(false); await login(usable[0].name); return; }
      setContexts(cs);
      setChosen((usable.find((c) => c.current) || usable[0] || {}).name || '');
    } catch (e2) {
      setErr(e2.message);
    } finally {
      setBusy(false);
    }
  };

  const useKept = async (e) => {
    setBusy(true);
    setErr('');
    try {
      onSignedIn(await unseal(e));
    } catch (e2) {
      setErr(e2.message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="login">
      <div className="login-card wide">
        <div className="login-brand"><BrandMark size={36} /> <span className="login-name">Fe<b>OS</b></span>
          <span className="brand-tag">sandboxes · admin</span>
          {onCancel && <><span className="spacer" /><button className="ghost" onClick={onCancel}><Icon name="x" size={14} /> Cancel</button></>}</div>
        {adding
          ? <p className="muted">Add a kubeconfig. Kept in this browser, it shows in the user menu to switch to.</p>
          : <p className="muted">Sign in with a kubeconfig of the cluster. What you see and may change is what its
            user's RBAC allows: the namespaces are the tenants.</p>}
        {notice && <div className="notice">{notice}</div>}
        {!adding && kept.length > 0 && !contexts && (
          <div>
            <div className="field-label">Kept in this browser</div>
            <div className="ctx-list">
              {kept.map((e) => (
                <div key={e.ref} className="ctx kept">
                  <Icon name="key" size={15} />
                  <button className="kept-main" disabled={busy} onClick={() => useKept(e)}>
                    <b className="mono">{e.context}</b>
                    <span className="small muted mono">{shortUser(e.user)} · {hostOf(e.server)}</span>
                    <span className="small muted">used <Ago t={e.used} /></span>
                  </button>
                  <button className="ghost icon-btn" title="Forget it in this browser" onClick={() => forget(e.ref)}><Icon name="trash" size={13} /></button>
                </div>
              ))}
            </div>
            <div className="or"><span>or a new one</span></div>
          </div>
        )}
        {!contexts && (
          <form onSubmit={next}>
            <div className={'drop' + (drag ? ' on' : '')}
              onDragOver={(e) => { e.preventDefault(); setDrag(true); }} onDragLeave={() => setDrag(false)}
              onDrop={(e) => { e.preventDefault(); setDrag(false); readFile(e.dataTransfer.files[0]); }}>
              <textarea className="mono kubeconfig" spellCheck={false} autoComplete="off" value={text}
                onChange={(e) => { setText(e.target.value); setContexts(null); }}
                placeholder={'apiVersion: v1\nkind: Config\nclusters: …\n\nPaste a kubeconfig, or drop its file here.'} />
            </div>
            <div className="row">
              <label className="button ghost">
                <Icon name="file" size={14} /> Choose file…
                <input type="file" hidden onChange={(e) => readFile(e.target.files[0])} />
              </label>
              <span className="spacer" />
              <RememberBox canKeep={canKeep} remember={remember} setRemember={setRemember} />
              <button className="primary" disabled={busy || !text.trim()}>
                <Icon name="login" size={14} /> {busy ? 'Checking…' : 'Continue'}
              </button>
            </div>
          </form>
        )}
        {contexts && (
          <div>
            <div className="field-label">Context</div>
            <div className="ctx-list">
              {contexts.map((c) => (
                <label key={c.name} className={'ctx' + (c.problem ? ' disabled' : '') + (chosen === c.name ? ' on' : '')}>
                  <input type="radio" name="ctx" disabled={!!c.problem} checked={chosen === c.name} onChange={() => setChosen(c.name)} />
                  <div>
                    <div><b className="mono">{c.name}</b> {c.current && <span className="chip">current</span>}</div>
                    <div className="small muted mono">{c.server}{c.namespace ? ' · ns ' + c.namespace : ''} · user {c.user}</div>
                    {c.problem && <div className="small warn">{c.problem}</div>}
                  </div>
                </label>
              ))}
            </div>
            <div className="row">
              <button className="ghost" onClick={() => setContexts(null)}><Icon name="arrowLeft" size={14} /> Back</button>
              <span className="spacer" />
              <RememberBox canKeep={canKeep} remember={remember} setRemember={setRemember} />
              <button className="primary" disabled={busy || !chosen} onClick={() => login(chosen)}>
                <Icon name="login" size={14} /> {busy ? 'Signing in…' : 'Sign in'}
              </button>
            </div>
          </div>
        )}
        <ErrBox err={err} />
        <p className="small muted fine">
          The backend runs no command and reads no file for a kubeconfig: a user whose credentials come from
          <span className="mono"> exec</span> (e.g. <span className="mono">aws eks get-token</span>, kubelogin) cannot sign in here.
          Use a token or a client certificate, e.g. of a service account:
          <span className="mono"> kubectl create token &lt;sa&gt; --duration 12h</span>.
        </p>
        {canKeep && (
          <p className="small muted fine">
            A kept kubeconfig is never in this browser as such: the backend seals it to a key this browser made and no
            script can read out, and the browser keeps only the seal. A seal copied elsewhere opens nothing.
          </p>
        )}
      </div>
    </div>
  );
}

function RememberBox({ canKeep, remember, setRemember }) {
  if (!canKeep) return <span className="small muted" title="needs WebCrypto and IndexedDB over HTTPS">not kept in this browser</span>;
  return (
    <label className="check small" title="The backend seals the kubeconfig to a key of this browser that no script can read out; the browser keeps only the seal.">
      <input type="checkbox" checked={remember} onChange={(e) => setRemember(e.target.checked)} /> keep it in this browser
    </label>
  );
}
