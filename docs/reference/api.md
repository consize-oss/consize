# API reference

The v0.3 HTTP API is served under `/api`. [`openapi/openapi.yaml`](https://github.com/consize-oss/consize/blob/main/openapi/openapi.yaml)
is the source of truth for routes, parameters and response shapes. This page
summarises who may call each one. It describes the `main` branch; the v0.2 API
is different, see [v0.2 maintenance](../maintenance-0.2.md).

## Authentication

`/api/health` needs no token and returns more than a status: plugins and their
configuration diagnostics, storage details, record counts and error text.
Restrict it at a proxy if that matters.

Authentication is **off unless the configuration file enables it**. While it is
off, every request is treated as `local-operator`, who holds every permission, and the
server refuses to listen on anything but a loopback address.

When it is on, send a static bearer token:

```sh
curl -H "Authorization: Bearer $TOKEN" http://127.0.0.1:8080/api/jobs
```

See [Authentication](configuration.md#authentication) for how tokens are
configured and the current limits. The API also accepts a
[browser session](access.md#browser-sessions). The bundled UI has no sign-in page
yet and does not send a token.

A missing or unknown token gets `401`; a token without the permission for a route
gets `403`. Each role is a set of permissions, listed in
[Roles and permissions](access.md). Roles are not ranked: an `admin` token cannot
run a change.

The server does not terminate TLS. It limits only
[repeated attempts](access.md#attempt-limits) to sign in, confirm your identity
or complete setup, with `429` and `Retry-After`. Put a TLS-terminating proxy in front of any listener that leaves the machine. Browser requests are
accepted only from Consize's own address (`auth.public_url`, or loopback) and from
`allowed_origins`, by default the local UI ports. Only Consize's own address can
use a session. A request without an `Origin` header is accepted and `Host` is not
checked, so enable authentication even on loopback.

## Session

| Method | Route | Permission | Purpose |
| --- | --- | --- | --- |
| GET | `/api/auth/status` | public | What a sign-in page needs to show |
| GET | `/api/auth/session` | any caller | Who is calling and their permissions |
| POST | `/api/auth/setup/verify` | public | Check a setup token without using it |
| POST | `/api/auth/setup` | public | Create the first administrator |
| POST | `/api/auth/sign-in` | public | Sign in with a password |
| POST | `/api/auth/reauthenticate` | signed in | Confirm your identity before a sensitive change |
| POST | `/api/auth/reauthenticate/passkey-options` | signed in | Get the browser options to confirm your identity with a passkey |
| POST | `/api/auth/password-reset/complete` | public | Set a new password from a one-time reset value; gives no session |
| POST | `/api/auth/notices/{notice_id}/dismiss` | signed in | Dismiss an administrator notice |
| POST | `/api/account/password` | signed in | Change your password; needs a recent confirmation |
| GET | `/api/service-credentials` | `access.manage` | List service credentials; a signed-in administrator only |
| POST | `/api/service-credentials` | `access.manage` | Create a service credential; needs a recent confirmation |
| POST | `/api/service-credentials/{credential_id}/rotate` | `access.manage` | Replace a credential's value; needs a recent confirmation |
| POST | `/api/service-credentials/{credential_id}/revoke` | `access.manage` | Revoke a credential; needs a recent confirmation |
| GET | `/api/auth/mfa/factors` | signed in | List your confirmed factors and unused recovery codes; open while MFA is being set up |
| POST | `/api/auth/mfa/totp` | signed in | Start TOTP setup and return the key once; needs a recent confirmation; open while MFA is being set up |
| POST | `/api/auth/mfa/totp/confirm` | signed in | Activate the factor with a code; the first factor also returns the recovery codes once; open while MFA is being set up |
| POST | `/api/auth/mfa/passkeys/options` | signed in | Get the browser options to add a passkey; needs a recent confirmation; open while MFA is being set up |
| POST | `/api/auth/mfa/passkeys` | signed in | Add the passkey; the first factor also returns the recovery codes once; needs a recent confirmation; open while MFA is being set up |
| PATCH | `/api/auth/mfa/factors/{factor_id}` | signed in | Rename a factor |
| DELETE | `/api/auth/mfa/factors/{factor_id}` | signed in | Remove a factor; the last one of an administrator or approver stays; needs a recent confirmation |
| POST | `/api/auth/mfa/recovery-codes` | signed in | Replace the recovery codes and return the new set once; needs a recent confirmation |
| POST | `/api/auth/mfa/challenge` | signed in | Finish sign-in with a one-time code or a passkey; only for a session that is waiting for it |
| POST | `/api/auth/mfa/challenge/passkey-options` | signed in | Get the browser options to finish sign-in with a passkey; only for a session that is waiting for it |
| POST | `/api/auth/mfa/recovery` | signed in | Finish sign-in with a recovery code, into a limited session that can only set up a new factor |
| POST | `/api/auth/sign-out` | any session | End the browser session |
| PATCH | `/api/account/profile` | signed in | Change your display name |
| GET | `/api/account/sessions` | signed in | Your live sessions |
| DELETE | `/api/account/sessions/{session_id}` | signed in | End one of your sessions |
| POST | `/api/account/revoke-other-sessions` | signed in | End every session but this one |
| GET | `/api/users` | `access.manage` | Find accounts |
| GET | `/api/users/{user_id}` | `access.manage` | One account |
| PATCH | `/api/users/{user_id}` | `access.manage` | Change role or approval permission; needs a recent confirmation |
| POST | `/api/users/{user_id}/disable` | `access.manage` | Disable an account; needs a recent confirmation |
| POST | `/api/users/{user_id}/enable` | `access.manage` | Enable an account; needs a recent confirmation |
| GET | `/api/users/{user_id}/sessions` | `access.manage` | A person's live sessions |
| DELETE | `/api/users/{user_id}/sessions/{session_id}` | `access.manage` | End one of them; needs a recent confirmation |
| POST | `/api/users/{user_id}/revoke-sessions` | `access.manage` | End all of them; needs a recent confirmation |
| POST | `/api/users/{user_id}/reset-mfa` | `access.manage` | Remove second factors and make the person enrol again; needs a recent confirmation |
| POST | `/api/users/{user_id}/password-reset` | `access.manage` | Create a one-time reset link; needs a recent confirmation |
| DELETE | `/api/users/{user_id}/password-reset` | `access.manage` | Cancel unused reset links; needs a recent confirmation |
| POST | `/api/auth/sso/start` | public | Start single sign-on, or connect it to your account (signed in, with a recent confirmation) |
| DELETE | `/api/account/sso-link` | signed in | Disconnect single sign-on from your account; needs a recent confirmation |
| GET | `/api/auth/sso/callback` | public | Finish a sign-in, a connection or an administrator's test sign-in |
| GET | `/api/settings/sso` | `access.manage` | OIDC provider settings, without the secret; signed-in people only, not tokens |
| PUT | `/api/settings/sso` | `access.manage` | Save, enable or disable the provider; signed-in people only, not tokens |
| POST | `/api/settings/sso/test` | `access.manage` | Check DNS, TLS, discovery, issuer, features and keys; signed-in people only, not tokens |
| POST | `/api/settings/sso/test-sign-in` | `access.manage` | Start a test sign-in; signed-in people only, not tokens |
| GET | `/api/settings/sso/group-mappings` | `access.manage` | List group mappings and the people each is known to affect; signed-in people only, not tokens |
| POST | `/api/settings/sso/group-mappings` | `access.manage` | Give a provider group a role; signed-in people only, not tokens |
| PUT | `/api/settings/sso/group-mappings/{mapping_id}` | `access.manage` | Change a mapping; signed-in people only, not tokens |
| DELETE | `/api/settings/sso/group-mappings/{mapping_id}` | `access.manage` | Remove a mapping; signed-in people only, not tokens |
| GET | `/api/settings/sign-in` | `access.manage` | Whether local sign-in is on, and who depends on it; signed-in people only, not tokens |
| PUT | `/api/settings/sign-in` | `access.manage` | Turn local sign-in on or off; signed-in people only, not tokens |

The `/api/users` operations accept only a signed-in person who holds the
permission, never an API token. See [Managing accounts](access.md#managing-accounts).

## Email settings

Only an administrator who is signed in as a person can use these. A bearer token
gets `401`. Changes and tests also need a recent confirmation.

| Method | Route | Permission | Purpose |
| --- | --- | --- | --- |
| GET | `/api/settings/email` | `access.manage` | Settings, what does not work, and the last result |
| PUT | `/api/settings/email` | `access.manage` | Save settings |
| POST | `/api/settings/email/test` | `access.manage` | Send a test message to your own address |

See [Email](configuration.md#email).

## Health and overview

| Method | Route | Permission | Purpose |
| --- | --- | --- | --- |
| GET | `/api/health` | public | Health, plugin and storage diagnostics |
| GET | `/api/dashboard` | `read` | Summary for the UI |
| GET | `/api/plugins` | `read` | Installed plugins and their health |

## Resources, discovery and evidence

| Method | Route | Permission | Purpose |
| --- | --- | --- | --- |
| GET | `/api/resources` | `read` | List registered resources |
| POST | `/api/resources` | `integrations.manage` | Register a resource |
| GET | `/api/resources/inventory` | `read` | Paged inventory |
| GET | `/api/onboarding` | `integrations.manage` | First connection progress and discovery scope |
| GET | `/api/discovery/runs` | `discovery.run` | Discovery run history |
| POST | `/api/discovery/runs` | `discovery.run` | Queue a rescan |
| POST | `/api/discovery` | `discovery.run` | Run discovery |
| GET | `/api/evidence/collections` | `discovery.run` | Evidence collection tasks |
| POST | `/api/evidence/collections` | `discovery.run` | Queue evidence collection |
| GET | `/api/evidence/quality` | `discovery.run` | Evidence quality assessment |

## Recommendations and safety

| Method | Route | Permission | Purpose |
| --- | --- | --- | --- |
| GET | `/api/recommendations` | `read` | List recommendations |
| POST | `/api/recommendations/generate` | `recommendations.review` | Generate recommendations |
| GET | `/api/recommendations/{recommendation_id}` | `read` | One recommendation |
| POST | `/api/recommendations/{recommendation_id}/accept` | `recommendations.review` | Accept a recommendation |
| POST | `/api/recommendations/{recommendation_id}/reject` | `recommendations.review` | Reject a recommendation |
| POST | `/api/recommendations/{recommendation_id}/regenerate` | `recommendations.review` | Replace it from current evidence |
| GET | `/api/evaluation-runs` | `read` | Evaluation run history |
| POST | `/api/evaluation-runs` | `recommendations.review` | Start an evaluation run |
| GET | `/api/evaluation-runs/{run_id}` | `read` | One evaluation run |
| GET | `/api/recommendations/{recommendation_id}/safety` | `read` | Policy and preflight state |
| POST | `/api/recommendations/{recommendation_id}/evaluate` | `recommendations.review` | Evaluate policy |
| POST | `/api/recommendations/{recommendation_id}/preflight` | `recommendations.review` | Start a preflight |
| GET | `/api/recommendations/{recommendation_id}/preflights` | `read` | Preflight history |
| GET | `/api/preflights/{preflight_id}` | `read` | One preflight |
| POST | `/api/preflights/{preflight_id}/cancel` | `recommendations.review` | Cancel a preflight |
| GET | `/api/policies` | `read` | Active policies |
| GET | `/api/policies/{policy_id}` | `read` | One policy |
| POST | `/api/policies/validate` | `policies.manage` | Validate a policy file |
| POST | `/api/policies/reload` | `policies.manage` | Reload policies |

## Actions

| Method | Route | Permission | Purpose |
| --- | --- | --- | --- |
| POST | `/api/recommendations/{recommendation_id}/plan` | `recommendations.review` | Plan without changing anything |
| POST | `/api/recommendations/{recommendation_id}/execute` | `changes.request` | Request a change |
| POST | `/api/recommendations/{recommendation_id}/cancel` | `changes.recover` | Cancel a job that has not been dispatched |
| POST | `/api/recommendations/{recommendation_id}/reconcile` | `changes.recover` | Compare a job with live state |
| POST | `/api/recommendations/{recommendation_id}/recover` | `changes.recover` | Retry restoring the captured previous state |
| GET | `/api/actions` | `read` | Action attempts |
| GET | `/api/action-records` | `read` | Durable action records |
| GET | `/api/jobs` | `read` | Worker jobs. `limit`, `cursor` or `state` asks for a page |
| GET | `/api/jobs/health` | `read` | Queue health and problems |
| GET | `/api/jobs/{job_id}` | `read` | One job and the commands the caller may use now |
| GET | `/api/jobs/{job_id}/timeline` | `read` | The job's events, oldest first, paged |

On the `cancel`, `reconcile` and `recover` routes the identifier in the path is the
job ID.

The person who calls `execute` is recorded as both requester and approver.
**Consize does not yet require a second person to approve a change.**

## Verification

| Method | Route | Role | Purpose |
| --- | --- | --- | --- |
| GET | `/api/verifications` | `read` | Verification state of each job |
| GET | `/api/verifications/{job_id}` | `read` | Rules, baseline, checks and commands of one job |
| GET | `/api/verifications/{job_id}/attempts` | `read` | Observation history |
| GET | `/api/verifications/outcomes` | `read` | Completed change counts by scope and time |
| GET | `/api/verifications/health` | `read` | Verifier state and backlog |

See the [Verification API](verification-api.md).

## Audit

| Method | Route | Permission | Purpose |
| --- | --- | --- | --- |
| GET | `/api/audit` | `read` | Query audit events |
| GET | `/api/audit/export` | `read` | Export as NDJSON |
| GET | `/api/audit/health` | `read` | Audit persistence health |
| GET | `/api/audit/integrity` | `read` | Consistency checks |

Every role can read the audit history. Only an administrator sees source addresses, browser summaries and failed sign-in attempts. Other roles get the same events without them.

## Next steps

* [Configuration](configuration.md)
* [Policy and preflight API](safety-api.md)
