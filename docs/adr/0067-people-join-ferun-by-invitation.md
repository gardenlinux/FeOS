# ADR 0067: People join FeRun by invitation, and an invitation is sent to an address

**Status:** Accepted · **Date:** 2026-12-02

Nobody makes themselves a FeRun account any more. A person FeRun does
not know becomes a person at their first sign-in only if that sign-in
began on an open invitation's page, or if they are an operator. An
admin invites someone by their e-mail address: ferund mails the
invitation's link there, and the link is the mail's alone. The person
opens it and signs in as that address. If they have no account at the
provider yet, ferund sends them to the provider first, to make one, and
the provider sends them back. This amends ADR 0031.

## Context

ADR 0031 let everyone the provider lets in sign in: "Whom the provider
lets in, and to which products, is the provider's." At FeCore ID
(FeCode ADR 0020) a company's whole domain is let in without an invite.
So every person of such a company could open run.fecore.dev, became a
person there, and with `--project-creation people` could make projects
on the account `default`, which the installation pays for. That was
open sign-up in all but name, and it is not what the installation
wants: FeRun at run.fecore.dev is for the people someone brings in.

Invitations existed (ADR 0031, ADR 0059), but only as links an admin
copied and passed on; FeRun sent no mail. And a person outside a
company domain could not get in through one, because FeCore ID asked
for an invite of its own before it made them a password.

## Decision

### Who becomes a person

- A sign-in of an issuer and subject FeRun has no person for is
  **refused**, with a page that says FeRun is by invitation, unless:
  - the provider's `groups` claim makes it an **operator's**, or
  - it **began on an open invitation's page** (`/invite/<token>` was
    where the sign-in started): then the person is recorded, and the
    page offers the invitation to accept, as before.
- A person FeRun knows signs in as before, invitation or not. A
  refusal is recorded in the activity (`sign_in_refused`), with the
  subject and address, never a token.
- **An invitation to FeRun itself**, without a project, is an
  operator's invitation to the account `default` as `member` (ADR
  0059): the person comes in with no project and makes projects of
  their own there (with `--project-creation people`). The console
  offers it on the operators' People page, "Invite people to FeRun";
  its mail says "invited you to FeRun".
- There is no switch for the old behaviour. An installation that wants
  open sign-up makes such an invitation without an address and passes
  the link on.
- Nothing matches a person by address: whoever holds the link takes the
  invitation, as ADR 0031 has it. The address only says where the link
  went.
- An access token an integration's app holds for a person (ADR 0056)
  makes nobody known: a person FeRun has not recorded is refused there
  too.

### An invitation is sent to an address

- `POST /api/v1/project/invitations` and
  `POST /api/v1/accounts/{account}/invitations` take an optional
  `email`. With one, ferund mails the link there and keeps the address
  with the invitation (`invitations.email`, migration 0049). The answer
  holds **no secret**, so the link reaches nobody but the mailbox; the
  lists show the address. Without one, the answer holds the secret and
  the page's URL once, as before.
- A mail that does not go out revokes the invitation and answers 502:
  no link lives that nobody holds.
- ferund sends no mail without `--mail-smtp-host`; an invitation with an
  address is then 409. `/auth/config` says `mail: true|false`, and the
  console offers the address field only where it is true.
- The mail is plain text with an HTML part beside it. The HTML loads
  nothing from outside (the mark goes inline, `cid:`) and uses the
  console's light colours on white. It claims no dark mode: mail
  programs in dark mode darken it on their own, and only white turns
  black cleanly (Outlook on a phone paints every background grey once a
  mail says it brings dark colours), so the page and the card are white
  and nothing else is tinted. It names who invited, the scope and the
  role, what the role allows, how the person signs in, and until when
  the link works.

### An invitation made in an integration's app

- A project's admin also invites from an integration's app, with their
  own access token (ADR 0056). The mail, the link and the page that
  accepts are the same; the invitation may name a page of that app
  (`continue`, `invitations.continue_url`, migration 0052), which opens
  once it is accepted.

### Signing in with an invitation

- A sign-in that begins on an open invitation's page with an address
  signs in as that address (`login_hint`), unless the person typed
  another.
- **The provider's signup door** (`--oidc-signup-url`, optional, with a
  Bearer token from `--oidc-signup-token-file`): before sending the
  browser to the provider, ferund posts `{email, next}` there, `next`
  being `/auth/login?next=/invite/<token>` on its own public URL. An
  answer with a `url` means the address has no account yet: the browser
  goes there, makes one and comes back to `next`, which starts the
  sign-in again. An empty answer, or a door that fails, sends the
  browser to the provider as without one.
- Since ferund asks the door only for an invitation it mailed and the
  link is in nobody's hands but the mailbox's, the click on it proves
  the address; the provider makes no mail of its own.
- FeCore ID implements the door (`POST /internal/signup`, its README):
  a company's address and one with an account get no `url`; any other
  gets a single-use link of an hour to "choose your password", which
  leads back to `next`, and only to a page of one of its apps.

## Consequences

- People at a company with a sign-in of its own no longer appear in
  FeRun by opening it; an operator or a project's admin invites them.
  The people FeRun already knows keep their access.
- An invitation link that an admin passed on still brings in whoever
  opens it. That is the admin's choice; the mailed one is the default
  in the console.
- FeRun needs an SMTP server to invite by address. run.fecore.dev
  sends from `noreply@fecore.dev` through Amazon SES (eu-central-1):
  DKIM, `mail.fecore.dev` as the MAIL FROM domain and DMARC
  `p=quarantine` on `fecore.dev`; an IAM user may send as that address
  alone.
- FeCode and FeChat sign in at FeCore ID as before: what they let a
  person do is theirs. FeCode reaches a person in FeRun only if FeRun
  knows them (ADR 0056), so FeCode's people too come in by invitation,
  one that an admin may send from FeCode and that leads back there.
