// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

// The UI's routes. A namespace is a tenant: its sandboxes, HTTP credentials
// and Secrets are under /ns/:ns; ALL is every namespace the person can
// list.
//
//   /                               the overview
//   /namespaces                     the tenants
//   /nodes[/:name]                  the cluster's sandbox nodes
//   /ns/:ns/sandboxes[/new | /:name[/:tab]]
//   /ns/:ns/credentials[/new | /:name[/edit]]
//   /ns/:ns/secrets[/new | /:name[/edit]]
//   /ns/:ns/access                 service accounts and role bindings

export const ALL = '_all';

export function parsePath(path) {
  const [p, query = ''] = path.split('?');
  const segs = p.split('/').filter(Boolean).map(decodeURIComponent);
  const search = new URLSearchParams(query);
  const r = { view: 'overview', ns: '', name: '', tab: '', search };
  if (segs[0] === 'namespaces') return { ...r, view: 'namespaces' };
  if (segs[0] === 'nodes') return { ...r, view: 'nodes', name: segs[1] || '' };
  if (segs[0] === 'ns' && segs[1]) {
    const kind = segs[2] || 'sandboxes';
    const view = { sandboxes: 'sandboxes', credentials: 'credentials', secrets: 'secrets', access: 'access' }[kind] || 'sandboxes';
    return { ...r, view, ns: segs[1], name: segs[3] || '', tab: segs[4] || '' };
  }
  return r;
}

export function nsPath(ns, kind = 'sandboxes', name = '', tab = '') {
  let p = `/ns/${encodeURIComponent(ns || ALL)}/${kind}`;
  if (name) p += '/' + encodeURIComponent(name);
  if (tab) p += '/' + tab;
  return p;
}

export const sandboxPath = (ns, name, tab = '') => nsPath(ns, 'sandboxes', name, tab);
// explorerPath is the API explorer, a page beside the documentation's,
// on a sandbox: the sandbox API's document and the sandbox's MCP endpoint
// as the backend serves and passes them on, with the token the person
// gives there, and its "Try it" on. Among the pages it is read-only, as
// the sandbox API cannot be reached from where they are read.
export const explorerPath = (ns, name) =>
  `/docs/sandbox-api/?spec=/api/sandbox-api/openapi.json&mcp=/api/sandbox-api/v1/namespaces/${encodeURIComponent(ns)}/sandboxes/${encodeURIComponent(name)}/mcp&try=on`;
export const nodePath = (name) => '/nodes/' + encodeURIComponent(name);
