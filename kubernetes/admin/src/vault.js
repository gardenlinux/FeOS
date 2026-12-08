// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import { auth } from './api.js';

// The kubeconfigs this browser keeps. It never holds one: the backend
// seals the kubeconfig (AES-GCM, under a key only it has) together with
// the public key of this browser's device key, and the browser keeps the
// seal. The device key is an ECDSA P-256 key pair that WebCrypto made
// non-extractable: no script, not even this page's, can read its private
// key, only use it here. To sign in with a seal, the browser signs a
// fresh challenge of the backend with it (internal/admin/seal.go). A seal
// copied out of this browser opens nothing.

const DB = 'feos-admin';
const STORE = 'keys';
const KEY = 'device';
const LIST = 'feos-admin-kubeconfigs';
// UNSEAL_PREFIX is what the signature covers before the challenge.
const UNSEAL_PREFIX = 'feos-admin unseal v1\n';

export function available() {
  return !!(window.isSecureContext && window.crypto && crypto.subtle && window.indexedDB);
}

function idb(mode, fn) {
  return new Promise((resolve, reject) => {
    const open = indexedDB.open(DB, 1);
    open.onupgradeneeded = () => open.result.createObjectStore(STORE);
    open.onerror = () => reject(open.error);
    open.onsuccess = () => {
      const tx = open.result.transaction(STORE, mode);
      const req = fn(tx.objectStore(STORE));
      tx.oncomplete = () => { resolve(req && req.result); open.result.close(); };
      tx.onerror = () => { reject(tx.error); open.result.close(); };
    };
  });
}

let device = null;

// deviceKey is this browser's key pair, made once.
async function deviceKey() {
  if (device) return device;
  let pair = await idb('readonly', (s) => s.get(KEY));
  if (!pair) {
    pair = await crypto.subtle.generateKey({ name: 'ECDSA', namedCurve: 'P-256' }, false, ['sign', 'verify']);
    await idb('readwrite', (s) => s.put(pair, KEY));
  }
  device = pair;
  return pair;
}

const b64 = (buf) => btoa(String.fromCharCode(...new Uint8Array(buf)));

// devicePublic is the device key's public half, PKIX DER in base64.
export async function devicePublic() {
  const pair = await deviceKey();
  return b64(await crypto.subtle.exportKey('spki', pair.publicKey));
}

// list are the kept kubeconfigs: what to show of each, and its seal.
export function list() {
  try {
    const l = JSON.parse(localStorage.getItem(LIST) || '[]');
    return Array.isArray(l) ? l : [];
  } catch {
    return [];
  }
}

function save(l) {
  localStorage.setItem(LIST, JSON.stringify(l));
  window.dispatchEvent(new Event('feos-admin-kubeconfigs'));
}

// keep adds a sign-in's seal to the list, in place of one of the same
// context and user.
export function keep(info) {
  if (!info.seal) return;
  const entry = {
    ref: info.ref, context: info.context, user: info.user, server: info.server, namespace: info.namespace || '',
    seal: info.seal, sealExpires: info.sealExpires, added: new Date().toISOString(), used: new Date().toISOString(),
  };
  save([entry, ...list().filter((e) => e.ref !== info.ref)]);
}

export function forget(ref) {
  save(list().filter((e) => e.ref !== ref));
}

// forgetAll forgets every kept kubeconfig and the device key: the seals
// it made can never be used again.
export async function forgetAll() {
  save([]);
  device = null;
  if (available()) await idb('readwrite', (s) => s.delete(KEY));
}

function touch(ref) {
  save(list().map((e) => (e.ref === ref ? { ...e, used: new Date().toISOString() } : e)));
}

// lastUsed is the kept kubeconfig used last.
export function lastUsed() {
  return [...list()].sort((a, b) => (b.used || '').localeCompare(a.used || ''))[0] || null;
}

// unseal signs in with a kept kubeconfig.
export async function unseal(entry) {
  const pair = await deviceKey();
  const { challenge } = await auth.challenge();
  const sig = await crypto.subtle.sign({ name: 'ECDSA', hash: 'SHA-256' }, pair.privateKey,
    new TextEncoder().encode(UNSEAL_PREFIX + challenge));
  const session = await auth.unseal(entry.seal, challenge, b64(sig));
  touch(entry.ref);
  return session;
}

// shortUser is how a user reads in little room: a service account as
// sa:<namespace>/<name>.
export function shortUser(u) {
  const m = /^system:serviceaccount:([^:]+):(.+)$/.exec(u || '');
  return m ? `sa:${m[1]}/${m[2]}` : u || '';
}

export function hostOf(u) {
  try { return new URL(u).host; } catch { return u || ''; }
}
