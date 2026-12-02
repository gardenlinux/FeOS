// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest';
import React from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { MeContext } from '../people.js';
import { Invitations } from './People.jsx';

// Invitations to an address (ADR 0067): the address field where ferund
// sends mail (/auth/config's mail), none where it does not.

const ctx = (mail) => ({ me: { person: 'p', method: 'oidc', admin: false, projects: [] }, config: { oidc: true, mail },
  reload: async () => {} });
const render = (mail) => renderToStaticMarkup(
  <MeContext.Provider value={ctx(mail)}>
    <Invitations list={async () => ({ invitations: [] })} create={async () => ({})} revoke={async () => ({})} />
  </MeContext.Provider>,
);

describe('Invitations', () => {
  it('with mail: an address to send the invitation to, and the column of addresses', () => {
    const out = render(true);
    expect(out).toContain('type="email"');
    expect(out).toContain('FeRun mails the link to the address');
    expect(out).toContain('sent to');
  });

  it('without mail: a link only', () => {
    const out = render(false);
    expect(out).not.toContain('type="email"');
    expect(out).not.toContain('FeRun mails the link');
    expect(out).toContain('Make a link');
  });
});

describe('PlatformPeople', () => {
  it('lets an operator invite people to FeRun itself, without a project', async () => {
    const { PlatformPeople } = await import('./Platform.jsx');
    const out = renderToStaticMarkup(
      <MeContext.Provider value={ctx(true)}><PlatformPeople navigate={() => {}} /></MeContext.Provider>,
    );
    expect(out).toContain('Invite people to FeRun');
    expect(out).toContain('make projects of their own');
    expect(out).toContain('type="email"');
    expect(out).not.toContain('aria-label="role"');
  });
});
