// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest';
import {
  PULL, b64, credentialToForm, emptyCredentialForm, emptySecretForm, formToCredential, formToData, secretToForm, unb64, usesOf,
} from './secrets.js';
import { parsePath } from './routes.js';

describe('a Secret', () => {
  it('encodes UTF-8 both ways', () => {
    expect(unb64(b64('Grüße ✓'))).toBe('Grüße ✓');
    expect(b64('token')).toBe('dG9rZW4=');
  });
  it('keeps a value left as it is, under its new key', () => {
    const f = secretToForm({ metadata: { name: 's' }, type: 'Opaque', data: { a: '', b: '' } });
    f.rows[0].key = 'renamed';
    f.rows[1].value = 'new';
    f.rows.push({ key: 'c', value: 'x', from: '' });
    expect(formToData(f, { a: 'QQ==', b: 'Qg==' })).toEqual({ data: { renamed: 'QQ==', b: b64('new'), c: b64('x') }, errs: [] });
  });
  it('drops a removed key and refuses a bad or doubled one', () => {
    const f = { ...emptySecretForm(), name: 's', rows: [{ key: 'a b', value: 'x', from: '' }, { key: 'k', value: '1', from: '' }, { key: 'k', value: '2', from: '' }] };
    const { data, errs } = formToData(f);
    expect(data).toEqual({ k: b64('1') });
    expect(errs).toHaveLength(2);
  });
  it('builds a pull secret, or keeps it when nothing is entered', () => {
    const f = { ...emptySecretForm(), name: 'ghcr', type: PULL, registry: 'ghcr.io', username: 'me', password: 'pw' };
    const { data, errs } = formToData(f);
    expect(errs).toEqual([]);
    expect(JSON.parse(unb64(data['.dockerconfigjson']))).toEqual({ auths: { 'ghcr.io': { username: 'me', password: 'pw', auth: b64('me:pw') } } });
    expect(formToData({ ...f, registry: '', username: '', password: '' }, { '.dockerconfigjson': 'e30=' }).data).toEqual({ '.dockerconfigjson': 'e30=' });
  });
  it('knows who uses it', () => {
    const u = usesOf('tok', {
      credentials: [{ metadata: { name: 'gh' }, spec: { auth: { bearer: { name: 'tok', key: 'token' } } } },
        { metadata: { name: 'other' }, spec: { auth: { basic: { user: 'u', passwordRef: { name: 'x', key: 'p' } } } } }],
      templates: [{ metadata: { name: 't' }, spec: { imagePullSecrets: [{ name: 'tok' }] } }],
      sandboxes: [{ metadata: { name: 's' }, spec: {}, status: { resolved: { imagePullSecrets: [{ name: 'tok' }] } } }],
    });
    expect(u).toEqual({ credentials: ['gh'], templates: ['t'], sandboxes: ['s'] });
  });
});

describe('the credential form', () => {
  it('puts a new value into the credential\'s own Secret', () => {
    const f = { ...emptyCredentialForm(), name: 'github', upstream: 'https://api.github.com/', mode: 'Intercept' };
    f.bearer.value = 'ghp_x';
    const r = formToCredential(f);
    expect(r.errs).toEqual([]);
    expect(r.secret).toBe('github-auth');
    expect(r.values).toEqual({ token: 'ghp_x' });
    expect(r.spec).toEqual({ upstream: 'https://api.github.com', mode: 'Intercept', auth: { bearer: { name: 'github-auth', key: 'token' } } });
  });
  it('round-trips headers from existing Secrets', () => {
    const b = { metadata: { name: 'api' }, spec: {
      upstream: 'https://api.example:8443', mode: 'Name', paths: ['/v1/'],
      auth: { headers: [{ name: 'X-Key', secretRef: { name: 's', key: 'k' } }] },
    } };
    const r = formToCredential(credentialToForm(b));
    expect(r.errs).toEqual([]);
    expect(r.values).toEqual({});
    expect(r.spec).toEqual(b.spec);
  });
  it('refuses what the API would', () => {
    const f = { ...emptyCredentialForm(), name: 'Bad', upstream: 'http://x/path', kind: 'basic' };
    expect(formToCredential(f).errs.length).toBeGreaterThanOrEqual(4);
    const g = { ...emptyCredentialForm(), name: 'x', upstream: 'https://h:8443', mode: 'Intercept' };
    g.bearer.value = 't';
    expect(formToCredential(g).errs).toEqual(['an intercepted upstream is on port 443']);
  });
});

describe('the routes', () => {
  it('know the Secrets', () => {
    expect(parsePath('/ns/a/secrets/s/edit')).toMatchObject({ view: 'secrets', ns: 'a', name: 's', tab: 'edit' });
  });
});
