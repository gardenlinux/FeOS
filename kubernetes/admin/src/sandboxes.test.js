// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest';
import { egressWords, emptyForm, formToParams, phaseCounts } from './sandboxes.js';
import { explorerPath, parsePath, nsPath } from './routes.js';
import { toYAML, quantity, yamlLines } from './format.js';

describe('the parameters form', () => {
  it('leaves out what is empty', () => {
    expect(formToParams(emptyForm())).toEqual({ params: {}, errs: [] });
  });
  it('makes a full spec', () => {
    const f = {
      image: 'python:3.13-slim', pullSecrets: 'ghcr', cpu: '2', memory: '4Gi', disk: '20Gi', workdir: '/work',
      env: 'A=b=c', command: 'sleep\ninfinity', egress: 'some', domains: 'pypi.org\n*.pythonhosted.org',
      blocks: '10.0.0.0/8 except 10.1.0.0/16', credentials: ['echo'], pauseAfter: '5m', hibernateAfter: '30m', expireAfter: '168h',
    };
    expect(formToParams(f)).toEqual({ params: {
      image: 'python:3.13-slim', imagePullSecrets: [{ name: 'ghcr' }],
      resources: { cpu: 2, memory: '4Gi', disk: '20Gi' }, workdir: '/work',
      env: [{ name: 'A', value: 'b=c' }], command: ['sleep', 'infinity'],
      egress: { domains: ['pypi.org', '*.pythonhosted.org'], blocks: [{ cidr: '10.0.0.0/8', except: ['10.1.0.0/16'] }] },
      credentials: ['echo'], idle: { pauseAfter: '5m', hibernateAfter: '30m', expireAfter: '168h' },
    }, errs: [] });
  });
  it('names what is wrong', () => {
    const f = { ...emptyForm(), cpu: '40', memory: 'lots', env: 'NOEQUALS', egress: 'some', pauseAfter: '5 minutes' };
    expect(formToParams(f).errs).toHaveLength(5);
  });
  it('says none for no egress', () => {
    expect(formToParams({ ...emptyForm(), egress: 'none' }).params).toEqual({ egress: { none: true } });
    expect(egressWords({ none: true })).toBe('nothing');
    expect(egressWords(undefined)).toBe('the internet');
  });
});

describe('the routes', () => {
  it('parse and make the same paths', () => {
    expect(parsePath(nsPath('team-a', 'sandboxes', 'demo', 'console'))).toMatchObject(
      { view: 'sandboxes', ns: 'team-a', name: 'demo', tab: 'console' });
    expect(parsePath('/nodes/ip-10-3-1-1')).toMatchObject({ view: 'nodes', name: 'ip-10-3-1-1' });
    expect(parsePath('/')).toMatchObject({ view: 'overview' });
  });
  it('open the API explorer on a sandbox\'s MCP endpoint', () => {
    const u = new URL(explorerPath('team-a', 'demo'), 'https://admin.example');
    expect(u.pathname).toBe('/docs/sandbox-api/');
    expect(u.searchParams.get('mcp')).toBe('/api/sandbox-api/v1/namespaces/team-a/sandboxes/demo/mcp');
    expect(u.searchParams.get('spec')).toBe('/api/sandbox-api/openapi.json');
    expect(u.searchParams.get('try')).toBe('on');
  });
});

describe('the formats', () => {
  it('counts phases', () => {
    const c = phaseCounts([{ status: { phase: 'Running' } }, { status: {} }, { status: { phase: 'Running' } }]);
    expect(c.Running).toBe(2);
    expect(c.Pending).toBe(1);
  });
  it('writes YAML', () => {
    expect(toYAML({ a: 1, b: ['x', { c: 'yes' }], d: {} })).toBe('a: 1\nb:\n- x\n- c: "yes"\nd: {}');
  });
  it('folds YAML at its maps, lists, items and blocks of text', () => {
    const ls = yamlLines({ m: { l: [{ k: true, n: 2 }] }, t: 'a\nb\n' });
    expect(ls.map((l) => l.fold && [l.fold.kind, l.fold.n])).toEqual([
      ['map', 1], ['list', 1], ['item', 2], undefined, ['text', 2], undefined, undefined]);
    expect(ls[3].anc).toEqual(['m', 'm\u0000l', 'm\u0000l\u00000']);
    expect(ls[2].toks).toEqual([['p', '- '], ['k', 'k'], ['p', ':'], ['', ' '], ['b', 'true']]);
    expect(ls[3].toks[3]).toEqual(['n', '2']);
  });
  it('reads quantities', () => {
    expect(quantity('2Gi')).toBe(2 * 1024 ** 3);
    expect(quantity('500M')).toBe(5e8);
  });
});

describe('the service account of a user', () => {
  it('reads a service account user name', async () => {
    const { serviceAccountOf } = await import('./access.js');
    expect(serviceAccountOf('system:serviceaccount:feos-operators:malte')).toEqual({ namespace: 'feos-operators', name: 'malte' });
    expect(serviceAccountOf('system:serviceaccount:a:b:c')).toBe(null);
    expect(serviceAccountOf('kubernetes-admin')).toBe(null);
    expect(serviceAccountOf(undefined)).toBe(null);
  });
});

describe('a tool call event', () => {
  it('splits off its tool', async () => {
    const { callParts } = await import('./sandboxes.js');
    expect(callParts('bash: ls -l → exit 0 in 1s, by x')).toEqual({ tool: 'bash', rest: 'ls -l → exit 0 in 1s, by x' });
    expect(callParts('processes → exit 0 in 10ms')).toEqual({ tool: 'processes', rest: '→ exit 0 in 10ms' });
    expect(callParts('17 calls in 4m')).toEqual({ tool: '', rest: '17 calls in 4m' });
  });
});
