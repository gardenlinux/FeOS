// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import { useEffect, useState } from 'react';

// A build of the UI is known by the files its index.html loads: the build
// names them by their content's hash (/assets/index-<hash>.js and .css), and
// the backend serves the index with no-cache. A new image with another UI
// answers / with other names.

const EVERY = 60_000; // ms between checks while the page is visible
const SOON = 15_000; // the least ms between two checks

// assetsOf lists the build's files that an index.html loads, sorted.
export function assetsOf(html) {
  const out = new Set();
  for (const m of html.matchAll(/<(?:script|link)\b[^>]*?\s(?:src|href)="(\/assets\/[^"]+)"/g)) out.add(m[1]);
  return [...out].sort();
}

// loadedAssets lists the build's files this page loaded.
function loadedAssets() {
  const out = new Set();
  for (const e of document.querySelectorAll('script[src^="/assets/"], link[href^="/assets/"]')) {
    out.add(e.getAttribute('src') || e.getAttribute('href'));
  }
  return [...out].sort();
}

// useNewVersion tells whether the server has a UI other than the one this
// page runs: it asks every minute while the page is visible, and when the
// page comes back into view. The dev server's page has no build to compare.
export function useNewVersion() {
  const [fresh, setFresh] = useState(false);
  useEffect(() => {
    const mine = loadedAssets().join(' ');
    if (!mine) return undefined;
    let last = 0;
    let done = false;
    const check = async () => {
      if (done || document.hidden || Date.now() - last < SOON) return;
      last = Date.now();
      try {
        const r = await fetch('/', { cache: 'no-store', credentials: 'same-origin' });
        if (!r.ok) return;
        const theirs = assetsOf(await r.text()).join(' ');
        if (theirs && theirs !== mine) { done = true; setFresh(true); }
      } catch {
        // offline or on the way: the next check asks again
      }
    };
    const t = setInterval(check, EVERY);
    const onShow = () => { if (!document.hidden) check(); };
    document.addEventListener('visibilitychange', onShow);
    window.addEventListener('focus', onShow);
    return () => {
      clearInterval(t);
      document.removeEventListener('visibilitychange', onShow);
      window.removeEventListener('focus', onShow);
    };
  }, []);
  return fresh;
}
