// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest';
import { assetsOf } from './update.js';

describe('the check for a new UI', () => {
  it("lists the build's files an index loads", () => {
    const html = `<head><link rel="icon" href="/icon.svg" />
      <script type="module" crossorigin src="/assets/index-Byekpfp9.js"></script>
      <link rel="stylesheet" crossorigin href="/assets/index-BA2RGNKI.css">
      <link rel="modulepreload" href="/assets/vendor-x1.js"></head>`;
    expect(assetsOf(html)).toEqual(['/assets/index-BA2RGNKI.css', '/assets/index-Byekpfp9.js', '/assets/vendor-x1.js']);
  });
  it('finds nothing in the dev server\'s index', () => {
    expect(assetsOf('<script type="module" src="/src/main.jsx"></script>')).toEqual([]);
  });
});
