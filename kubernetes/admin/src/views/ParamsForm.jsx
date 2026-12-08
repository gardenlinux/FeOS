// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import React from 'react';

// ParamsForm edits SandboxParameters, a sandbox's or a template's
// (sandboxes.js, emptyForm). credentials are the namespace's HTTP credentials
// to offer; inherited are the template's values, shown as placeholders.
export function ParamsForm({ form, set, credentials = [], inherited = {}, imageRequired = false }) {
  const field = (k) => ({ value: form[k], onChange: (e) => set({ ...form, [k]: e.target.value }) });
  const ph = (k, d = '') => inherited[k] || d;
  return (
    <div className="form-grid">
      <Section title="Image">
        <label className="field span2">
          <span>Image {imageRequired && <em>required</em>}</span>
          <input className="mono" {...field('image')} placeholder={ph('image', 'python:3.13-slim')} />
          <small>By tag or digest; a tag is resolved to its digest when the sandbox is made.</small>
        </label>
        <label className="field span2">
          <span>Pull secrets</span>
          <input className="mono" {...field('pullSecrets')} placeholder={ph('pullSecrets', 'ghcr-pull, …')} />
          <small>Secrets of the namespace that admit to the image's registry.</small>
        </label>
      </Section>
      <Section title="Size">
        <label className="field"><span>vCPUs</span><input className="mono" inputMode="numeric" {...field('cpu')} placeholder={ph('cpu', 'default')} /></label>
        <label className="field"><span>Memory</span><input className="mono" {...field('memory')} placeholder={ph('memory', 'e.g. 2Gi')} /></label>
        <label className="field"><span>Disk</span><input className="mono" {...field('disk')} placeholder={ph('disk', 'e.g. 10Gi')} /></label>
        <label className="field"><span>Workdir</span><input className="mono" {...field('workdir')} placeholder={ph('workdir', '/')} /></label>
      </Section>
      <Section title="Process">
        <label className="field span2">
          <span>Environment</span>
          <textarea className="mono" rows={3} {...field('env')} placeholder={ph('env', 'NAME=value, one per line')} />
        </label>
        <label className="field span2">
          <span>Command</span>
          <textarea className="mono" rows={2} {...field('command')} placeholder={ph('command', 'one argument per line; empty: the container sleeps and is used by calls')} />
        </label>
      </Section>
      <Section title="Egress">
        <div className="field span4">
          <div className="seg">
            {[['internet', 'The internet'], ['none', 'Nothing'], ['some', 'Only these']].map(([v, l]) => (
              <label key={v} className={form.egress === v ? 'on' : ''}>
                <input type="radio" name="egress" checked={form.egress === v} onChange={() => set({ ...form, egress: v })} /> {l}
              </label>
            ))}
          </div>
          {inherited.egressWords && <small>The template's: {inherited.egressWords}. A choice here replaces it.</small>}
        </div>
        {form.egress === 'some' && <>
          <label className="field span2">
            <span>Domains</span>
            <textarea className="mono" rows={3} {...field('domains')} placeholder={'pypi.org\n*.pythonhosted.org'} />
          </label>
          <label className="field span2">
            <span>Address blocks</span>
            <textarea className="mono" rows={3} {...field('blocks')} placeholder={'203.0.113.0/24\n10.0.0.0/8 except 10.1.0.0/16'} />
          </label>
        </>}
      </Section>
      <Section title="HTTP credentials">
        <div className="field span4">
          {credentials.length === 0 && <small>The namespace has no HTTP credentials.</small>}
          <div className="checks">
            {credentials.map((b) => (
              <label key={b.metadata.name} className="check">
                <input type="checkbox" checked={form.credentials.includes(b.metadata.name)} onChange={(e) => set({
                  ...form, credentials: e.target.checked ? [...form.credentials, b.metadata.name] : form.credentials.filter((x) => x !== b.metadata.name),
                })} />
                <span className="mono">{b.metadata.name}</span> <span className="muted small">→ {b.spec.upstream}</span>
              </label>
            ))}
          </div>
          {credentials.length > 0 && <small>The sandbox calls http://&lt;name&gt;/…, or the API's own address when intercepted; its node adds the secret. Naming one needs the verb use on it.</small>}
        </div>
      </Section>
      <Section title="Idle">
        <label className="field"><span>Pause after</span><input className="mono" {...field('pauseAfter')} placeholder={ph('pauseAfter', 'e.g. 5m')} /></label>
        <label className="field"><span>Hibernate after</span><input className="mono" {...field('hibernateAfter')} placeholder={ph('hibernateAfter', 'e.g. 30m')} /></label>
        <label className="field"><span>Expire after</span><input className="mono" {...field('expireAfter')} placeholder={ph('expireAfter', 'e.g. 168h')} /></label>
      </Section>
    </div>
  );
}

function Section({ title, children }) {
  return (
    <fieldset className="form-section">
      <legend>{title}</legend>
      <div className="form-row">{children}</div>
    </fieldset>
  );
}
