// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import { RBAC, core, kube, rbac } from './api.js';

// The sandboxes' ClusterRoles (deploy/feos-system/roles.yaml) that a role
// binding made here may name; the backend refuses any other.
export const ROLES = [
  { name: 'sandbox-editor', what: 'makes and deletes sandboxes and templates' },
  { name: 'sandbox-user', what: 'works in sandboxes: commands, files, port forwards (the door)' },
  { name: 'sandbox-reader', what: 'reads sandboxes and their files' },
  { name: 'sandbox-credential-user', what: 'may name HTTP credentials in a sandbox' },
  { name: 'sandbox-credential-admin', what: 'makes HTTP credentials: which API gets which Secret' },
];

// SECRET_READER lets the control plane read a namespace's Secrets: the
// pull secrets of its images and the Secrets of its HTTP credentials.
export const SECRET_READER = 'feos-sandboxes-secret-reader';
export const CONTROL_PLANE = { kind: 'ServiceAccount', name: 'feos-controller-manager', namespace: 'feos-system' };

// AGENT_ROLES are what the README gives an agent's service account.
export const AGENT_ROLES = ['sandbox-editor', 'sandbox-user'];

export function isSandboxRole(rb) {
  return rb.roleRef && rb.roleRef.kind === 'ClusterRole' && (ROLES.some((r) => r.name === rb.roleRef.name) || rb.roleRef.name === SECRET_READER);
}

export function subjectIs(s, kind, name, namespace) {
  return s.kind === kind && s.name === name && (kind !== 'ServiceAccount' || s.namespace === namespace);
}

// rolesOf are the sandboxes' roles bound to a subject in a namespace.
export function rolesOf(bindings, kind, name, ns) {
  return [...new Set(bindings.filter((b) => (b.subjects || []).some((s) => subjectIs(s, kind, name, ns))).map((b) => b.roleRef.name))];
}

export function roleBinding(ns, name, role, subject) {
  return {
    apiVersion: `${RBAC}/v1`, kind: 'RoleBinding',
    metadata: { name, namespace: ns, labels: { 'app.kubernetes.io/managed-by': 'feos-admin' } },
    roleRef: { apiGroup: RBAC, kind: 'ClusterRole', name: role },
    subjects: [subject.kind === 'ServiceAccount'
      ? { kind: 'ServiceAccount', name: subject.name, namespace: subject.namespace || ns }
      : { kind: subject.kind, name: subject.name, apiGroup: RBAC }],
  };
}

// bindingName is a role binding's name for a subject and a role, within
// the 253 characters of a name.
export function bindingName(subject, role) {
  const who = subject.name.toLowerCase().replace(/[^a-z0-9-.]/g, '-').replace(/^[-.]+|[-.]+$/g, '');
  return `${role}-${subject.kind === 'ServiceAccount' ? 'sa' : subject.kind.toLowerCase()}-${who}`.slice(0, 253);
}

// grant binds roles to a subject in a namespace; a binding that exists is
// left as it is.
export async function grant(ns, subject, roles) {
  for (const role of roles) {
    try {
      await kube.create(rbac(ns), roleBinding(ns, bindingName(subject, role), role, subject));
    } catch (e) {
      if (e.status !== 409) throw e;
    }
  }
}

export async function createServiceAccount(ns, name) {
  await kube.create(core('serviceaccounts', ns), {
    apiVersion: 'v1', kind: 'ServiceAccount',
    metadata: { name, namespace: ns, labels: { 'app.kubernetes.io/managed-by': 'feos-admin' } },
  });
}

// createTenant makes a namespace for a tenant, and optionally its agent's
// service account and the control plane's right to its Secrets.
export async function createTenant(ns, { agent = '', agentRoles = AGENT_ROLES, secrets = true } = {}) {
  await kube.create(core('namespaces'), {
    apiVersion: 'v1', kind: 'Namespace',
    metadata: { name: ns, labels: { 'sandbox.feos.neonephos.org/tenant': 'true', 'app.kubernetes.io/managed-by': 'feos-admin' } },
  });
  if (agent) {
    await createServiceAccount(ns, agent);
    await grant(ns, { kind: 'ServiceAccount', name: agent, namespace: ns }, agentRoles);
  }
  if (secrets) await grant(ns, CONTROL_PLANE, [SECRET_READER]);
}

export const LIFETIMES = [
  ['1 hour', 3600], ['12 hours', 43200], ['1 day', 86400], ['7 days', 604800], ['30 days', 2592000], ['90 days', 7776000],
];

// serviceAccountOf is the service account a user name stands for,
// system:serviceaccount:<namespace>:<name>, or null.
export function serviceAccountOf(user) {
  const m = /^system:serviceaccount:([^:]+):([^:]+)$/.exec(user || '');
  return m ? { namespace: m[1], name: m[2] } : null;
}
