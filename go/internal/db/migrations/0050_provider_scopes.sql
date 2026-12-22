-- SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
-- SPDX-License-Identifier: Apache-2.0

-- What an oidc provider's sign-in asks its issuer for beside ferun-auth's
-- own scopes (ADR 0054): an issuer that puts a person's groups into its
-- tokens only for a scope of its own.
ALTER TABLE access_providers ADD COLUMN scopes text[] NOT NULL DEFAULT '{}',
  ADD CONSTRAINT access_providers_scopes_kind CHECK (kind = 'oidc' OR scopes = '{}');
