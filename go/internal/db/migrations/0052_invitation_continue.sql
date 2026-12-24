-- SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
-- SPDX-License-Identifier: Apache-2.0

-- An invitation made in an integration's app leads on to it (ADR 0056):
-- continue_url is the app's page where whoever accepted the invitation
-- goes on, NULL for one made in the console.
ALTER TABLE invitations ADD COLUMN continue_url text CHECK (length(continue_url) <= 2000);
