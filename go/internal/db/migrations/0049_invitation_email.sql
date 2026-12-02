-- SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
-- SPDX-License-Identifier: Apache-2.0

-- An invitation is sent to an address (ADR 0067): email is the address
-- ferund mailed its link to, NULL for a link its maker passed on. The
-- address is for the people who list the invitations; whoever opens the
-- link takes it, as before.
ALTER TABLE invitations ADD COLUMN email text CHECK (email IS NULL OR length(email) BETWEEN 3 AND 254);
