// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// What the views know of Secrets and HTTP credentials, apart from React. A
// list of Secrets comes with its keys and without its values (the
// backend's redactSecrets); one Secret's GET has them.

import { NAME, params } from './sandboxes.js';

export const PULL = 'kubernetes.io/dockerconfigjson';
export const DOCKER_KEY = '.dockerconfigjson';

// KEY is a valid key of a Secret.
export const KEY = /^[-._a-zA-Z0-9]+$/;

// b64 encodes text as UTF-8 in base64, as a Secret's data holds it.
export function b64(text) {
  const bytes = new TextEncoder().encode(text);
  let bin = '';
  for (const b of bytes) bin += String.fromCharCode(b);
  return btoa(bin);
}

// unb64 decodes a value of a Secret's data; binary is shown as it decodes.
export function unb64(v) {
  const bin = atob(v || '');
  const bytes = Uint8Array.from(bin, (c) => c.charCodeAt(0));
  return new TextDecoder().decode(bytes);
}

export function typeWords(t) {
  if (!t || t === 'Opaque') return 'Opaque';
  if (t === PULL) return 'pull secret';
  return t.replace(/^kubernetes\.io\//, '');
}

// dockerConfig is a pull secret's .dockerconfigjson for one registry.
export function dockerConfig(registry, username, password) {
  return JSON.stringify({ auths: { [registry]: { username, password, auth: b64(username + ':' + password) } } });
}

// refsOf are the Secret keys an HTTP credential's auth names.
export function refsOf(c) {
  if (!c) return [];
  if (c.bearer) return [c.bearer];
  if (c.basic) return [c.basic.passwordRef];
  return (c.headers || []).map((h) => h.secretRef);
}

// usesOf says which HTTP credentials, templates and sandboxes name a
// Secret: in a credential's auth or as a pull secret.
export function usesOf(name, { credentials = [], templates = [], sandboxes = [] }) {
  const pulls = (p) => ((p && p.imagePullSecrets) || []).some((x) => x.name === name);
  return {
    credentials: credentials.filter((b) => refsOf(b.spec && b.spec.auth).some((r) => r.name === name)).map((b) => b.metadata.name),
    templates: templates.filter((t) => pulls(t.spec)).map((t) => t.metadata.name),
    sandboxes: sandboxes.filter((s) => pulls(params(s))).map((s) => s.metadata.name),
  };
}

// A secret form: its name, its type, and rows of keys, each with a value
// or null for one left as it is (from: the key it had).
export function emptySecretForm() {
  return { name: '', type: 'Opaque', rows: [{ key: '', value: '', from: '' }], registry: '', username: '', password: '' };
}

export function secretToForm(s) {
  return {
    ...emptySecretForm(),
    name: s.metadata.name,
    type: s.type || 'Opaque',
    rows: Object.keys(s.data || {}).sort().map((k) => ({ key: k, value: null, from: k })),
  };
}

// formToData is a Secret's data from a form, over the data it had: a row
// left as it is keeps its value under its (new) key.
export function formToData(f, had = {}) {
  const errs = [];
  if (!NAME.test(f.name)) errs.push('the name: lower-case letters, digits and dashes');
  if (f.type === PULL) {
    const any = f.registry || f.username || f.password;
    if (!any) {
      if (had[DOCKER_KEY]) return { data: { [DOCKER_KEY]: had[DOCKER_KEY] }, errs };
      errs.push('a pull secret needs a registry, a user and a password');
      return { data: {}, errs };
    }
    if (!f.registry || !f.username || !f.password) errs.push('a pull secret needs a registry, a user and a password');
    return { data: { [DOCKER_KEY]: b64(dockerConfig(f.registry.trim(), f.username, f.password)) }, errs };
  }
  const data = {};
  for (const r of f.rows) {
    const k = r.key.trim();
    if (!k && (r.value == null || r.value === '')) continue;
    if (!KEY.test(k)) { errs.push(`the key "${k}": letters, digits, ".", "-" and "_"`); continue; }
    if (k in data) { errs.push(`the key ${k} twice`); continue; }
    data[k] = r.value == null ? had[r.from] || '' : b64(r.value);
  }
  if (Object.keys(data).length === 0) errs.push('a Secret needs a key');
  return { data, errs };
}

// The HTTP credential form. Its auth's secret part is a ref: a key of an
// existing Secret, or a new value, which goes into the credential's own
// Secret, <name>-auth.

export const authSecret = (name) => name + '-auth';

const newRef = () => ({ source: 'new', secret: '', key: '', value: '' });
const fromRef = (r) => ({ source: 'existing', secret: r.name, key: r.key, value: '' });

export function emptyCredentialForm() {
  return {
    name: '', upstream: '', mode: 'Name', paths: '', caPEM: '',
    kind: 'bearer', bearer: newRef(), headers: [{ name: 'X-API-Key', ref: newRef() }], user: '', password: newRef(),
  };
}

export function credentialToForm(b) {
  const s = b.spec || {};
  const c = s.auth || {};
  const f = {
    ...emptyCredentialForm(), name: b.metadata.name, upstream: s.upstream || '', mode: s.mode || 'Name',
    paths: (s.paths || []).join('\n'), caPEM: s.caPEM || '',
  };
  if (c.bearer) { f.kind = 'bearer'; f.bearer = fromRef(c.bearer); }
  else if (c.basic) { f.kind = 'basic'; f.user = c.basic.user; f.password = fromRef(c.basic.passwordRef); }
  else if (c.headers) { f.kind = 'headers'; f.headers = c.headers.map((h) => ({ name: h.name, ref: fromRef(h.secretRef) })); }
  return f;
}

// keyFor is the key a new value of a header takes in the credential's
// Secret.
const keyFor = (header) => header.toLowerCase().replace(/[^-._a-z0-9]/g, '-') || 'header';

const UPSTREAM = /^https:\/\/[^/?#@]+$/;
const HEADER = /^[!#$%&'*+.^_`|~0-9A-Za-z-]+$/;

// formToCredential is an HTTPCredential's spec from a form, the new
// values for the credential's own Secret (key → text), and what is wrong.
export function formToCredential(f) {
  const errs = [];
  const values = {};
  const secret = authSecret(f.name);
  if (!NAME.test(f.name)) errs.push('the name: lower-case letters, digits and dashes');
  const upstream = f.upstream.trim().replace(/\/+$/, '');
  if (!UPSTREAM.test(upstream)) errs.push('the upstream: https://host[:port], without a path');
  else if (f.mode === 'Intercept' && /:\d+$/.test(upstream) && !upstream.endsWith(':443')) errs.push('an intercepted upstream is on port 443');
  const ref = (r, key, what) => {
    if (r.source === 'new') {
      if (!r.value) errs.push(`${what}: a value`);
      else if (key in values && values[key] !== r.value) errs.push(`${what}: the key ${key} twice`);
      values[key] = r.value;
      return { name: secret, key };
    }
    if (!r.secret || !r.key) errs.push(`${what}: a Secret and its key`);
    return { name: r.secret, key: r.key };
  };
  let auth;
  if (f.kind === 'bearer') auth = { bearer: ref(f.bearer, 'token', 'the token') };
  else if (f.kind === 'basic') {
    if (!f.user) errs.push('the user');
    auth = { basic: { user: f.user, passwordRef: ref(f.password, 'password', 'the password') } };
  } else {
    if (f.headers.length === 0) errs.push('a header');
    const seen = new Set();
    auth = {
      headers: f.headers.map((h) => {
        const n = h.name.trim();
        if (!HEADER.test(n)) errs.push(`the header "${n}"`);
        if (seen.has(n.toLowerCase())) errs.push(`the header ${n} twice`);
        seen.add(n.toLowerCase());
        return { name: n, secretRef: ref(h.ref, keyFor(n), `the header ${n || '…'}`) };
      }),
    };
  }
  const spec = { upstream, mode: f.mode, auth };
  const paths = f.paths.split(/[\n,]/).map((x) => x.trim()).filter(Boolean);
  for (const p of paths) if (!p.startsWith('/')) errs.push(`the path "${p}" starts with /`);
  if (paths.length) spec.paths = paths;
  if (f.caPEM.trim()) {
    if (!f.caPEM.includes('-----BEGIN CERTIFICATE-----')) errs.push('the CA: PEM certificates');
    spec.caPEM = f.caPEM.trim() + '\n';
  }
  return { spec, values, secret, errs };
}

// whereCalled is where a sandbox reaches an HTTP credential.
export function whereCalled(b) {
  if (b.spec && b.spec.mode === 'Intercept') return `${b.spec.upstream}/… (intercepted)`;
  return `http://${b.metadata.name}/…`;
}
