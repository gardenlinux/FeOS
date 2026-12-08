// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import React, { createContext, useCallback, useContext, useEffect, useMemo, useState } from 'react';
import { core, kube } from './api.js';

// The namespaces are the tenants. A person who may list them gets the
// cluster's; one who may not gets the kubeconfig context's namespace and
// those they entered by hand, which the browser remembers.

const KEY = 'feos-admin-namespaces';
const Ctx = createContext(null);

function remembered() {
  try { return JSON.parse(localStorage.getItem(KEY) || '[]'); } catch { return []; }
}

// SYSTEM are namespaces that hold no tenant.
export function isSystem(ns) {
  return /^(kube-|flux-system$|feos-system$|cert-manager$|amazon-|aws-)/.test(ns) || ns === 'default';
}

export function NamespacesProvider({ session, children }) {
  const [listed, setListed] = useState(null);
  const [canList, setCanList] = useState(null);
  const [extra, setExtra] = useState(remembered);
  const [err, setErr] = useState('');

  const load = useCallback(async () => {
    try {
      const items = await kube.list(core('namespaces'));
      setListed(items.map((n) => ({ name: n.metadata.name, labels: n.metadata.labels || {}, phase: n.status && n.status.phase,
        created: n.metadata.creationTimestamp })));
      setCanList(true);
      setErr('');
    } catch (e) {
      if (e.status === 403) { setCanList(false); setListed([]); } else setErr(e.message);
    }
  }, []);
  useEffect(() => { load(); }, [load]);

  const remember = useCallback((ns) => {
    if (!ns) return;
    setExtra((x) => {
      if (x.includes(ns)) return x;
      const next = [...x, ns].slice(-20);
      try { localStorage.setItem(KEY, JSON.stringify(next)); } catch { /* none */ }
      return next;
    });
  }, []);
  const forget = useCallback((ns) => {
    setExtra((x) => {
      const next = x.filter((n) => n !== ns);
      try { localStorage.setItem(KEY, JSON.stringify(next)); } catch { /* none */ }
      return next;
    });
  }, []);

  const value = useMemo(() => {
    let names;
    if (canList) names = (listed || []).map((n) => n.name);
    else names = [...new Set([session.namespace, ...extra].filter(Boolean))];
    return { names, listed: listed || [], canList, err, reload: load, remember, forget, contextNs: session.namespace || '' };
  }, [canList, listed, extra, session.namespace, err, load, remember, forget]);
  return <Ctx.Provider value={value}>{children}</Ctx.Provider>;
}

export function useNamespaces() { return useContext(Ctx); }
