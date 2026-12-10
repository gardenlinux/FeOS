// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// The backend's API: the sign-in (/auth), the cluster's API server passed
// through with the session's credentials (/api/kube), and the sandbox API
// (/api/sandbox-api). Every call carries the header that the backend
// requires against cross-site requests.

const HEADERS = { 'X-Feos-Admin': '1' };

export class ApiError extends Error {
  constructor(status, message, reason) {
    super(message);
    this.status = status;
    this.reason = reason || '';
  }
}

let signedOut = () => {};
// onSignedOut sets what happens once a call is answered 401.
export function onSignedOut(fn) { signedOut = fn; }

async function call(method, url, body, contentType = 'application/json') {
  const init = { method, headers: { ...HEADERS }, credentials: 'same-origin' };
  if (body !== undefined) {
    init.headers['Content-Type'] = contentType;
    init.body = typeof body === 'string' ? body : JSON.stringify(body);
  }
  let res;
  try {
    res = await fetch(url, init);
  } catch (e) {
    throw new ApiError(0, 'the backend cannot be reached: ' + e.message);
  }
  if (res.status === 204) return null;
  const text = await res.text();
  let data = null;
  try { data = text ? JSON.parse(text) : null; } catch { data = null; }
  if (!res.ok) {
    if (res.status === 401 && url.startsWith('/api/')) signedOut();
    const msg = (data && (data.message || data.error)) || text || res.statusText;
    throw new ApiError(res.status, msg, data && data.reason);
  }
  return data;
}

export const auth = {
  session: () => call('GET', '/auth/session'),
  contexts: (kubeconfig) => call('POST', '/auth/contexts', { kubeconfig }),
  login: (kubeconfig, context, device) => call('POST', '/auth/login', { kubeconfig, context, device: device || undefined }),
  challenge: () => call('GET', '/auth/challenge'),
  unseal: (seal, challenge, signature) => call('POST', '/auth/unseal', { seal, challenge, signature }),
  logout: () => call('POST', '/auth/logout'),
};

export const GROUP = 'sandbox.feos.neonephos.org';
export const VERSION = 'v1alpha1';

// res is the path of a kind of the sandboxes' group: in a namespace, or
// across all of them when ns is empty.
export function res(plural, ns = '', name = '') {
  let p = `/apis/${GROUP}/${VERSION}/`;
  if (ns) p += `namespaces/${encodeURIComponent(ns)}/`;
  p += plural;
  if (name) p += '/' + encodeURIComponent(name);
  return p;
}

// core is the path of a kind of the core group.
export function core(plural, ns = '', name = '') {
  let p = '/api/v1/';
  if (ns) p += `namespaces/${encodeURIComponent(ns)}/`;
  p += plural;
  if (name) p += '/' + encodeURIComponent(name);
  return p;
}

const K = (p) => '/api/kube' + p;

export const kube = {
  get: (p) => call('GET', K(p)),
  list: async (p) => ((await call('GET', K(p))) || {}).items || [],
  create: (p, obj) => call('POST', K(p), obj),
  replace: (p, obj) => call('PUT', K(p), obj),
  mergePatch: (p, obj) => call('PATCH', K(p), obj, 'application/merge-patch+json'),
  del: (p) => call('DELETE', K(p)),
  // can asks whether the person may do verb on a resource, or on the one
  // of that name (a SelfSubjectAccessReview).
  can: async (verb, resource, ns = '', group = GROUP, subresource = '', name = '') => {
    const r = await call('POST', K('/apis/authorization.k8s.io/v1/selfsubjectaccessreviews'), {
      apiVersion: 'authorization.k8s.io/v1', kind: 'SelfSubjectAccessReview',
      spec: { resourceAttributes: { verb, group, resource, namespace: ns || undefined, subresource: subresource || undefined, name: name || undefined } },
    });
    return !!(r && r.status && r.status.allowed);
  },
};

// issueKubeconfig makes a kubeconfig of a service account, with a token
// of the given life, for the session's cluster.
export const issueKubeconfig = (namespace, serviceAccount, seconds) =>
  call('POST', '/api/kubeconfig', { namespace, serviceAccount, seconds });

export const RBAC = 'rbac.authorization.k8s.io';

// rbac is the path of a namespace's role bindings.
export function rbac(ns, name = '') {
  return `/apis/${RBAC}/v1/namespaces/${encodeURIComponent(ns)}/rolebindings` + (name ? '/' + encodeURIComponent(name) : '');
}

function sandboxAPIPath(ns, name, rest, sa, query = {}) {
  const q = new URLSearchParams({ sa, ...query });
  return `/api/sandbox-api/${encodeURIComponent(ns)}/${encodeURIComponent(name)}/${rest}?${q}`;
}

const filePath = (p) => p.replace(/^\/+/, '').split('/').map(encodeURIComponent).join('/');

// SELF is the service account "sa" of a sandbox API's call that names the
// person's own, when they signed in as one (the backend's selfSA).
export const SELF = '@self';

// sandboxAPI: calls into a sandbox, as a service account of its namespace,
// or as the person's own (SELF).
export const sandboxAPI = {
  exec: (ns, name, sa, command, timeout) => call('POST', sandboxAPIPath(ns, name, 'exec', sa), { command, timeout: timeout || undefined }),
  dir: (ns, name, sa, path) => call('GET', sandboxAPIPath(ns, name, 'dirs/' + filePath(path), sa)),
  read: (ns, name, sa, path) => call('GET', sandboxAPIPath(ns, name, 'files/' + filePath(path), sa)),
  write: (ns, name, sa, path, content) => call('PUT', sandboxAPIPath(ns, name, 'files/' + filePath(path), sa), content, 'application/octet-stream'),
  processes: (ns, name, sa) => call('GET', sandboxAPIPath(ns, name, 'processes', sa)),
};
