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
anything else. That step is not available yet, so keep an `admin` token
configured for now.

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

### Passwords

- 15 characters or more, up to 1024. Spaces and any printable characters work,
  and no mix of character types is required.
- Common and breached passwords are refused, and so is your username or email
  address. The list ships with Consize; nothing is sent elsewhere.
- Changing your password signs out your other sessions and cancels reset links.

A failed sign-in gives the same answer whether the account is unknown, disabled,
has no password, or the password is wrong. Each attempt is in the audit history,
without what was typed. Sign-in attempts are not rate limited yet.

How passwords are stored is in
[Password hashing](../engineering/password-hashing.md).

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
- Adding access signs the person out, so multi-factor authentication applies at
  their next sign-in. Removing access applies to their next request.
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

### Address settings

| Setting | Use |
|---|---|
| `auth.public_url` | The HTTPS address people open, such as `https://consize.example.com`. Required to make changes from a browser on that address. |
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
| `403` | `permission_denied` | The caller lacks the permission named in `error` |
| `403` | `mfa_required`, `mfa_enrolment_required` | The session has not finished multi-factor authentication |
| `403` | `recent_authentication_required` | Confirm your identity, then try again |
| `403` | `csrf_failed` | The request did not come from a Consize page |
| `403` | `insecure_transport` | Sign-in, setup or a session was used over public plain HTTP |
| `400` | `token_invalid` | The setup token or reset link is wrong, or was cancelled or replaced |
| `409` | `setup_complete` | The first administrator already exists |
| `409` | `feature_not_configured` | Password sign-in is off, or the account has no password |
| `409` | `own_account_change` | You cannot make this change to your own account |
| `409` | `last_administrator` | The change would leave no active administrator |
| `409` | `version_conflict` | Reload the account and try again |
| `409` | `user_disabled`, `no_local_password` | No reset link for this account |
| `410` | `token_expired`, `token_used` | The setup token is more than 1 hour old, or a reset link expired or was used. Ask for a new one |
| `422` | `validation_failed` | A field needs attention; see `violations` |
| `503` | `unavailable` | Consize could not check the session or password |

A refused request changes nothing. `permission_denied` is recorded in the audit
history as `access.denied`.
