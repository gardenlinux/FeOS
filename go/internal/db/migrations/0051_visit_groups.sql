-- SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
-- SPDX-License-Identifier: Apache-2.0

-- The groups a visitor was admitted by (ADR 0054), which the application
-- receives with the visit: of an oidc provider's rule, those the visitor
-- is in.
ALTER TABLE visits ADD COLUMN groups text[] NOT NULL DEFAULT '{}';
