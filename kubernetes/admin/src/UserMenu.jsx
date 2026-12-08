// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import React, { useEffect, useRef, useState } from 'react';
import { Icon } from './Icon.jsx';
import { ArmButton, ErrBox, useTheme } from './components.jsx';
import { fmtDate } from './format.js';
import { forget, forgetAll, hostOf, list, shortUser, unseal } from './vault.js';

// UserMenu is who is signed in, the kubeconfigs this browser keeps to
// switch between, adding one, the theme and signing out.
export function UserMenu({ session, onSignOut, onSwitch, onAdd }) {
  const [open, setOpen] = useState(false);
  const [kept, setKept] = useState(list);
  const [busy, setBusy] = useState('');
  const [err, setErr] = useState('');
  const [theme, toggleTheme] = useTheme();
  const ref = useRef(null);
  useEffect(() => {
    const on = () => setKept(list());
    window.addEventListener('feos-admin-kubeconfigs', on);
    return () => window.removeEventListener('feos-admin-kubeconfigs', on);
  }, []);
  useEffect(() => {
    if (!open) return undefined;
    const close = (e) => { if (ref.current && !ref.current.contains(e.target)) setOpen(false); };
    const esc = (e) => { if (e.key === 'Escape') setOpen(false); };
    document.addEventListener('mousedown', close);
    document.addEventListener('keydown', esc);
    return () => { document.removeEventListener('mousedown', close); document.removeEventListener('keydown', esc); };
  }, [open]);

  const switchTo = async (e) => {
    if (e.ref === session.ref) { setOpen(false); return; }
    setBusy(e.ref);
    setErr('');
    try {
      const s = await unseal(e);
      setOpen(false);
      onSwitch(s);
    } catch (x) {
      setErr(`${e.context}: ${x.message}`);
    } finally {
      setBusy('');
    }
  };
  const user = shortUser(session.user);
  const isKept = kept.some((e) => e.ref === session.ref);
  return (
    <div className="usermenu" ref={ref}>
      <button className={'user-btn' + (open ? ' on' : '')} onClick={() => setOpen(!open)} title={session.user}>
        <span className="avatar">{initial(user)}</span>
        <span className="user-text">
          <span className="user-name mono">{user}</span>
          <span className="user-ctx">{session.context} · {hostOf(session.server)}</span>
        </span>
        <Icon name="chevronDown" size={14} />
      </button>
      {open && (
        <div className="menu">
          <div className="menu-head">
            <div className="mono strong break">{session.user}</div>
            <div className="small muted break">{session.server}</div>
            {session.groups && session.groups.length > 0 && (
              <div className="small muted break">groups: {session.groups.filter((g) => g !== 'system:authenticated').join(', ')}</div>)}
            {!isKept && <div className="small warn">not kept in this browser</div>}
          </div>
          <div className="menu-label">Kubeconfigs in this browser</div>
          {kept.length === 0 && <div className="menu-empty small muted">None kept yet.</div>}
          {kept.map((e) => (
            <div key={e.ref} className={'menu-kc' + (e.ref === session.ref ? ' on' : '')}>
              <button className="menu-item" onClick={() => switchTo(e)} disabled={!!busy}
                title={`${e.user}\n${e.server}\nkept until ${fmtDate(e.sealExpires)}`}>
                <Icon name={e.ref === session.ref ? 'check' : busy === e.ref ? 'refresh' : 'key'} size={14} />
                <span className="menu-kc-text">
                  <span className="mono">{e.context}</span>
                  <span className="small muted mono">{shortUser(e.user)} · {hostOf(e.server)}</span>
                </span>
              </button>
              <button className="ghost icon-btn" title="Forget it in this browser" onClick={() => forget(e.ref)}><Icon name="x" size={13} /></button>
            </div>
          ))}
          <ErrBox err={err} />
          <button className="menu-item" onClick={() => { setOpen(false); onAdd(); }}><Icon name="plus" size={14} /> Add a kubeconfig…</button>
          <div className="menu-sep" />
          <button className="menu-item" onClick={toggleTheme}>
            <Icon name={theme === 'dark' ? 'sun' : 'moon'} size={14} /> {theme === 'dark' ? 'Light' : 'Dark'} theme
          </button>
          <button className="menu-item" onClick={() => { setOpen(false); onSignOut(); }}><Icon name="logout" size={14} /> Sign out</button>
          {kept.length > 0 && (
            <ArmButton className="menu-item danger" armedText="Forget every kubeconfig and sign out?"
              onClick={async () => { await forgetAll(); setOpen(false); onSignOut(); }}>
              <Icon name="trash" size={14} /> Forget all and sign out
            </ArmButton>
          )}
        </div>
      )}
    </div>
  );
}

function initial(u) {
  const s = (u || '?').replace(/^sa:[^/]*\//, '');
  return s.charAt(0).toUpperCase();
}
