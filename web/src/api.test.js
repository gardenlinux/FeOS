// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  ApiError, api, auth, basicHeader, forgetOldTokens, getBasic, invitationBody, labelQuery, loginURL, notAvailable, onSignedOut,
  request, setActiveProject, setBasic,
} from './api.js';
import { fixture, requestOf, serveFixtures } from './testing/ferun.js';

// The client's contract with ferund: X-Requested-With: ferun and
// same-origin credentials on every request, Basic from this tab's
// sessionStorage, the session in a project named by FeRun-Project (no
// token in the browser), a 401 ending the sign-in.

class MemoryStorage {
  constructor() { this.m = new Map(); }
  getItem(k) { return this.m.has(k) ? this.m.get(k) : null; }
  setItem(k, v) { this.m.set(k, String(v)); }
  removeItem(k) { this.m.delete(k); }
}

let calls;
let answers;

function answer(status, body) {
  answers.push({ status, body });
}

beforeEach(() => {
  calls = [];
  answers = [];
  vi.stubGlobal('localStorage', new MemoryStorage());
  vi.stubGlobal('sessionStorage', new MemoryStorage());
  vi.stubGlobal('fetch', vi.fn(async (path, init) => {
    calls.push({ path, init });
    const a = answers.shift() || { status: 200, body: {} };
    const text = typeof a.body === 'string' ? a.body : JSON.stringify(a.body);
    return { ok: a.status >= 200 && a.status < 300, status: a.status, text: async () => text };
  }));
  setActiveProject('');
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('request', () => {
  it('sends the CSRF header and same-origin credentials, JSON only with a body', async () => {
    await request('GET', '/api/v1/admin/nodes');
    await request('POST', '/api/v1/admin/projects', { body: { name: 'acme' } });
    expect(calls[0].init.headers['X-Requested-With']).toBe('ferun');
    expect(calls[0].init.credentials).toBe('same-origin');
    expect(calls[0].init.headers['Content-Type']).toBeUndefined();
    expect(calls[0].init.body).toBeUndefined();
    expect(calls[1].init.headers['X-Requested-With']).toBe('ferun');
    expect(calls[1].init.headers['Content-Type']).toBe('application/json');
    expect(JSON.parse(calls[1].init.body)).toEqual({ name: 'acme' });
  });

  it('throws ferund’s error text with the status', async () => {
    answer(409, { error: 'project acme already exists' });
    await expect(request('POST', '/x')).rejects.toMatchObject({ message: 'project acme already exists', status: 409 });
    answer(503, 'not available on this instance');
    const e = await request('GET', '/y').catch((x) => x);
    expect(e).toBeInstanceOf(ApiError);
    expect(e.message).toBe('GET /y: HTTP 503');
  });
});

describe('sign-in', () => {
  it('invitationBody sends only what is set, the address trimmed', () => {
    expect(invitationBody({ role: 'read' })).toEqual({ role: 'read' });
    expect(invitationBody({ role: 'write', environment: 'prod', email: ' ann@example.com ' }))
      .toEqual({ role: 'write', environment: 'prod', email: 'ann@example.com' });
    expect(invitationBody({ role: 'read', email: '  ' })).toEqual({ role: 'read' });
  });

  it('loginURL carries the path to return to', () => {
    expect(loginURL('/projects/acme/sandboxes?x=1')).toBe('/auth/login?next=%2Fprojects%2Facme%2Fsandboxes%3Fx%3D1');
    expect(loginURL('')).toBe('/auth/login?next=%2F');
    expect(loginURL('/', ' Ann@Example.com ')).toBe('/auth/login?next=%2F&login_hint=Ann%40Example.com');
  });

  it('me is null when signed out', async () => {
    answer(401, { error: 'not signed in' });
    expect(await auth.me()).toBeNull();
    expect(calls[0].path).toBe('/auth/me');
    expect(calls[0].init.headers.Authorization).toBeUndefined();
  });

  it('Basic: checked with /auth/me, then kept for this tab only', async () => {
    answer(200, { username: 'ops', admin: true, method: 'basic' });
    const me = await auth.signInBasic('ops', 'pä:ss');
    expect(me).toEqual({ username: 'ops', admin: true, method: 'basic' });
    expect(calls).toHaveLength(1);
    expect(calls[0].path).toBe('/auth/me');
    expect(calls[0].init.headers.Authorization).toBe(basicHeader('ops:pä:ss'));
    expect(getBasic()).toBe('ops:pä:ss');
    expect(sessionStorage.getItem('ferun-admin')).toBe('ops:pä:ss');
    expect(localStorage.getItem('ferun-admin')).toBeNull();
    // From now on the admin calls carry them.
    await api.listInstances();
    expect(calls[1].init.headers.Authorization).toBe(basicHeader('ops:pä:ss'));
  });

  it('Basic: a refusal keeps nothing', async () => {
    answer(401, { error: 'not signed in' });
    await expect(auth.signInBasic('ops', 'wrong')).rejects.toThrow('wrong user or password');
    expect(getBasic()).toBe('');
  });

  it('Basic: wrong credentials beside a session are still wrong', async () => {
    // /auth/me falls back to the session when Basic fails.
    answer(200, { sub: 's', username: 'someone', admin: true, method: 'oidc' });
    await expect(auth.signInBasic('ops', 'wrong')).rejects.toThrow('wrong user or password');
    expect(getBasic()).toBe('');
  });

  it('basicHeader encodes UTF-8', () => {
    expect(basicHeader('a:b')).toBe('Basic ' + btoa('a:b'));
    expect(basicHeader('ü:x')).toBe('Basic w7w6eA==');
  });

  it('signOut posts with the CSRF header and follows the redirect', async () => {
    setBasic('ops:pw');
    answer(200, { redirect: 'https://id.example/logout?id_token_hint=x' });
    expect(await auth.signOut()).toBe('https://id.example/logout?id_token_hint=x');
    expect(calls[0].path).toBe('/auth/logout');
    expect(calls[0].init.method).toBe('POST');
    expect(calls[0].init.headers['X-Requested-With']).toBe('ferun');
    expect(getBasic()).toBe('');
  });

  it('a 401 on an admin route ends the sign-in', async () => {
    setBasic('ops:pw');
    const heard = vi.fn();
    const off = onSignedOut(heard);
    answer(401, { error: 'admin sign-in required' });
    await expect(api.listNodes()).rejects.toThrow('admin sign-in required');
    expect(heard).toHaveBeenCalledTimes(1);
    expect(getBasic()).toBe('');
    off();
  });

  it('an admin call with a session sends no Authorization', async () => {
    answer(200, { nodes: [] });
    await api.listNodes();
    expect(calls[0].path).toBe('/api/v1/admin/nodes');
    expect(calls[0].init.headers.Authorization).toBeUndefined();
    expect(calls[0].init.credentials).toBe('same-origin');
  });
});

describe('the project, with the session', () => {
  it('names the project in FeRun-Project and sends no token', async () => {
    setActiveProject('acme');
    answer(200, { sandboxes: [] });
    await api.listSandboxes();
    expect(calls[0].path).toBe('/api/v1/sandboxes');
    expect(calls[0].init.headers['FeRun-Project']).toBe('acme');
    expect(calls[0].init.headers.Authorization).toBeUndefined();
    expect(calls[0].init.headers['X-Requested-With']).toBe('ferun');
    expect(calls[0].init.credentials).toBe('same-origin');
  });

  it("reads a sandbox's activity in the project, with a source and a page bound (ADR 0031)", async () => {
    setActiveProject('acme');
    await api.listActivity('0199f0b7-1c2d-7e3f-8a00-00000000e2e0', { source: 'traffic', beforeTsNs: '123' });
    expect(calls[0].path).toBe('/api/v1/sandboxes/0199f0b7-1c2d-7e3f-8a00-00000000e2e0/activity?limit=300&beforeTsNs=123&source=traffic');
    expect(calls[0].init.headers['FeRun-Project']).toBe('acme');
  });

  it('a create names no sandbox ID: ferund mints it', async () => {
    setActiveProject('acme');
    answer(201, { status: { sandboxId: 'abcdefghjkm' }, token: 't', created: true });
    const res = await api.createSandbox('img:1', 2, 512, { environment: 'kino-dev' });
    expect(calls[0].path).toBe('/api/v1/sandboxes');
    expect(calls[0].init.method).toBe('POST');
    expect(JSON.parse(calls[0].init.body)).toEqual({ image: 'img:1', vcpus: 2, memoryMib: 512, environment: 'kino-dev' });
    expect(res.status.sandboxId).toBe('abcdefghjkm');
  });

  it('a sandbox is made in an environment with what it reaches and its egress, never attachable (ADR 0035)', async () => {
    setActiveProject('acme');
    answer(201, { status: { sandboxId: 'abcdefghjkm' } });
    await api.createSandbox('', 0, 0, { environment: 'kino-dev', reaches: [{ service: 'api', port: 'http' }, { addon: 'db' }],
      egress: 'none', attachable: true, securityGroups: ['default'] });
    expect(JSON.parse(calls[0].init.body)).toEqual({ image: '', vcpus: 0, memoryMib: 0, environment: 'kino-dev',
      reaches: [{ service: 'api', port: 'http' }, { addon: 'db' }], egress: 'none' });
    answer(200, { sandboxId: 'abcdefghjkm', reaches: 'all' });
    await api.putSandboxReaches('abcdefghjkm', 'all');
    expect(calls[1].path).toBe('/api/v1/sandboxes/abcdefghjkm/reaches');
    expect(calls[1].init.method).toBe('PUT');
    expect(JSON.parse(calls[1].init.body)).toEqual({ reaches: 'all' });
    expect(api.putSandboxSecurityGroups).toBeUndefined();
    answer(200, { sandboxes: [] });
    await api.listSandboxes('kino dev');
    expect(calls[2].path).toBe('/api/v1/sandboxes?environment=kino+dev');
  });

  it("reads and writes the project's access providers by name, the client secret kept with {\"set\": true} (ADR 0054)", async () => {
    setActiveProject('acme');
    const list = { providers: [{ name: 'ferun', kind: 'ferun', builtIn: true, environments: [] }], kinds: ['project'] };
    answer(200, list);
    expect(await api.listProviders()).toEqual(list);
    expect(calls[0].path).toBe('/api/v1/providers');
    expect(calls[0].init.method).toBe('GET');
    expect(calls[0].init.headers['FeRun-Project']).toBe('acme');
    await api.getProvider('sso team');
    expect(calls[1].path).toBe('/api/v1/providers/sso%20team');
    expect(calls[1].init.method).toBe('GET');
    answer(201, { name: 'fecode', kind: 'project' });
    await api.putProvider('fecode', { kind: 'project', url: 'https://fecode.dev/api/v1/visit' });
    expect(calls[2].path).toBe('/api/v1/providers/fecode');
    expect(calls[2].init.method).toBe('PUT');
    expect(JSON.parse(calls[2].init.body)).toEqual({ kind: 'project', url: 'https://fecode.dev/api/v1/visit' });
    const oidc = { kind: 'oidc', issuer: 'https://login.example.com/', clientId: 'abc', clientSecret: { set: true }, rule: { domains: ['example.com'] } };
    await api.putProvider('sso', oidc);
    expect(JSON.parse(calls[3].init.body)).toEqual(oidc);
    await api.deleteProvider('sso');
    expect(calls[4].path).toBe('/api/v1/providers/sso');
    expect(calls[4].init.method).toBe('DELETE');
    expect(calls[4].init.body).toBeUndefined();
    // A ferund without them: an older one, or one without --secret-key-file.
    answer(404, { error: 'no such route: GET /api/v1/providers' });
    let err = null;
    try {
      await api.listProviders();
    } catch (e) {
      err = e;
    }
    expect(notAvailable(err)).toBe(true);
    answer(409, { error: 'provider sso is named by 2 environments', code: 'provider_in_use' });
    err = null;
    try {
      await api.deleteProvider('sso');
    } catch (e) {
      err = e;
    }
    expect(err).toMatchObject({ status: 409, message: 'provider sso is named by 2 environments', body: { code: 'provider_in_use' } });
    expect(notAvailable(err)).toBe(false);
  });

  it('reads the bindings\' use over a window, 24h unless named, and the workloads\' identities', async () => {
    setActiveProject('acme');
    await api.bindingUsage('stage');
    await api.bindingUsage('stage', '1h');
    await api.identities('stage');
    expect(calls.map((c) => [c.init.method || 'GET', c.path])).toEqual([
      ['GET', '/api/v1/environments/stage/bindings/usage?window=24h'],
      ['GET', '/api/v1/environments/stage/bindings/usage?window=1h'],
      ['GET', '/api/v1/environments/stage/identities'],
    ]);
  });

  it('says who a publish admits, and unpublishes with {public: false} alone (ADR 0054)', async () => {
    setActiveProject('acme');
    await api.setPublic('stage', true, { hostLabel: 'stage--kino', access: 'visitors', provider: 'fecode' });
    expect(JSON.parse(calls[0].init.body)).toEqual({ public: true, hostLabel: 'stage--kino', access: 'visitors', provider: 'fecode' });
    expect(calls[0].path).toBe('/api/v1/environments/stage/public');
    expect(calls[0].init.method).toBe('PUT');
    await api.setPublic('stage', true, { access: 'anyone', provider: 'fecode' });
    expect(JSON.parse(calls[1].init.body)).toEqual({ public: true, access: 'anyone' });
    await api.setPublic('stage', true, { access: 'visitors', provider: 'ferun' });
    expect(JSON.parse(calls[2].init.body)).toEqual({ public: true, access: 'visitors', provider: 'ferun' });
    await api.setPublic('stage', false, { hostLabel: 'x', access: 'anyone' });
    expect(JSON.parse(calls[3].init.body)).toEqual({ public: false });
  });

  it("lists an environment's jobs, filtered here too", async () => {
    setActiveProject('acme');
    const jobs = [{ id: 'a', environment: { id: 'e1', name: 'kino-dev' } }, { id: 'b', environment: { id: 'e2', name: 'stage' } }];
    answer(200, { jobs });
    expect((await api.listJobs(['kind=report'], 'kino-dev')).jobs.map((j) => j.id)).toEqual(['a']);
    expect(calls[0].path).toBe('/api/v1/jobs?label=kind%3Dreport&environment=kino-dev');
    answer(200, { jobs });
    expect((await api.listJobs([], 'e2')).jobs.map((j) => j.id)).toEqual(['b']);
    expect(calls[1].path).toBe('/api/v1/jobs?environment=e2');
    answer(200, { jobs });
    expect((await api.listJobs()).jobs).toHaveLength(2);
    expect(calls[2].path).toBe('/api/v1/jobs');
  });

  it('a 401 ends the sign-in', async () => {
    setActiveProject('acme');
    const heard = vi.fn();
    const off = onSignedOut(heard);
    answer(401, { error: 'project bearer required' });
    await expect(api.listSandboxes()).rejects.toThrow('project bearer required');
    expect(heard).toHaveBeenCalled();
    off();
  });

  it('a project call without a project fails before the network', async () => {
    setActiveProject('');
    await expect(api.listSandboxes()).rejects.toThrow('no project chosen');
    expect(calls).toHaveLength(0);
  });

  it('says a role_required refusal in the UI\'s words, and keeps the body', async () => {
    setActiveProject('acme');
    answer(403, { error: 'this needs the role write on the project', code: 'role_required', role: 'write', scope: 'project' });
    const e = await api.pauseSandbox('abcdefghjkm').then(() => null, (x) => x);
    expect(e).toMatchObject({ status: 403, message: 'Your role does not allow this: it needs write on this project.' });
    expect(e.body).toMatchObject({ code: 'role_required', role: 'write' });
    answer(403, { error: 'x', code: 'role_required', role: 'admin', scope: 'environment' });
    await expect(api.getEnvironment('e')).rejects.toThrow('it needs admin on this environment.');
  });

  it('tells a ferund without the route', () => {
    expect(notAvailable(new ApiError('no such route: GET /api/v1/project/members', 404))).toBe(true);
    expect(notAvailable(new ApiError('no such project', 404))).toBe(false);
    expect(notAvailable(new ApiError('no such route: x', 403))).toBe(false);
    expect(notAvailable(null)).toBe(false);
  });

  it('forgets the project tokens an earlier UI kept', () => {
    localStorage.setItem('ferun-tenants', JSON.stringify({ acme: 'tok-1' })); // KEEP-TENANT: the key an earlier UI wrote
    localStorage.setItem('ferun-theme', 'light');
    forgetOldTokens();
    expect(localStorage.getItem('ferun-tenants')).toBeNull(); // KEEP-TENANT: the key an earlier UI wrote
    expect(localStorage.getItem('ferun-theme')).toBe('light');
  });

  it('the people\'s routes', async () => {
    setActiveProject('acme');
    await api.createOwnProject('mine');
    await api.listMembers();
    await api.putGrant('p-1', { role: 'write' });
    await api.putGrant('p-1', { role: 'read', environment: 'env-1' });
    await api.deleteGrant('p-1');
    await api.deleteGrant('p-1', 'env-1');
    await api.leaveProject();
    await api.createInvitation({ role: 'read' });
    await api.createInvitation({ role: 'write', environment: 'env-1' });
    await api.revokeInvitation('i/1');
    await api.acceptInvitation('sec ret');
    await api.mintTokenOfProject({ label: 'ci', role: 'read', environment: 'env-1' });
    await api.revokeTokenOfProject('ab');
    await api.getQuota();
    expect(calls.map((c) => [c.init.method, c.path, c.init.body ? JSON.parse(c.init.body) : null])).toEqual([
      ['POST', '/api/v1/projects', { name: 'mine' }],
      ['GET', '/api/v1/project/members', null],
      ['PUT', '/api/v1/project/members/p-1/grants', { role: 'write' }],
      ['PUT', '/api/v1/project/members/p-1/grants', { role: 'read', environment: 'env-1' }],
      ['DELETE', '/api/v1/project/members/p-1/grants', null],
      ['DELETE', '/api/v1/project/members/p-1/grants?environment=env-1', null],
      ['POST', '/api/v1/project/leave', null],
      ['POST', '/api/v1/project/invitations', { role: 'read' }],
      ['POST', '/api/v1/project/invitations', { role: 'write', environment: 'env-1' }],
      ['DELETE', '/api/v1/project/invitations/i%2F1', null],
      ['POST', '/api/v1/invitations/sec%20ret/accept', null],
      ['POST', '/api/v1/project/tokens', { label: 'ci', role: 'read', environment: 'env-1' }],
      ['DELETE', '/api/v1/project/tokens/ab', null],
      ['GET', '/api/v1/project/quota', null],
    ]);
    // Making a project and accepting an invitation name no project.
    expect(calls[0].init.headers['FeRun-Project']).toBeUndefined();
    expect(calls[10].init.headers['FeRun-Project']).toBeUndefined();
    expect(calls[1].init.headers['FeRun-Project']).toBe('acme');
  });

  it('admin token routes', async () => {
    answer(201, { token: 't', hashPrefix: 'abcd1234', createdAt: '2026-10-16T12:00:00Z' });
    await api.createProjectToken('acme', 'fecode');
    answer(200, { revoked: true });
    await api.revokeProjectToken('acme', 'ab/cd');
    expect(calls[0].path).toBe('/api/v1/admin/projects/acme/tokens');
    expect(JSON.parse(calls[0].init.body)).toEqual({ label: 'fecode' });
    expect(calls[1].path).toBe('/api/v1/admin/projects/acme/tokens/ab%2Fcd');
    expect(calls[1].init.method).toBe('DELETE');
  });
});

describe('integrations, protection and accounts (FeOS ADRs 0056, 0059, 0060)', () => {
  const sent = () => calls.map((c) => [c.init.method, c.path, c.init.body ? JSON.parse(c.init.body) : null]);

  it('the project\'s routes, with the session in the project', async () => {
    setActiveProject('kino');
    await api.putIntegrationGrant('fecode', { role: 'write' });
    await api.putIntegrationGrant('fecode', { role: 'admin', environment: 'env-1' });
    await api.deleteIntegrationGrant('fecode');
    await api.deleteIntegrationGrant('fecode', 'env-1');
    await api.putTokenGrant('3f9a', { role: 'write', environment: 'env-1' });
    await api.deleteTokenGrant('3f9a', 'env-1');
    await api.setProtected('prod', true);
    await api.setProtected('prod', false);
    await api.envPrincipals('prod');
    await api.getProjectAccount();
    await api.moveProject('cc-4711');
    await api.mintRouteToken('prod');
    expect(sent()).toEqual([
      ['PUT', '/api/v1/project/integrations/fecode/grants', { role: 'write' }],
      ['PUT', '/api/v1/project/integrations/fecode/grants', { role: 'admin', environment: 'env-1' }],
      ['DELETE', '/api/v1/project/integrations/fecode/grants', null],
      ['DELETE', '/api/v1/project/integrations/fecode/grants?environment=env-1', null],
      ['PUT', '/api/v1/project/tokens/3f9a/grants', { role: 'write', environment: 'env-1' }],
      ['DELETE', '/api/v1/project/tokens/3f9a/grants?environment=env-1', null],
      ['PUT', '/api/v1/environments/prod/protected', { protected: true }],
      ['PUT', '/api/v1/environments/prod/protected', { protected: false }],
      ['GET', '/api/v1/environments/prod/principals', null],
      ['GET', '/api/v1/project/account', null],
      ['POST', '/api/v1/project/move', { account: 'cc-4711' }],
      ['POST', '/api/v1/environments/prod/route-tokens', null],
    ]);
    for (const c of calls) expect(c.init.headers['FeRun-Project']).toBe('kino');
  });

  it('the person\'s routes name no project', async () => {
    setActiveProject('kino');
    await api.createOwnProject('mine', 'cc-4711');
    await api.createOwnProject('other');
    await api.listIntegrations();
    await api.listAccounts();
    await api.getAccount('cc-4711');
    await api.putAccountMember('cc-4711', 'p-1', 'admin');
    await api.deleteAccountMember('cc-4711', 'p-1');
    await api.listAccountInvitations('cc-4711');
    await api.createAccountInvitation('cc-4711', { role: 'member' });
    await api.revokeAccountInvitation('cc-4711', 'i-1');
    await api.getInvitation('t');
    expect(sent()).toEqual([
      ['POST', '/api/v1/projects', { name: 'mine', account: 'cc-4711' }],
      ['POST', '/api/v1/projects', { name: 'other' }],
      ['GET', '/api/v1/integrations', null],
      ['GET', '/api/v1/accounts', null],
      ['GET', '/api/v1/accounts/cc-4711', null],
      ['PUT', '/api/v1/accounts/cc-4711/members/p-1', { role: 'admin' }],
      ['DELETE', '/api/v1/accounts/cc-4711/members/p-1', null],
      ['GET', '/api/v1/accounts/cc-4711/invitations', null],
      ['POST', '/api/v1/accounts/cc-4711/invitations', { role: 'member' }],
      ['DELETE', '/api/v1/accounts/cc-4711/invitations/i-1', null],
      ['GET', '/api/v1/invitations/t', null],
    ]);
    for (const c of calls) expect(c.init.headers['FeRun-Project']).toBeUndefined();
  });

  it('the operators\' routes', async () => {
    await api.listProjects();
    await api.listProjects('cc-4711');
    await api.createProject('p1', 'cc-4711');
    await api.createProject('p2');
    await api.adminMoveProject('p1', 'default');
    await api.adminListIntegrations();
    await api.adminPutIntegration('fecode', { title: 'FeCode', url: 'https://fecode.dev', subject: 'dd32' });
    await api.adminPutIntegration('x', { title: 'X', url: '', issuer: 'https://id.example/', subject: 's' });
    await api.adminDisableIntegration('fecode');
    await api.adminEnableIntegration('fecode');
    await api.adminDeleteIntegration('fecode');
    await api.adminListAccounts();
    await api.adminCreateAccount({ name: 'cc-4711', title: 'Team X', reference: 'CC 4711' });
    await api.adminCreateAccount({ name: 'bare' });
    await api.adminGetAccount('cc-4711');
    await api.adminPatchAccount('cc-4711', { closed: true });
    await api.adminDeleteAccount('bare');
    await api.adminPutAccountMember('cc-4711', 'p-1', 'member');
    await api.adminDeleteAccountMember('cc-4711', 'p-1');
    expect(sent()).toEqual([
      ['GET', '/api/v1/admin/projects', null],
      ['GET', '/api/v1/admin/projects?account=cc-4711', null],
      ['POST', '/api/v1/admin/projects', { name: 'p1', account: 'cc-4711' }],
      ['POST', '/api/v1/admin/projects', { name: 'p2' }],
      ['POST', '/api/v1/admin/projects/p1/move', { account: 'default' }],
      ['GET', '/api/v1/admin/integrations', null],
      ['PUT', '/api/v1/admin/integrations/fecode', { title: 'FeCode', url: 'https://fecode.dev', subject: 'dd32' }],
      ['PUT', '/api/v1/admin/integrations/x', { title: 'X', url: '', issuer: 'https://id.example/', subject: 's' }],
      ['POST', '/api/v1/admin/integrations/fecode/disable', null],
      ['POST', '/api/v1/admin/integrations/fecode/enable', null],
      ['DELETE', '/api/v1/admin/integrations/fecode', null],
      ['GET', '/api/v1/admin/accounts', null],
      ['POST', '/api/v1/admin/accounts', { name: 'cc-4711', title: 'Team X', reference: 'CC 4711' }],
      ['POST', '/api/v1/admin/accounts', { name: 'bare' }],
      ['GET', '/api/v1/admin/accounts/cc-4711', null],
      ['PATCH', '/api/v1/admin/accounts/cc-4711', { closed: true }],
      ['DELETE', '/api/v1/admin/accounts/bare', null],
      ['PUT', '/api/v1/admin/accounts/cc-4711/members/p-1', { role: 'member' }],
      ['DELETE', '/api/v1/admin/accounts/cc-4711/members/p-1', null],
    ]);
  });

  it('never names a person: FeRun-Person is an integration\'s header (ADR 0056)', async () => {
    setActiveProject('kino');
    await api.listMembers();
    await auth.me();
    await api.createOwnProject('x');
    await api.listProjects();
    await api.setProtected('prod', true);
    for (const c of calls) {
      expect(Object.keys(c.init.headers).map((h) => h.toLowerCase())).not.toContain('ferun-person');
    }
  });
});

describe('the admin routes', () => {
  it("reads a node's activity with a source and a page bound", async () => {
    await api.nodeActivity('node-a', { beforeTsNs: '123', source: 'feosd' });
    expect(calls[0].path).toBe('/api/v1/admin/nodes/node-a/activity?limit=300&beforeTsNs=123&source=feosd');
  });

  it('patches, removes and drains nodes', async () => {
    await api.patchNode('node-a', { slots: 4 });
    await api.removeNode('node-a', false);
    await api.removeNode('node-a', true);
    await api.nodeDrain('node-a');
    expect(calls.map((c) => [c.init.method, c.path])).toEqual([
      ['PATCH', '/api/v1/admin/nodes/node-a'],
      ['DELETE', '/api/v1/admin/nodes/node-a'],
      ['DELETE', '/api/v1/admin/nodes/node-a?force=true'],
      ['POST', '/api/v1/admin/nodes/node-a/drain'],
    ]);
  });

  it('makes join tokens with the defaults as zeros', async () => {
    await api.createJoinToken({});
    await api.createJoinToken({ ttlSeconds: 600, node: 'node-b' });
    expect(JSON.parse(calls[0].init.body)).toEqual({ ttlSeconds: 0, node: '' });
    expect(JSON.parse(calls[1].init.body)).toEqual({ ttlSeconds: 600, node: 'node-b' });
  });
});

// The environments' routes, read as the project, answered with ferund's
// fixtures: each request is the fixture's (method, path and query), each
// answer comes back as ferund sends it, each refusal as an ApiError with
// ferund's text and status.
describe('the environments routes', () => {
  const STAGE = 'expensa-stage';
  const PREVIEW_ID = '0193c4d0-5e6f-7a01-8b2c-3d4e5f6a7b03';

  beforeEach(() => {
    setActiveProject('fecode');
  });

  // ask makes the call against the fixture and checks the request; the
  // logs' error fixtures were recorded without the query the UI always
  // sends (lines=200), so for them only the method and path are checked.
  async function ask(name, call, { exactQuery = true } = {}) {
    const fx = fixture(name);
    const calls = serveFixtures(name);
    let out;
    let err = null;
    try {
      out = await call();
    } catch (e) {
      err = e;
    }
    expect(calls).toHaveLength(1);
    const got = requestOf(calls[0]);
    if (exactQuery) expect(got).toEqual({ method: fx.method, path: fx.path, query: fx.query });
    else expect({ method: got.method, path: got.path }).toEqual({ method: fx.method, path: fx.path });
    expect(calls[0].init.headers['FeRun-Project']).toBe('fecode');
    const body = calls[0].init.body === undefined ? undefined : JSON.parse(calls[0].init.body);
    return { fx, out, err, body };
  }

  it('lists the environments with label filters, every one a ?label=', async () => {
    const { fx, out } = await ask('GET_environments.200', () =>
      api.listEnvironments(['fecode.project=0193a1b2-7c3d-7e4f-8a5b-6c7d8e9f0a01']));
    expect(out).toEqual(fx.response);
    expect(labelQuery(['a=b', 'c=d=e'])).toBe('?label=a%3Db&label=c%3Dd%3De');
    expect(labelQuery([])).toBe('');
  });

  it('reads an environment by name or ID, and names a missing one', async () => {
    let r = await ask('GET_environments_env.200', () => api.getEnvironment(STAGE));
    expect(r.out).toEqual(r.fx.response);
    r = await ask('GET_environments_env.200.preview', () => api.getEnvironment(PREVIEW_ID));
    expect(r.out.objects.filter((o) => o.runtime === 'attached')).toHaveLength(3);
    r = await ask('GET_environments_env.404', () => api.getEnvironment('expensa-nope'));
    expect(r.err).toBeInstanceOf(ApiError);
    expect(r.err).toMatchObject({ message: 'no such environment', status: 404 });
  });

  it('reads the deployments (50, newest first) and a deployment with its spec and diff', async () => {
    let r = await ask('GET_environments_env_deployments.200', () => api.listDeployments(STAGE));
    expect(r.out.deployments.map((x) => x.number)).toEqual([7, 6, 5]);
    r = await ask('GET_environments_env_deployments_n.200', () => api.getDeployment(STAGE, 7));
    expect(r.out.spec.services['expense-service'].imageAsWritten).toBe('ghcr.io/acme/expense:1.4');
    expect(r.out.diff).toHaveLength(3);
    r = await ask('GET_environments_env_deployments_n.404', () => api.getDeployment(STAGE, 99));
    expect(r.err).toMatchObject({ message: 'no such deployment', status: 404 });
  });

  it('reads the incidents, the open ones, and one incident', async () => {
    let r = await ask('GET_environments_env_incidents.200', () => api.listIncidents(STAGE));
    expect(r.out.incidents.map((i) => i.id)).toEqual(['13', '12', '9']);
    expect(r.out.incidents[0].evidence.pending).toHaveLength(3);
    r = await ask('GET_environments_env_incidents.200.open', () => api.listIncidents(STAGE, { open: true }));
    expect(r.out.incidents.map((i) => i.id)).toEqual(['12']);
    r = await ask('GET_environments_env_incidents_id.200', () => api.getIncident(STAGE, '12'));
    expect(r.out.evidence.logTail).toHaveLength(3);
    r = await ask('GET_environments_env_incidents_id.404', () => api.getIncident(STAGE, '99'));
    expect(r.err).toMatchObject({ message: 'no such incident', status: 404 });
  });

  it("reads an object's last 200 lines, of a replica, and ferund's refusals", async () => {
    let r = await ask('GET_environments_env_objects_kind_name_logs.200', () =>
      api.objectLogs(STAGE, 'service', 'expense-service', { replica: 1 }));
    expect(r.out).toEqual({ lines: r.fx.response.lines, source: 'container' });
    r = await ask('GET_environments_env_objects_kind_name_logs.200.process', () =>
      api.objectLogs('expensa-login-3f9a', 'service', 'expense-service'));
    expect(r.out.source).toBe('process');
    const loose = { exactQuery: false };
    r = await ask('GET_environments_env_objects_kind_name_logs.501', () => api.objectLogs(STAGE, 'addon', 'postgres'), loose);
    expect(r.err).toMatchObject({ message: 'this node does not serve container logs yet', status: 501 });
    r = await ask('GET_environments_env_objects_kind_name_logs.409', () =>
      api.objectLogs('expensa-login-3f9a', 'addon', 'nats'), loose);
    expect(r.err).toMatchObject({ message: 'paused', status: 409 });
    r = await ask('GET_environments_env_objects_kind_name_logs.404', () => api.objectLogs(STAGE, 'service', 'nope'), loose);
    expect(r.err).toMatchObject({ message: 'no such object: service/nope', status: 404 });
  });

  it("publishes: ferund's default for a first publish, anyone as a statement, and the refusal without ferun-auth", async () => {
    let r = await ask('PUT_environments_env_public.200', () => api.setPublic(STAGE, true));
    expect(r.body).toEqual(r.fx.request);
    expect(r.out).toEqual(r.fx.response);
    expect(r.out).toMatchObject({ public: true, access: 'visitors', provider: 'ferun' });
    r = await ask('PUT_environments_env_public.200.anyone', () => api.setPublic(STAGE, true, { access: 'anyone' }));
    expect(r.body).toEqual(r.fx.request);
    expect(r.out).toMatchObject({ public: true, access: 'anyone', provider: '' });
    r = await ask('PUT_environments_env_public.409.auth', () => api.setPublic(STAGE, true, { access: 'visitors', provider: 'ferun' }));
    expect(r.err).toBeInstanceOf(ApiError);
    expect(r.err).toMatchObject({ status: 409, body: { code: 'ferun_auth_required' } });
  });

  it('only ever reads: every environment call is a GET', async () => {
    const calls = serveFixtures(...Array(7).fill('GET_environments.200'));
    await api.listEnvironments();
    await api.getEnvironment(STAGE);
    await api.listDeployments(STAGE);
    await api.getDeployment(STAGE, 1);
    await api.listIncidents(STAGE);
    await api.getIncident(STAGE, '1');
    await api.objectLogs(STAGE, 'job', 'migrate');
    expect(calls.map((c) => c.init.method)).toEqual(Array(7).fill('GET'));
    expect(calls.every((c) => c.init.body === undefined)).toBe(true);
  });
});

// A project's deletion by its admin (ADR 0031): the session in the project,
// the name again in the body, answered as ferund's fixture has it.
describe('a project\'s deletion', () => {
  it('names the project in FeRun-Project and in the body', async () => {
    setActiveProject('acme');
    const fx = fixture('DELETE_project.202');
    const sent = serveFixtures('DELETE_project.202');
    const out = await api.deleteOwnProject('acme');
    expect(sent).toHaveLength(1);
    expect(requestOf(sent[0])).toEqual({ method: fx.method, path: fx.path, query: fx.query });
    expect(JSON.parse(sent[0].init.body)).toEqual(fx.request);
    expect(sent[0].init.headers['FeRun-Project']).toBe('acme');
    expect(out).toEqual({ project: 'acme', deleting: true });
  });
});
