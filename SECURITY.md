# Consize security design

Repository security findings, blocking thresholds, scanner-failure behavior,
and time-limited exceptions are governed by the
[CI Security Policy and Exception Standard](docs/engineering/ci-security.md).
That policy is enforced by the versioned files under `.github/security/` and
the `Security policy` CI check.

Consize can **change production infrastructure**. Its threat model is therefore
its own worst case: whoever controls Consize controls whatever Consize's provider
identities can change.

This document describes v0.3 on the `main` branch. Anything not built is marked
**planned**. The released v0.2 line has a different design, including local user
accounts; see [its security document](https://github.com/consize-oss/consize/blob/v0.2.0/SECURITY.md)
and [v0.2 maintenance](docs/maintenance-0.2.md).

## 1. Current limits

Read these before deploying v0.3.

- **No sign-in.** The API can hold a browser session for a person, but there is no
  sign-in page, password check, MFA or OIDC yet. Access control is a list of
  static bearer tokens.
- **Authentication is off unless you enable it.** While it is off, every request
  holds every permission, and the server refuses non-loopback addresses. Any
  local process can reach a loopback listener, and a web page may be able to
  reach it through DNS rebinding. Enable authentication even on loopback.
- **No independent approval.** The person who requests a change is recorded as
  its approver.
- **The bundled UI cannot send a token** or show who is signed in.
- **`GET /api/health` is public and detailed.** It reports plugins and their
  configuration diagnostics, storage details, record counts and error text.
- **No TLS and no general request rate limiting** in the server. Attempts to
  sign in, confirm your identity or complete setup are limited.
- **The audit history is not tamper-proof.**
- **No published v0.3 container image or Helm chart.**

## 2. Identity and access

- Tokens are read at startup from environment variables named by `token_env` in
  the configuration file. Each must be at least 24 characters. See
  [Authentication](docs/reference/configuration.md#authentication).
- Each token has a `subject` and one role: `viewer`, `operator` or `admin`. A
  role is a set of [permissions](docs/reference/access.md) and is not ranked. An
  `admin` token cannot run a change.
- The server checks a permission on every route except `GET /api/health` and the
  [session routes](docs/reference/api.md#session), and
  refuses to start if a route declares none. The
  [API reference](docs/reference/api.md) lists the permission for each route, and
  a test holds that list to the server.
- Over the HTTP API, the actor in actions and audit events is the token's
  `subject`; a client cannot choose it. People who share a token are
  indistinguishable.
- **The command line has no authentication.** Anyone who can run `consize` with
  the configuration, the store and a kubeconfig can request and approve changes
  under any name given to `-actor`.
- Tokens do not expire. To revoke one, change the configuration or variable and
  restart.

**Planned:** human accounts, MFA, OIDC and a second person for
approval. None of it protects a deployment today. The decisions are recorded in
[ADR 0005](docs/engineering/adr-0005-authentication-and-access.md).

## 3. Provider access

A Consize role decides what a caller may ask for. Kubernetes RBAC decides what
Consize can do. Keep the second as narrow as you would with the first absent.

- Discovery needs only read access. Start from
  [`examples/rbac/kubernetes-discovery.yaml`](examples/rbac/kubernetes-discovery.yaml).
- Applying changes needs `update` on Deployments. Bind
  [`examples/rbac/kubernetes-apply.yaml`](examples/rbac/kubernetes-apply.yaml)
  per namespace, never cluster-wide, and only where Consize may make changes.
- Neither needs access to Secrets or permission to change RBAC.
- [`kubernetes.discovery_auth`](docs/reference/kubernetes-access.md) can give
  discovery its own read-only identity.

Consize does not check that the identity you give it is no broader than this.

## 4. Secrets

- Keep credentials in your secret manager and inject them at runtime. The
  configuration file refers to API tokens by variable name; do not put values in
  the file or the repository.
- The database URL (`CONSIZE_DATABASE_URL` or `database_url`) carries a
  password. Outside a trusted local network, require verified TLS
  (`sslmode=verify-full`).
- Prefer short-lived Kubernetes credentials.
- Treat state files, database backups and audit exports as sensitive.

## 5. Plugins and supply chain

- Installed plugins are verified against a publisher key and digest, but they
  **are not sandboxed**. Install only plugins you trust. See
  [Plugin distribution](docs/reference/plugin-distribution.md#trust-model).
- Dependencies are pinned by `go.sum` and lockfiles, with Dependabot updates.
- CI runs secret, dependency, repository and CodeQL checks.
- **Planned**, with the first v0.3 images: image scanning, signing and an SBOM.

## 6. Network

- Without authentication the server listens only on loopback.
- Restrict `/api/health` at the proxy if callers should not see deployment
  details.
- With authentication it may listen elsewhere, over plain HTTP. Terminate TLS in
  a proxy in front of it, and restrict who can reach it.
- A request with a disallowed `Origin` header is refused. Requests without one
  are not, and the `Host` header is not checked.
- Consize ships no network policy. Restrict its egress to the Kubernetes API,
  Prometheus, the database and any plugin endpoints you configure.

## 7. Audit

Consize records policy, preflight, action and recovery events and can export
them; see the [audit subsystem](docs/engineering/audit-subsystem.md). The records
live in the same store Consize writes to. Whoever can write to that store can
alter them, and `consize storage audit-cleanup` deletes old ones. The integrity check finds
inconsistencies, not deliberate rewriting. **There is no log shipping**; export
the history to somewhere Consize cannot write if you need to rely on it.

## 8. Failing safe

The intended behavior is that doubt blocks a change: unavailable storage, an
unreadable cluster, or a failed or unknown mandatory preflight check stops a new
apply. An expired report is never relied on: the checks are repeated before the
write. A write whose outcome is unknown is compared with live state
before anything is retried. Report any path that applies without that evidence as
a vulnerability.

## 9. Before production use

- [ ] Authentication enabled, one token per person or system
- [ ] TLS proxy and network restrictions in place
- [ ] Write access bound only to the namespaces that need it, verified with
      `kubectl auth can-i`
- [ ] PostgreSQL over TLS, with backups protected
- [ ] Audit history exported off the host
- [ ] The limits in section 1 accepted by whoever owns the risk

## 10. Incident response

If you suspect compromise:

1. Remove the write `RoleBinding`s or revoke the Kubernetes credential.
2. Stop Consize, including any separate `consize worker`, and block access to it.
3. Rotate the API tokens and database credential.
4. Export the audit history and compare it with the Kubernetes API audit log, if
   your cluster keeps one.
5. Approved jobs are stored, and a restarted worker processes them immediately,
   usually before they can be cancelled. Restart with write access still removed,
   and restore it only after every job in `/api/jobs` is `verified`,
   `rolled_back`, `cancelled` or `manual_intervention`. Do not use `recover` on a
   job you did not intend.
