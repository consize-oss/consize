# Access Tests

The access suite builds Consize, runs it against a new PostgreSQL and uses it over HTTP as a browser or program would. It needs Go and Docker.

```bash
scripts/test/access.sh
```

The script starts the pinned PostgreSQL image on a free local port, runs `test/access` and removes the container. Arguments go to `go test`, for example `scripts/test/access.sh -run TestSessionsEnd -v`. To use your own disposable PostgreSQL, set `CONSIZE_TEST_DATABASE_URL`. Each test creates and drops its own databases, so the user needs `CREATEDB`. One run uses about 50 connections.

Passwords, keys and tokens are generated for each run. The identity provider and mail server are local test servers.

## In CI

`scripts/ci/backend.sh`, which the required check `Backend quality` runs, starts one PostgreSQL for every Go test. A test that needs PostgreSQL calls `pgtest.URL`. Without a database it is skipped on a developer's machine and fails in CI.

## Journeys

| Journey | Covered here | Not covered |
| --- | --- | --- |
| 1. Clean installation to application | Setup token, first administrator, TOTP, recovery codes | Pages in a browser |
| 2. Setup stays closed | After success, restart, upgrade from the first schema with accounts, and a copied database | Restoring from a real backup file |
| 3. Local sessions | Sign in, sign out, idle and absolute expiry, password change ending another browser's session, role change, disabled account | |
| 4. Invitations | | All of it, until CON-116 |
| 5. Single sign-on | Configure, test, enable, sign in to a linked account | Linking, role mapping and group removal, until CON-106; Keycloak |
| 6. Provider unavailable | No session is created, and local sign-in still works | |
| 7. Password reset | A one-time value sets a password, works once and gives no session; MFA is still required; a recovery code works once and reaches only MFA setup | Asking for a reset by email, which `internal/api/email_links_test.go` tests |
| 8. Lost administrator | The recovery command with and without clearing MFA, its confirmation and refusals, the notice and the audit record | Promotion when no administrator is active, and local sign-in while it is off |
| 9. Separate requester and approver | | All of it, until CON-97 |
| 10. Approval no longer valid | | All of it, until CON-97 |
| 11. Kubernetes refuses | | Tested against a real cluster by `TestClusterProviderIdentities`, which CI does not run |
| 12. Connect and discover | | Discovery runs against a real cluster in CI, but with the cluster's administrator. The read-only identity is tested by `TestClusterProviderIdentities`, which CI does not run |
| 13. Service credentials | Create, use, rotate with and without overlap, revoke, restart | |

Passkeys work only over HTTPS, so they are tested with a virtual device in `internal/api`, not here. Accessibility, both themes and browser storage need the sign-in and Settings pages.

## Rules for every route

- **Permissions:** every served operation in the API contract is called by someone signed out, with MFA pending, without the MFA they need, as viewer, operator, approver and administrator, disabled, with an API token and with a service credential. A new route must be in the contract and in the pinned list in `internal/api/routes_test.go`, or CI fails.
- **Other sites:** every write is refused with a missing, wrong or borrowed CSRF value, and from another, missing or null origin.
- **Return addresses:** single sign-on returns only to a path on this installation.
- **Session fixation:** the session value changes at the password, the second factor and every new confirmation, and earlier values stop working.
- **Secrets:** every password, key, token, code and session value used is searched for in the server log, every readable API response including the audit trail, the sent email, the `doctor` output and every database table, as plain text, hexadecimal and base64.

## Time

The server uses the real clock. A test moves time on by making the stored sessions and codes older.

## Adding a test

Make a new `install(t)` for each test and share nothing between tests. Put every generated secret in `private`, so it is searched for and removed from failure output. When you add a protection, break it on purpose and check that a test fails.
