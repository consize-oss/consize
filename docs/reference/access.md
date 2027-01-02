# Roles and permissions

Consize checks a named permission on every API request. A role is a set of
permissions. Roles are not ranked: an administrator does not automatically hold
everything an operator holds.

| Permission | Allows | Viewer | Operator | Instance administrator |
|---|---|---|---|---|
| `read` | See resources, recommendations, evidence on them, jobs, policies and audit history | Yes | Yes | Yes |
| `discovery.run` | Run discovery and evidence tasks, and see their run records | No | Yes | Yes |
| `recommendations.review` | Generate, evaluate, accept or reject recommendations, and plan or preflight a change | No | Yes | Yes |
| `changes.request` | Run a change on infrastructure | No | Yes | No |
| `changes.approve` | Approve or reject someone else's change | No | If granted | Yes |
| `changes.recover` | Cancel a queued change, or reconcile or recover an unfinished one | No | Yes | Yes |
| `policies.manage` | Validate and reload policies | No | No | Yes |
| `integrations.manage` | Manage plugins, integrations and resource records | No | No | Yes |
| `access.manage` | Manage people, sign-in and credentials | No | No | Yes |

`changes.approve` and `access.manage` are defined, but no API uses them yet.

A role never grants access in AWS, Kubernetes or a database. Those systems
check Consize's own service identity separately.

Permissions apply to the whole installation. The environment and infrastructure
selectors are filters, not access control.

## Configured tokens

Each entry in `auth.tokens` has a `role` of `viewer`, `operator` or `admin`
(Instance administrator). Add `"can_approve": true` to an operator to grant
approval. Consize reads tokens at startup, so restart it after changing one.

```json
{"subject": "deploy-operator", "role": "operator", "token_env": "CONSIZE_OPERATOR_TOKEN"}
```

With authentication off, Consize listens only on loopback and the local user
holds every permission.

Configured tokens are deprecated. Consize logs a warning at startup while any
are configured, and they will be removed in v0.5.0. Replace each one with a
[service credential](#service-credentials). A token is never a person: it cannot
sign in or hold a browser session.

## Service credentials

A service credential lets a script or integration call the API. It is its own
kind of identity. It has a name, a purpose, an owner, an expiry and the
permissions you choose, and no role. It needs the PostgreSQL store and
authentication turned on.

Only a signed-in Instance administrator manages them, and creating, rotating or
revoking one needs a recent confirmation of identity. Bearer credentials,
including configured admin tokens, cannot. The bundled UI has no page for this
yet; call the API.

| Operation | Request |
| --- | --- |
| List | `GET /api/service-credentials` |
| Create | `POST /api/service-credentials` with `name`, `permissions`, `expires_at` and an optional `purpose` |
| Rotate | `POST /api/service-credentials/{credential_id}/rotate`, optionally with `expires_at` and `overlap_seconds` |
| Revoke | `POST /api/service-credentials/{credential_id}/revoke` |

Send the value only as a header:

```sh
curl -H "Authorization: Bearer $CONSIZE_SERVICE_CREDENTIAL" https://consize.example.com/api/resources
```

It is not accepted in a cookie, a query string or the sign-in form. Each value
is 256 random bits beginning `consize_sc_`, so secret scanners can recognize
it. It is shown only in the response that creates or rotates it; Consize stores
only its hash.

**Permissions.** Nothing is selected for you. You can grant `read`,
`discovery.run`, `recommendations.review`, `changes.request`, `changes.recover`,
`policies.manage` and `integrations.manage`. `access.manage` and
`changes.approve` are never granted, so a credential cannot manage users,
sign-in settings or other credentials, or approve a change. For the same reason
it cannot accept a recommendation, even with `recommendations.review`: a person
accepts, and the credential can then run the change. Reading does not come with
the others; grant `read` too if the script reads.

**Expiry and rotation.** An expiry is required and is at most 365 days away.
Rotating returns a new value. The old one keeps working for one hour, or the
`overlap_seconds` you give, up to 24 hours (0 stops it at once), and never past
the expiry it had. Only the most recently replaced value overlaps. Rotation
keeps the expiry unless you give a new one.

**Revocation and owners.** Revoking takes effect on the next request. The person
who creates a credential owns it. Disabling the owner, or whoever last rotated
it, or removing their Instance administrator role, revokes it in the same
change. So does removing whoever was given a replaced value that still works.
Restoring their access does not restore it. A change the credential queued is
cancelled if it has not yet been sent when the credential is revoked or
expires. Check for credentials you
rely on before offboarding an administrator, and recreate them under someone
else first.

**Reports.** The list gives each credential a `status` of `active`, `expiring`
(14 days or less), `expired` or `revoked`, and marks a live one `unused` after
30 days without use. Last use is recorded at most every 5 minutes. Creation,
rotation, revocation, expiry and first use are audited, and audit events show
the credential's name and owner.

### Replace a configured token

1. Create a credential with the permissions the token's role had and the script
   needs. An `admin` token's access and approval permissions cannot be given to
   a credential; a person does that work.
2. Give the script the new value and check that it works. Both work side by side.
3. Remove the entry from `auth.tokens`, unset its variable and restart.

You can remove every entry once people can sign in. No `consize` command or
worker calls the HTTP API with a token, so none needs replacing.

## Browser sessions

A person signs in with a username or email address and a password, and gets a
browser session. This needs authentication turned on and the PostgreSQL store.

### Create the first administrator

There is no default account or password. Create a setup token where Consize runs:

```sh
export CONSIZE_DATABASE_URL=...   # the same database Consize uses
consize setup-token
```

The token is shown once, works once, and lasts 1 hour. Running the command again
replaces it. Consize stores only its hash, and records in the audit history that
one was issued.

Setup has no page in the bundled UI yet. Until it does, call the API through a
port-forward or your HTTPS address. Replace the values, and set `Origin` to the
address you use:

```sh
curl http://127.0.0.1:8080/api/auth/setup \
  -H 'Origin: http://127.0.0.1:8080' -H 'Content-Type: application/json' \
  --data @setup.json
```

`setup.json` holds `token`, `username`, `email` and `password`. Delete it
afterwards. If anything is refused, no account is created and the token still
works.

Setup then closes for good, even if every administrator is later disabled. The
new administrator signs in, and must set up multi-factor authentication before
anything else. That needs an [encryption key](configuration.md#authentication).
Starting Consize also still needs at least one API token in `auth.tokens`.

`consize doctor` shows whether setup is complete and whether the public address,
cookies and encryption key are right.

### Session rules

| Rule | Value |
|---|---|
| Ends without activity | 1 hour |
| Ends regardless of activity | 12 hours |
| Time to finish multi-factor authentication | 10 minutes |
| Sensitive changes need your identity confirmed within | 10 minutes |

An open page that refreshes itself counts as activity.

The browser keeps a random token in a cookie that page scripts cannot read.
Consize stores only its hash. Role changes, disabling an account and revoking a
session apply to the next request, and sessions survive a restart. You can list
your own sessions and end any of them.

### Passkeys

A passkey (a fingerprint, face, PIN or security key) can be a second factor
instead of, or as well as, an authenticator app. It is used after the password.

- Passkeys work only when `auth.public_url` is an HTTPS address with a host name,
  and only at that address. Through a port-forward, use the authenticator app.
- Add more than one, or keep the authenticator app, so that losing a device does
  not lock you out. Recovery codes work in either case.
- **Changing the host name in `auth.public_url` stops earlier passkeys working.**
  Run `consize doctor` with the new configuration before restarting. It says how
  many people are affected, and how many of them would have only recovery codes
  left.

Details and browser support are in
[Multi-factor authentication](../engineering/multi-factor-authentication.md#passkeys).

### Passwords

- 15 characters or more, up to 1024. Spaces and any printable characters work,
  and no mix of character types is required.
- Common and breached passwords are refused, and so is your username or email
  address. The list ships with Consize; nothing is sent elsewhere.
- Changing your password signs out your other sessions and cancels reset links.

A failed sign-in gives the same answer whether the account is unknown, disabled,
has no password, or the password is wrong. Each attempt is in the audit history,
without what was typed.

How passwords are stored is in
[Password hashing](../engineering/password-hashing.md).

### Recovering a locked-out administrator

If an administrator has lost their password, authenticator and recovery codes,
or the identity provider is down and local sign-in is off, the person who runs
Consize can restore that one account. Run this where Consize runs, with the same
database settings and `CONSIZE_IDENTITY_SECRET_KEY` as the server:

```sh
consize recover-administrator -dry-run -reason "phone lost" -reset-password -clear-mfa sam
consize recover-administrator -reason "phone lost" -confirm "recover sam" -reset-password -clear-mfa sam
```

It ends the person's sessions and recovery codes, and can print a one-time value
that sets a new password (30 minutes, once), remove second factors, turn the
account back on, or allow local sign-in for that person for a few hours. The
person must set up a second factor again before anything opens. Every run is in
the audit history, and every administrator sees a notice at next sign-in. Full
details: [Administrator recovery](../engineering/administrator-recovery.md).

### Attempt limits

Wrong passwords and setup tokens are followed by a wait, which doubles each time.
Nobody is locked out for good.

| Counted for | Attempts before a wait | First wait |
|---|---|---|
| One account from one address | 5 | 30 seconds |
| One account from all addresses | 20 | 30 seconds |
| All accounts from one address | 50 | 10 seconds |
| Confirming your identity, in one session | 5 | 30 seconds |
| Confirming your identity, in all sessions | 20 | 30 seconds |
| Setup tokens from one address | 5 | 30 seconds |
| Setup tokens from all addresses | 100 | 1 second, and it does not grow |
| Wrong tries of one reset link | 20 | 30 seconds |
| Wrong reset links from one address | 50 | 10 seconds |
| Reset links one administrator creates | 10 | 30 seconds |

The longest wait is 15 minutes. Counting starts again after an hour without
attempts. If you signed in from an address in the last 30 days, attempts from
other addresses do not hold you up there.

A limited request gets `429 rate_limited` with `Retry-After`, whether or not the
account exists. Each limited period adds one `sign_in.rate_limited` event to the
audit history. An IPv6 `/64` counts as one address.

To let someone try again at once, run this where Consize runs, with the same
database settings as `consize setup-token`:

```sh
consize clear-sign-in-limit sam            # a username or email
consize clear-sign-in-limit 203.0.113.9    # an address
```

You can adjust the limits, but not turn them off. Consize does not start with a
value outside the range.

| Setting | Default | Range |
|---|---|---|
| `auth.limits.attempts` | 5 | 3 to 10. Also sets the limits for all addresses and all sessions, at four times this |
| `auth.limits.source_attempts` | 50 | 20 to 1000. Raise it if many people share one address |
| `auth.limits.max_delay` | `15m` | `1m` to `1h` |

Set `auth.trusted_proxies` correctly. Otherwise everyone seems to come from the
proxy and shares one limit. The reasons for these numbers are in
[Attempt limits](../engineering/attempt-limits.md).

## Managing accounts

Instance administrators find accounts, change roles and approval permission,
disable and enable accounts, and end sessions through the
[API](api.md#session). These operations need a signed-in person, so an API
token cannot use them, and every change needs your identity confirmed in the
last 10 minutes.

- Nobody can change their own role or approval permission, or disable
  themselves. The last active administrator cannot be demoted or disabled.
- A change sends the account `version` you read. If someone changed the access
  since, it is refused with `version_conflict`.
- A change applies to the person's next request. Someone who now needs
  multi-factor authentication and has none is held until they set it up.
- Disabling ends sessions, cancels the invitations and reset links they made,
  withdraws their open approval requests and the approvals they gave, and stops
  changes they asked for or accepted that have not been sent yet. Enabling
  restores sign-in only.
- Removing approval permission withdraws the approvals they gave.

### Resetting a forgotten password

An administrator creates a link for an active account that signs in with a
password, never their own, and gives a reason. Consize shows the link once and
stores only a hash. Hand it to the person over a channel you trust. It works
once, for 30 minutes, and a new link cancels the earlier one. Creating it
changes nothing. Using it sets the password and ends every session, but signs
nobody in, removes no factor and does not verify the email address.

For 24 hours afterwards that account cannot approve change requests made by the
administrator who created the link.

Reset links, and every change above, are in the audit history. Consize does not
send notices yet, and the page that opens a reset link is not built yet.
Without `public_url` the link is a path to put after your Consize address.

While password sign-in is turned off, no link can be created. A link or a
recovery value that already exists can still be spent.

### Resetting lost two-factor authentication

When someone has lost their authenticator and recovery codes, an administrator
confirms who they are by another route and resets their factors, giving a
reason. This removes every factor and recovery code and ends every session. The
person must set up a factor at their next sign-in, even if their role does not
require one. Nobody can reset their own, and for 24 hours the person cannot
approve that administrator's change requests.

Until they enrol, their password is the only thing protecting the account. If
the password may also be known to someone else, reset it too.

### Security notices

When [email](configuration.md#email) is configured and a person's address is
verified, Consize tells them that a reset link was created for them, that their
password was reset, or that their factors were reset. Notices contain no link.

### Address settings

| Setting | Use |
|---|---|
| `auth.public_url` | The HTTPS address people open, such as `https://consize.example.com`. Required to make changes from a browser on that address, and for passkeys. |
| `auth.trusted_proxies` | Addresses or CIDR ranges of the UI server and any proxy that connects to the API. Consize reads `X-Forwarded-*` headers only from these. Default: loopback. |

```json
"auth": {
  "enabled": true,
  "public_url": "https://consize.example.com",
  "trusted_proxies": ["10.0.0.0/16"],
  "tokens": [{"subject": "admin", "role": "admin", "token_env": "CONSIZE_ADMIN_TOKEN"}]
}
```

The UI server has two environment variables, read while it runs:

| Variable | Use |
|---|---|
| `CONSIZE_API_URL` | Where the UI server reaches the API. Default: `http://127.0.0.1:8080`. |
| `CONSIZE_TRUST_PROXY` | Set to `true` only when a proxy in front of the UI sets `X-Forwarded-Proto`, `X-Forwarded-Host` and `X-Forwarded-For` itself, replacing anything the browser sent. |

Only the UI needs to be reachable. Forward its port, or point the ingress at it,
and it passes `/api` to the API. If you changed the API address at build time
with `NEXT_PUBLIC_CONSIZE_API_BASE_URL`, set `CONSIZE_API_URL` instead.

Consize gives out a session only on HTTPS or a loopback address. On any other
address it returns `insecure_transport`.

## Single sign-on provider

Consize can be configured with one OpenID Connect provider. This needs
authentication, PostgreSQL and `auth.public_url`. Settings are stored in the
database and changed through the API; the configuration file holds only the
encryption keys, the public address and the loopback setting above. There is no
second place to define the provider, so nothing takes precedence over it.

**Signing in through the provider is not available yet.** This release saves,
tests and enables the provider.

An administrator's browser session is required; tokens are refused. Saving,
testing and enabling need authentication within the last 10 minutes.

1. `GET /api/settings/sso` returns `callback_url`. Register that exact address
   with the provider, for a confidential client using the authorization code
   flow with PKCE (`S256`).
2. `PUT /api/settings/sso` with `enabled` false saves a draft. Send the client
   secret as `client_secret`, which is encrypted before it is stored and never
   returned, or name in `client_env_variable` an environment variable that
   `auth.client_credentials` declares for this issuer.
3. `POST /api/settings/sso/test` reports `dns`, `tls`, `discovery`, `issuer`,
   `features` and `keys` separately.
4. `POST /api/settings/sso/test-sign-in` returns an address to open. Signing in
   there proves the client ID, secret and callback. The browser returns to
   `/?sso_test=passed`, or `/?error=...&check=...`. It changes no session and
   creates no account.
5. `PUT` again with `enabled` true.

Changing the issuer, client ID, secret, scopes, certificate authority or public
address returns the provider to draft, so it must be tested again. So does a new
value in the environment variable, after a restart. A test at a new public
address does not enable the provider: save with `enabled` true again.

| `check` after a failed test sign-in | Next step |
|---|---|
| `session` | Sign in as an administrator in this browser, then start again |
| `state` | The attempt was used, expired or started in another session: start again |
| `provider` | The provider reported an error: check the client's settings there |
| `client_credential` | Check the client ID, secret and callback address |
| `token_endpoint` | Check that Consize can connect to the provider's token endpoint |
| `id_token` | Check the client ID, the provider's signing keys and its clock |
| `settings_changed` | The settings changed during the test: start again |
| `dns`, `tls`, `discovery`, `issuer`, `features`, `keys` | Run the connection test |

### Signing in through the provider

`POST /api/auth/sso/start` with `{"purpose":"sign_in","return_to":"/"}` returns
the provider address to open. The provider returns to the same callback, which
gives the browser a Consize session and no provider token.

Only a person whose provider identity (issuer and subject) is already linked to
an active account gets in. Email address and name never identify an account.
Consize cannot create that link yet (CON-106), so the sign-in page does not
offer single sign-on, and nobody is added or given a role by signing in.

| `check` on `/sign-in?error=...` | Meaning |
|---|---|
| `not_linked` | The provider verified the person, but no account is linked |
| `account` | The linked account is disabled |
| `provider` | The provider reported an error, or the person cancelled |
| `settings_changed` | The settings changed, or single sign-on was turned off |
| `client_credential`, `token_endpoint`, `id_token`, `discovery`, `keys` | An administrator should run the connection test |

Signing out ends the Consize session. The session at the provider may continue.

### Addresses Consize will call

The issuer address comes from an administrator, and the token and key addresses
from the provider. Every connection, including after a redirect, is checked
against the address the name resolved to. Link-local, cloud metadata,
unspecified and multicast addresses are refused, and so is loopback unless
`auth.allow_loopback_issuer` is set. **Private network addresses are allowed**,
because providers are often self-hosted, so an administrator can make Consize
request an HTTPS address inside your network. Restrict outbound traffic where
that matters. `HTTP_PROXY` and `HTTPS_PROXY` are not used for these requests.
Requests are limited to 10 seconds, 1 MiB and 3 redirects.

For a provider with a private certificate authority, send its PEM certificate as
`ca_certificate`.

### Changing or turning off the provider

Accounts already linked stay tied to the issuer they were linked with; a new
issuer does not inherit them. `sso_only_users` counts the people who would have
no way to sign in without single sign-on. Turning it off or changing the issuer
is refused while no active administrator has a password. While local sign-in is
disabled, the provider cannot be turned off or have its connection changed.

A change of `auth.public_url`, or of a secret held in an environment variable,
also returns the provider to draft. It stays off until a signed-in
administrator tests it and saves it with `enabled` true again. Make such changes
while local sign-in is enabled, so that nobody is left without a way in.

## Upgrading

Earlier versions ranked roles, so access changes for existing tokens:

- **`admin` tokens can no longer run a change.** `execute` returns `403`. Add an
  `operator` token for whoever runs changes.
- `operator` tokens can now run discovery, read its run records, and recover an
  unfinished change. These needed `admin` before.

`viewer` tokens are unchanged.

## Errors

| Status | `code` | Meaning |
|---|---|---|
| `401` | `not_signed_in` | No credential, or one Consize does not recognize |
| `401` | `session_expired` | The session ended or was revoked |
| `401` | `invalid_credentials` | The username, email or password is not correct |
| `401` | `mfa_code_invalid` | The code or passkey was not accepted |
| `403` | `permission_denied` | The caller lacks the permission named in `error` |
| `403` | `mfa_required`, `mfa_enrolment_required` | The session has not finished multi-factor authentication |
| `403` | `recent_authentication_required` | Confirm your identity, then try again |
| `403` | `csrf_failed` | The request did not come from a Consize page |
| `403` | `insecure_transport` | Sign-in, setup or a session was used over public plain HTTP |
| `400` | `token_invalid` | The setup token or reset link is wrong, or was cancelled or replaced |
| `409` | `setup_complete` | The first administrator already exists |
| `409` | `passkey_unavailable` | Passkeys cannot be used at this address, or you have none for it |
| `409` | `feature_not_configured` | Password sign-in is off, or the account has no password |
| `409` | `own_account_change` | You cannot make this change to your own account |
| `409` | `last_administrator` | The change would leave no active administrator |
| `409` | `version_conflict` | Reload the account and try again |
| `409` | `user_disabled`, `no_local_password` | No reset link for this account |
| `410` | `token_expired`, `token_used` | The setup token is more than 1 hour old, or a reset link expired or was used. Ask for a new one |
| `422` | `validation_failed` | A field needs attention; see `violations` |
| `429` | `rate_limited` | Too many attempts; wait for the time in `Retry-After` |
| `503` | `unavailable` | Consize could not check the session, password or attempt limits |

A refused request changes nothing. `permission_denied` is recorded in the audit
history as `access.denied`.
