# Multi-factor authentication

Consize supports time-based one-time codes (TOTP), passkeys and one-time recovery
codes. The code is in `internal/mfa` (the code rules), `internal/passkey` (the
WebAuthn rules), `internal/store/postgres_mfa.go` and `postgres_passkey.go`
(storage), `internal/session` (what a session may do) and `internal/api/mfa.go`
and `passkeys.go` (the routes).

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

A person who must use MFA cannot remove their last working factor
(`last_factor_required`). A passkey for another address does not count as working. Removal and confirming take the same row lock on the
person, so two simultaneous removals cannot both pass the check. A person who
does not need MFA may remove their last factor; their unused recovery codes are
invalidated, because there is nothing left for them to stand in for.

## Sessions while MFA is not finished

| State | How it starts | What it can reach |
|---|---|---|
| `mfa_required` | Correct password, and the person has a factor | The session itself, sign out, and the challenge routes |
| `mfa_enrolment_required` | Correct password, and the person needs MFA but has no factor; or a recovery code was used | The session itself, sign out, confirming identity, listing factors, and setting up TOTP or a passkey |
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

## Passkeys

A passkey is a second factor, used after the password. It can also confirm a
person's identity. Consize does not offer sign-in without a password.

### Where they work

A passkey belongs to one host name. The host name and the allowed page address
come from `auth.public_url`, never from a request. `GET /api/auth/status` has
`passkeys_available`, and when that is false `passkeys_unavailable_reason`:

| Reason | Meaning |
|---|---|
| `public_address_missing` | `auth.public_url` is not set |
| `https_required` | `auth.public_url` is a plain HTTP address |
| `ip_address` | `auth.public_url` is an IP address, which WebAuthn does not accept |
| `different_address` | This request did not come through `auth.public_url` over HTTPS, for example through a port-forward |

The passkey routes answer `409 passkey_unavailable` in the same cases. TOTP works
everywhere, so the first administrator sets up TOTP over the port-forward and can
add a passkey once the HTTPS address works. The page should suggest it then and
not require it.

### Registering

1. `POST /api/auth/mfa/passkeys/options` returns `public_key`, for
   `PublicKeyCredential.parseCreationOptionsFromJSON()`, and an `enrolment_id`.
   Passkeys the person already has here are excluded, so a device is not
   registered twice.
2. `POST /api/auth/mfa/passkeys` takes the `enrolment_id`, a name and the
   credential as `toJSON()` gives it. If it is a person's first factor, recovery
   codes are returned once.

A person can have up to 10 factors of either kind, and can rename and remove them.

### Using one

`POST /api/auth/mfa/challenge/passkey-options` starts a sign-in check and
`POST /api/auth/reauthenticate/passkey-options` an identity check. The answer
goes to `/api/auth/mfa/challenge` or `/api/auth/reauthenticate` with
`method: passkey`. Confirming identity with a passkey does not ask for the
password, because the device has already checked the person.

### What is checked

- **Challenge.** Made by the server, kept in `passkey_challenges`, tied to one
  session and one purpose, and valid for 5 minutes. It is deleted before the
  answer is looked at, so it works once even if the answer is wrong. Asking again
  replaces it.
- **Origin and host**, against `auth.public_url`. Framed pages from another site
  are refused.
- **The person.** User presence and user verification (fingerprint, face or PIN)
  are required.
- **The signature**, against the person's own passkeys only.
- **The counter.** It must go up. If it does not, a copy of the passkey may be in
  use: the attempt is refused and recorded with the reason `counter`. The passkey
  is not removed, and the person can use another factor. Synced passkeys always
  report zero, which is accepted for as long as the stored value is zero too.

Every failure returns the same `mfa_code_invalid`; the log has the reason. A
cancelled prompt sends nothing and costs no attempt.

Consize stores the credential ID, the public key, the counter, the transports the
browser reported (a hint for the next prompt), whether the passkey can be and is
synced, and the host name. It never receives a private key or a fingerprint.

**Attestation is not requested.** It would identify the make of a device, which
Consize does not use, and some browsers then show an extra permission prompt. The
consequence is that an installation cannot allow only certain devices.

### Changing the host name

Passkeys registered for the earlier host name stop working when the host in
`auth.public_url` changes. A new port on the same host keeps them. Before
restarting with a new address, run `consize doctor` with the changed
configuration: it says how many passkeys and people are affected, and
how many of those people have no other factor. The server logs the same when
it starts.

People with TOTP sign in as before. People with only earlier passkeys need a
recovery code and then set up a new factor. Earlier passkeys stay listed with
`usable: false` until they are removed, and work again if the address changes back.

### Browsers

The page needs `PublicKeyCredential.parseCreationOptionsFromJSON()`,
`parseRequestOptionsFromJSON()` and `toJSON()`, which Chrome and Edge have from
version 129, Firefox from 119 and Safari from 18.4, according to the
[Chrome developer blog](https://developer.chrome.com/blog/passkeys-updates-chrome-129).
In an older browser, use the authenticator app.

| Browser | Checked on 2 January 2027 |
|---|---|
| Chrome 159 and Chromium 156 on macOS | The whole flow with a virtual authenticator: register, sign in, confirm identity, refused prompt, second passkey, removal, changed host name |
| WebKit build from Playwright | Reads the options. It has no virtual authenticator, so nothing was registered |
| Safari, Firefox, Edge | Not checked |

No physical security key, phone or password manager has been tried. These checks,
and the sign-in pages themselves, belong with the frontend work.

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

A factor-holder confirms identity with a passkey, or with the password **and** a
current code. The
password alone is accepted only for someone with no factor, and for the limited
session a recovery code opens (the factor is what was lost). The result is bound
to the session, lasts 10 minutes and is not extended. Adding, removing and
replacing factors, and replacing recovery codes, need it.

## Limits on guessing

Codes, passkeys, recovery codes and the code step of re-authentication use the shared
attempt limits in [Attempt limits](attempt-limits.md) (`Limits.MFA`). Every
attempt is counted in the database **before** the code is looked at, so parallel
requests cannot each see room for one more.

| Limit | Value | When it is reached |
|---|---|---|
| Codes and passkeys tried in one sign-in | 5 | The fifth failure ends the session; sign in again |
| Codes and passkeys tried by one person, over all sign-ins | 10, then 30 s doubling to 15 min | `429 rate_limited` with `Retry-After`, even for a correct code |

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
transaction as the change. `sign_in.succeeded` (with `method` `totp`,
`passkey` or `recovery_code`) is written before the session is opened, and access is refused
if it cannot be written. `sign_in.mfa_failed` records a wrong code or passkey, and the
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
- **Passwordless sign-in.** A passkey is only a second factor.
