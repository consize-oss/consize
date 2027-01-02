# Invitations

Consize has no public registration. A person joins because an Instance
administrator invites them. An invitation names an email address and a role, and
nothing the invited person sends can change either.

The routes are in the [API reference](../reference/api.md). This page explains
the rules behind them.

## Who can invite

Only a signed-in Instance administrator. Service credentials and deployment
tokens cannot, because an invitation belongs to a person. Creating, sending
again and cancelling also need a recent confirmation of identity.

An inviter cannot give more than their own access management allows. Today only
an administrator holds it, so an administrator can invite into any role. The
store checks this against the inviter's current record every time, not only
against the session:

- when the invitation is created;
- when the link is inspected or used;
- when the inviter is demoted or disabled, which cancels every invitation they
  still have open, in the same transaction.

A link whose inviter has lost the authority is answered as cancelled, and the
invitation is ended the first time someone tries it, even if a change reached
the database by another route.

## Creating one

Send an email address, a role (`viewer`, `operator` or `admin`) and, for an
operator or administrator, whether they may approve changes. A viewer cannot
approve. The default role in the interface is Viewer.

- The link lasts 24 hours. Only a SHA-256 hash of its secret is stored.
- One live invitation per address, compared without case. A second one is
  `invitation_pending`: send the first again instead. One that has run out no
  longer counts and is recorded as expired when the address is invited again.
- An address that already has an account is `identifier_taken`. This is shown to
  the administrator only. Nothing on the public pages says whether an address
  has an account.

## How the link is delivered

| Situation | What happens | `delivery` | Link in the response |
|---|---|---|---|
| Email is set up, with an encryption key and an `https` public address | Consize queues the message. | `sent` | No |
| Otherwise | The administrator delivers it. | `not_configured` | Yes, once |
| Email is set up but the message could not be queued | The invitation exists and nobody holds its link. Send it again. | `failed` | No |

`sent` means that the message is queued or the mail server took it. It does not
mean that it arrived. If the mail server later refuses the message for good, the
list shows `failed`. With email off, nothing says that a message was sent.

A link that the administrator delivers is built from `auth.public_url`. If none
is set, it is built from the address in use only when the administrator is
working from the computer Consize runs on, and the response carries the warning
`local_address_only`: the link opens only from that computer. With neither,
nothing is created and the answer is `feature_not_configured`.

The secret is in the fragment (`/invite#token=...`), so the browser sends it to
no server and puts it in no `Referer`. The public routes take it in a request
body, and every response that handles it is `no-store` with
`Referrer-Policy: no-referrer`.

## Sending again and cancelling

Sending again keeps the invitation, makes a new link, ends the old one in the
same transaction and starts the 24 hours again. It works for an invitation that
has run out. The old link answers `token_cancelled`. An accepted or cancelled
invitation cannot be sent again (`invitation_not_pending`). Cancelling ends the
link at once.

## Accepting with a password

`inspect` shows the minimum: the installation name, the invited address, the
role, the approval permission, when the link ends, how this installation lets
the person join now, and whether a password sign-in will ask for a second
factor. It does not use the link.

`accept` takes the secret, a username, an optional display name and a password.
It refuses any other field. In one transaction it checks the inviter, consumes
the link, creates the account and sets the password. If anything fails, such as
a username that is taken, nothing is created and the same link works again. Of
any number of simultaneous acceptances exactly one succeeds, and the others are
told the link was used.

The new person is signed in. An administrator, an approver or anyone else who
needs a second factor gets a session that can do nothing but set one up, so MFA
is enrolled before anything else opens.

Someone who is already signed in must sign out first (`already_signed_in`), so
that no one joins as another person by mistake.

### The address is verified only when Consize sent the link

If Consize emailed the link to the address, opening it proves the person reads
that mailbox, and the address is marked verified. A link that an administrator
copied and delivered by another route proves nothing, so the address stays
unverified, and stays so if the email failed.

## Joining through single sign-on

`POST /api/auth/sso/start` with `purpose: accept_invitation` and the
`invitation_token` checks the link first, so a dead link is refused before anyone
reaches the provider. The link's hash travels with the sign-in attempt on the
server. The browser never carries it through the provider.

When the provider returns, Consize creates the account and links
`issuer + sub` only if all of these hold:

- the ID token verified, as for any sign-in;
- it carries an `email` claim equal to the invited address, compared without case;
- `email_verified` is true. A boolean is read as it is, and the string `true`
  counts because some providers send it that way. Anything else, or nothing,
  does not;
- that `issuer + sub` is not already linked to anyone.

The role and the approval permission are the invitation's. The provider's
groups are not read here. The username comes from the part of the address
before the `@`, cleaned to what a username allows and numbered if it is taken.
Because the provider vouched for the address, the new account's address is
verified.

An identity that belongs to an existing account never signs in through an
invitation and never uses it up. An existing account is never reached by an
address that matches. Matching the address is not enough to become that person,
on either path. Linking an SSO identity to an existing account is a separate
flow (CON-106).

A refusal goes to `/sign-in` with a fixed `check`: `invitation_email`,
`invitation_email_unverified`, `invitation_expired`, `invitation_used`,
`invitation_cancelled`, `already_linked`, `username_taken` or `signed_in`. Text
from the provider is never passed on. The invitation is still usable after a
refusal that did not use it.

## Failures the public can see

| Answer | Meaning |
|---|---|
| 400 `token_invalid` | Not a link secret, or it matches nothing. |
| 410 `token_expired` | It ran out. |
| 410 `token_used` | It was accepted. |
| 410 `token_cancelled` | It was cancelled, replaced by a newer link, or its inviter no longer holds the access. |

Only someone who holds the secret can tell the states apart. Every lookup is
counted by the [attempt limits](attempt-limits.md) per link and per source
address.

## Audit

| Event | When |
|---|---|
| `invitation.created` | A link was made. Holds the role, the approval flag, how it is delivered and when it ends. |
| `invitation.resent` | A new link replaced the old one. |
| `invitation.cancelled` | An administrator cancelled it, or its inviter lost access (`inviter_lost_access`, `inviter_disabled`). |
| `invitation.expired` | An invitation that ran out was ended because the address was invited again, or sent again. |
| `invitation.accepted` | An account was made. The person is the actor. |
| `invitation.failed` | A link that belongs to an invitation was refused, with the reason. Visible to administrators only, because it holds a source address. |

No event holds the link, its hash or the invited address. Guesses at links that
match nothing are not recorded, because anyone can make them and they name no
invitation. The limits slow them down.

## Locking

Every transaction that touches an invitation takes its locks in one order: the
inviter's user row, the invitation, then its one-time token. Accepting, cancelling,
sending again, creating and demoting an inviter therefore cannot wait on each
other. A test runs them together.

## Not built here

- Public registration, bulk invitation and domain-wide automatic access.
- Choosing a scope: roles are instance-wide.
- Security notices by email about invitations (CON-105).
- Linking an SSO identity to an existing account, group mapping and removing
  access at the provider (CON-106).
