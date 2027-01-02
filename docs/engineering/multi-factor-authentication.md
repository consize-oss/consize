# Multi-factor authentication

Consize supports time-based one-time codes (TOTP) and one-time recovery codes.
Passkeys are added by CON-114. The code is in `internal/mfa` (the code rules),
`internal/store/postgres_mfa.go` (storage), `internal/session` (what a session
may do) and `internal/api/mfa.go` (the routes).

## Who must use it

| Person | Rule |
|---|---|
| Instance administrator | Must have a second factor to reach anything. |
| Anyone who can approve changes | Same. |
| Everyone else | Optional. Once they set up a factor, it is asked for at every password sign-in. |

The rule is checked on every request from what is stored, not from what the
session held when it began:

- A person who gains the administrator role or the approval permission is held at
  "set up MFA" on their next request, even in a session that is already open.
  Only the routes that set up a factor are open to them.
- A session that was fully signed in stops being active if the person needs MFA
  and has no factor left.
- A session that began before a person's first factor existed ends when that
  factor is confirmed, because it never passed a second factor.
- If the role that needed MFA is taken away before a person finishes, they are
  let through without it.

A person who must use MFA cannot remove their last confirmed factor
(`last_factor_required`). Removal and confirming take the same row lock on the
person, so two simultaneous removals cannot both pass the check. A person who
does not need MFA may remove their last factor; their unused recovery codes are
invalidated, because there is nothing left for them to stand in for.

## Sessions while MFA is not finished

| State | How it starts | What it can reach |
|---|---|---|
| `mfa_required` | Correct password, and the person has a factor | The session itself, sign out, and the two challenge routes |
| `mfa_enrolment_required` | Correct password, and the person needs MFA but has no factor; or a recovery code was used | The session itself, sign out, confirming identity, listing factors, and starting and confirming TOTP setup |
| `active` | A factor was passed or set up, or MFA is not needed | Everything the person's role allows |

A session that starts limited, after the password or after a recovery code,
lasts 10 minutes and activity does not extend it. One that was already open when
a role change required MFA keeps its own expiry and is not extended either. When
the factor is confirmed the session is replaced, under a new token, with the
normal lifetimes.

Anything else returns `mfa_required` or `mfa_enrolment_required` before a handler
runs. A test walks every route and method in each state to hold this.

## Setting up TOTP

1. `POST /api/auth/mfa/totp` returns a new 160-bit key and an `otpauth://` value.
   They are returned once. The page draws the QR code itself; nothing is sent to
   an outside service. Starting again discards the earlier unconfirmed key.
2. `POST /api/auth/mfa/totp/confirm` with a correct code activates the factor. Only
   then does it count for sign-in, appear in the list, or produce an audit event.
3. A setup that is not confirmed within 15 minutes cannot be confirmed, and the
   hourly cleanup deletes it.

Codes are six digits, valid for 30 seconds, and a code from one step either side
of the current one is accepted. A code is accepted once: the step is recorded in
the same statement that accepts it, so of any number of simultaneous requests
with one code exactly one succeeds, and an earlier step is refused once a later
one has been used.

The key is sealed with AES-256-GCM under the identity key (see
[Durable storage](durable-storage.md)) and bound to its factor and person. The
database on its own cannot produce codes. A missing or wrong key is a server
error (`503 unavailable`, with the reason in the log) and never a wrong code, so
it cannot be mistaken for, or used to probe, a person's mistake.

### The key

Set `CONSIZE_IDENTITY_SECRET_KEY` to 32 random bytes in base64, for example
`openssl rand -base64 32`. `CONSIZE_IDENTITY_SECRET_KEY_ID` names it (default
`primary`). To rotate, keep the old key in
`CONSIZE_IDENTITY_PREVIOUS_SECRET_KEYS` as `id=base64` pairs separated by commas.
A key that is set but invalid stops the server at start. With no key the server
starts and logs a warning, and nobody can set up TOTP.

## Recovery codes

- Ten codes are created with a person's first factor and returned once with it.
  `POST /api/auth/mfa/recovery-codes` replaces the set; the old codes stop working
  in the same transaction.
- A code is 80 random bits, shown as `XXXX-XXXX-XXXX-XXXX`. Only a salted keyed
  hash is stored. A submission is compared against every unused code, so the time
  taken does not say which one was close.
- A code is accepted only in a session that already passed the password, and
  only in place of a one-time code. It is used up in one statement, so two
  requests with the same code cannot both work. It does not reset a password.
- The session a recovery code opens is **limited**: it can list factors and set
  up a replacement, and nothing else. It lasts 10 minutes. It becomes a full
  session when a new factor is confirmed. The lost factor stays registered until
  the person removes it from that full session, which the page should ask them
  to do. Until then, whoever holds the lost device and the password can still
  sign in.
- The session and the factor list show how many codes remain. A code is never in
  an email, a log line, an audit event or any later response.

## Recent authentication

A factor-holder confirms identity with the password **and** a current code. The
password alone is accepted only for someone with no factor, and for the limited
session a recovery code opens (the factor is what was lost). The result is bound
to the session, lasts 10 minutes and is not extended. Adding, removing and
replacing factors, and replacing recovery codes, need it.

## Limits on guessing

Codes, recovery codes and the code step of re-authentication use the shared
attempt limits in [Attempt limits](attempt-limits.md) (`Limits.MFA`). Every
attempt is counted in the database **before** the code is looked at, so parallel
requests cannot each see room for one more.

| Limit | Value | When it is reached |
|---|---|---|
| Codes tried in one sign-in | 5 | The fifth wrong code ends the session; sign in again |
| Codes tried by one person, over all sign-ins | 10, then 30 s doubling to 15 min | `429 rate_limited` with `Retry-After`, even for a correct code |

A correct code clears the person's count, so normal use never runs into the
limit. The numbers and what they allow an attacker who knows the password are in
the attempt limits document. Recovery codes have too many bits to guess at any
rate.

The limit can be used to delay a person who is signing in: someone who knows the
password can use up the free attempts. Nothing is disclosed and nothing is
unlocked by it.

## What is recorded

`mfa.factor_added`, `mfa.factor_removed`, `mfa.recovery_codes_generated`,
`mfa.recovery_codes_replaced` and `mfa.recovery_code_used` are written in the same
transaction as the change. `sign_in.succeeded` (with `method` `totp` or
`recovery_code`) is written before the session is opened, and access is refused
if it cannot be written. `sign_in.mfa_failed` records a wrong code, and the
identity store records `sign_in.rate_limited` when a limit is reached. No event holds a code, a key or a hash.

## Not done here

- **Email notices.** A notice when a factor is added, removed or replaced needs
  email to be configured; that arrives with CON-105. The events above are the
  record until then.
- **SSO and MFA.** A person who signs in through the identity provider is trusted
  to have passed the provider's MFA. Whether to require proof of it (the `amr`
  or `acr` claims) is decided with OIDC sign-in in CON-96.
- **First factor.** Someone who knows only an administrator's password, and reaches
  them before they have set up a factor, can set up their own. The first
  administrator and invited people set their own password and factor in the same
  flow (CON-103, CON-116), which closes this for accounts made by Consize. The first administrator is created with a one-time setup token and sets up their factor on their first sign-in. An
  administrator who resets another person's access should also end their
  factors. The local recovery command does: `-clear-mfa` removes them, and a
  restored administrator must set one up again (see
  [Administrator recovery](administrator-recovery.md)).
- **Passkeys.** `method: passkey` returns `invalid_request` until CON-114.
