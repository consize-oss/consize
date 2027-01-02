# API contract workflow

## Purpose

`openapi/openapi.yaml` is the canonical contract for the HTTP API implemented by the v0.3 backend and consumed by the frontend. It prevents the handler responses, UI declarations, and integration documentation from becoming separate versions of the same API.

The contract describes behavior that exists today, with one marked exception: [planned operations](#planned-operations). Adding an operation to the document does not create a handler and is not a substitute for implementation work.

## Planned operations

An operation may be agreed before it is built, so the backend and frontend can work in parallel. It must carry:

- `x-consize-status: planned` and a description that starts by saying it is not served
- `x-consize-ticket`, the ticket that builds it
- `x-stability-level: alpha`, which lets its shape change without failing the compatibility check

A test calls every planned operation and expects `404`. The change that implements one removes all three markers, adds the route to the inventory in `openapi_contract_test.go`, and from then on the compatibility gate protects it. Do not call a planned operation from shipped UI code; build against its examples with mocks.

## Authentication and access contract

These rules apply to the operations tagged `Access` (CON-78), served or planned. The decisions behind them are in [ADR 0005](adr-0005-authentication-and-access.md).

**Credentials.** Signed-in people use the `consize_session` cookie (`__Host-consize_session` on HTTPS), which every authenticated operation accepts. Service credentials and configured tokens use `bearerAuth`, and cannot manage access or approve changes. A request with a session cookie always acts as that session, even if it also carries a bearer token. The UI serves `/api` on its own origin and passes requests to the API, so pages use relative addresses and no CORS. CORS never allows credentials. Cookies ignore ports, so any other service on the same host receives them; run Consize on a host that is not shared with untrusted services. Consize issues a session only over HTTPS or loopback. See [Browser sessions](../reference/access.md#browser-sessions) for the settings.

**CSRF.** A state-changing request that uses the cookie sends `X-Consize-CSRF`, copied from the `consize_csrf` cookie, and its `Origin` must be Consize's own address. Anything else gets `csrf_failed`. The value belongs to one session and changes with it. Public operations that change state refuse a foreign `Origin` the same way, and any body that is not `application/json` with `invalid_request`. Requests carrying a secret over public plain HTTP get `insecure_transport`.

**Partial sessions.** A correct password gives `mfa_required` or `mfa_enrolment_required`, lasting at most 10 minutes. `mfa_required` can only answer the challenge, never enrol a factor, so a stolen password cannot add one. `mfa_enrolment_required` can only enrol. Both can read the current session and sign out. The cookie is replaced whenever the state or authentication strength changes.

**Permissions.** `x-consize-access` states what each operation needs:

| Value | Who may call |
| --- | --- |
| `public` | Anyone |
| `public-or-session` | Anyone; some purposes also need a session |
| `any-session` | A session in any state |
| `session-or-bearer` | A session in any state, or a bearer credential |
| `mfa-challenge` | A session in `mfa_required` only |
| `mfa-enrolment` | A session in `mfa_enrolment_required`, or an active session (which also needs recent authentication to add a factor) |
| `signed-in` | Any active session |
| a `Permission` value | An active session (or, on approval requests, a bearer credential) holding that permission |

`x-consize-recent-authentication: true` also needs a sign-in or confirmation in the last 10 minutes. The current-session response returns the caller's permissions; the UI decides what to show from those, never from the role name. Which role grants which permission is in [Roles and permissions](../reference/access.md).

**SSO accounts.** An SSO sign-in relies on the provider's MFA and has no partial state, so require MFA at the provider for anyone who can administer or approve. Group mappings and the default role apply only to accounts provisioned at SSO sign-in without an invitation. Accounts created locally or by invitation, whether accepted with a password or SSO, keep their assigned role, so linking cannot demote an administrator and a sign-in cannot undo a manual change. The role of a group-managed account cannot be set by hand.

**Privilege changes.** MFA requirement is checked on every request. A change that adds a role or permission revokes the person's sessions. A change must never leave no active Instance administrator who can sign in, whether it is made to a user, a group mapping, the SSO provider, sign-in settings or a linked identity. A sign-in method counts only while it is enabled. Disabling a person, or removing their `access.manage`, cancels their pending invitations and revokes service credentials they created or rotated.

**Approvals.** Approving queues the change, and the requester's permission, the approver, policy and state are checked again when it starts. Once CON-28 enforces approval, `POST /api/recommendations/{recommendation_id}/execute` must refuse a change that needs a second person with the stable code `approval_required`, for sessions and bearer credentials alike; otherwise the queue can be bypassed. Configured tokens cannot request approval, because they have no recorded owner, so after CON-28 they cannot make changes that need a second person; use a managed service credential. CON-28 also decides whether `recover` needs approval. An administrator who invites a second account they control could approve their own request through it; invitations and approvals are audited, but the API cannot detect this.

**Rate limits.** Sign-in, setup, invitation, MFA and reset limits count unknown identifiers the same way as real ones, and must delay and not permanently lock an account (CON-94).

**Errors.** The body is `{"error": "...", "code": "..."}`. Branch on `code`, never on `error`. This extends the current `{"error": "..."}` shape and the existing safety conflicts, so no client breaks. SSO failures arrive as `error=` on the redirect, with the values listed on `completeSso`. RFC 9457 `application/problem+json` was not chosen because replacing `error` would break existing clients. The UI's `problemSchema` requires `title` and therefore discards today's error bodies; CON-91 changes it to read `error` and `code`.

**Link tokens.** Setup, invitation, verification and reset tokens travel only in request bodies. Emailed and copied links put the token in the URL fragment (`/invite#token=...`), which browsers do not send to servers.

**Secrets.** Secret inputs are `writeOnly`, and settings report only whether one is stored. A value marked `x-consize-one-time` is returned once. The contract test fails if a response gains an unmarked secret-looking field.

**Public responses.** Sign-in and password-reset requests answer the same way whether or not an account exists. An invitation holder is told when a username is taken, because they have already proven the invitation.

**Pagination.** Users, invitations, sessions and approvals take `limit` (default 50, at most 200) and an opaque `cursor`, and return `next_cursor` and `has_more`.

**Mock data.** Every success and error body has an example that lint checks against its schema. Use those as mock fixtures.

## Namespaces

- **Operational API:** `/api/health` is unauthenticated and intended for process health checks and operators. It must not expose protected product data.
- **Product API:** the other current `/api/*` operations are authenticated product endpoints used by the UI and integrations. They are not being renamed to an invented `/api/v1/public` namespace during this ticket.

The project can introduce explicit public or versioned namespaces later through a reviewed compatibility decision. “Public” means supported for external consumers; it does not mean every internal or operational endpoint must share that namespace.

## Source and generated output

- Canonical source: `openapi/openapi.yaml`
- Lint policy: `redocly.yaml`
- Generated frontend declarations: `ui/lib/generated/api.ts`
- Compatibility scripts and fixtures: `scripts/api/`
- CI check name: `API contract`

The generated TypeScript file is committed so frontend builds do not require generation. It must never be edited manually.

## Local workflow

Install the locked frontend toolchain once:

```bash
npm --prefix ui ci
```

After changing the API contract:

```bash
npm --prefix ui run api:generate
(cd ui && npx --no-install redocly lint ../openapi/openapi.yaml --config ../redocly.yaml)
scripts/api/check-generated.sh
go test ./internal/api -run OpenAPI
```

Install the pinned compatibility checker and compare against the target branch:

```bash
GOBIN="$(pwd)/.tools" go install github.com/oasdiff/oasdiff@v1.29.1
OASDIFF_BIN="$(pwd)/.tools/oasdiff" scripts/api/test-contract.sh
OASDIFF_BIN="$(pwd)/.tools/oasdiff" scripts/api/compare-breaking.sh origin/main
```

Create a bundled artifact and revision manifest:

```bash
scripts/api/bundle.sh /tmp/consize-api-contract
```

The manifest records the Git revision and SHA-256 of the bundle. CI uploads both as evidence; generated distribution files are not committed.

## Change process

1. Change the backend behavior and canonical contract in the same branch.
2. Regenerate `ui/lib/generated/api.ts` with the locked command.
3. Update affected frontend consumers using the generated declarations.
4. Run lint, route tests, generation drift, compatibility tests, and the frontend build locally.
5. Request review for both backend/API behavior and affected frontend usage.
6. Merge only after the required `API contract` check succeeds.

Repository owners must configure branch protection to require the emitted `API contract` check. CODEOWNERS marks the contract surfaces, but repository settings determine the number and independence of required reviewers. Until separate backend and frontend teams exist in CODEOWNERS, the pull request must explicitly record both review perspectives.

## Compatibility policy

CI fetches complete history and calculates a merge base with the pull request target. A missing or invalid Git base fails. The first contract PR has one narrow bootstrap allowance tied to the exact pre-contract commit in `openapi/.bootstrap-base`; after this change reaches `main`, comparisons use the canonical source from the merge base.

`oasdiff v1.29.1` blocks definite `ERR`-level breaking changes. `WARN` findings remain non-blocking because a machine cannot determine every consumer impact, but CI emits each warning as a GitHub annotation and includes the full compatibility report in the job summary. An API-contract reviewer must acknowledge any warning in the pull-request review before merge. A breaking change needs an explicit versioning and migration decision; it must not be hidden by changing the comparison base.

## What automation proves

The gate proves that the description is structurally valid, required operation metadata and response headers exist, generated declarations are deterministic and current, documented routes match the implemented route inventory, planned routes are not served, and detected incompatible schema changes block CI.

It does **not** prove runtime semantics, authorization correctness, latency, idempotency, ordering, side effects, error meaning, or that every response produced by every code path conforms to the schema. Backend tests, integration tests, security review, and human contract review remain required. Future work may add runtime request/response validation, but it must not silently change production behavior.

## Troubleshooting

- **Stale generated declarations:** run `npm --prefix ui run api:generate` and commit the result.
- **Invalid comparison base:** fetch full history and pass a reachable commit or branch. Do not bypass the check.
- **Lint error:** fix the source contract; do not create a broad ignore file. `.redocly.lint-ignore.yaml` holds single-location exceptions, each with its reason.
- **Bundle checksum changed:** expected when the contract changes. Confirm the source diff and generated declarations are part of the same review.
- **Compatibility warning:** read the `API compatibility review` section in the job summary, explain the expected consumer impact in the pull request, and obtain acknowledgement from an API-contract reviewer before merge. Do not treat a green check as automatic approval of WARN findings.
