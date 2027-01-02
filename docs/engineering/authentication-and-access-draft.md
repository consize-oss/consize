# Authentication and access

**Status:** accepted design. The decisions are recorded in [ADR 0005](adr-0005-authentication-and-access.md) (CON-77). Text marked **Implemented** describes code on `main`. Everything else is **Proposed** and not built yet: the login, setup and invitation flows, MFA, SSO, invitations and approvals by a second person. Last checked against `main` on 2027-01-01.

## What is implemented

No. The screen that looks like a user profile is a placeholder. There is no login page, first-run setup page, user directory, invitation flow, password login, or browser session implementation.

The backend currently has a small bearer-token authorizer in `internal/auth`:

- Authentication is off unless the runtime configuration enables it. When it is off, requests are treated as a local administrator. The server only permits that mode on loopback addresses.
- When it is on, the server checks bearer tokens configured by environment-variable references. It does not create or manage human accounts.
- The server checks three roles: `viewer`, `operator`, and `admin`. These checks are enforced by the API, not just by hiding buttons.
- The UI does not yet send a login session or show the signed-in user and role.
- Today, `admin` automatically includes the lower `operator` and `viewer` access. Operators can run recommendation and evidence actions. Administrators also control discovery, resource writes, and recovery. There is no separate approver role or user-management permission today. An operator can submit an action in `approved` mode, and the same actor is recorded as requester and approver; there is no independent, two-person approval step yet.

Some existing reference pages and `SECURITY.md` describe password accounts, setup endpoints, and environment variables that are not present in the current implementation. The API reference also describes `/api/v1/auth/...`, while the running API routes currently use `/api`. Treat those passages as stale until the matching code exists (CON-84 corrects them).

| Area | Status | Ticket |
|---|---|---|
| Bearer-token authorizer with `viewer`, `operator` and `admin`, enforced by the API | Implemented | |
| Local administrator mode, permitted on loopback addresses only | Implemented | |
| Human accounts, identity store and migrations | Proposed | CON-79 |
| One-time setup token and first-administrator API | Proposed | CON-103 |
| Password sign-in, sessions, secure cookies and CSRF protection | Proposed | CON-93, CON-85 |
| TOTP and recovery codes | Implemented | CON-104 |
| Passkeys | Implemented | CON-114 |
| OIDC sign-in, account linking and group mapping | Proposed | CON-89, CON-96, CON-106 |
| Invitations (create, resend, cancel, accept with a password or through SSO) | Implemented | CON-116 |
| The user directory and access management | Proposed | CON-95 |
| Named, deny-by-default permissions on every request | Proposed | CON-86 |
| Different requester and approver for governed changes | Proposed | CON-28, CON-97 |
| Audited local recovery command | Implemented | CON-115 |
| Identity events in the audit history | Proposed | CON-87 |
| Rate limits on sign-in, setup, invitation, MFA and recovery | Proposed | CON-94 |
| Managed service credentials and separate read and write provider identities | Proposed | CON-98, CON-90 |
| Optional SMTP, email verification and password reset | Proposed | CON-88, CON-105 |

## The flow

The open-source MVP uses one account boundary per self-hosted Consize installation. The first release should support both local Consize accounts and single sign-on (SSO), alongside one-time first-admin setup, invitations, and server-enforced roles. A local user signs in with a username or email address and password. SSO uses OpenID Connect (OIDC); Keycloak is one supported identity provider. This follows the practical pattern used by tools such as Argo CD, which supports local accounts as well as an existing OIDC provider.

Consize keeps its own local account store for username/email-and-password sign-in. Keycloak is a separate identity provider that authenticates SSO users; it does not turn a Consize local account into a Keycloak account. “OIDC only” means OIDC is the only SSO protocol Consize supports in the MVP; local password login is still included. An organization that currently uses SAML or LDAP can connect that identity system to Keycloak, then connect Consize to Keycloak over OIDC. This gives Consize one consistent SSO integration to support.

### 1. Install Consize

1. The installer configures durable storage. Email sending is optional: Consize does not provide an email service, so an administrator can connect an SMTP provider later to enable verification, invitation, password-reset, and security emails. The trusted HTTPS address can be configured before users sign in and use SSO.
2. During installation, the installer creates a random, one-time setup token. The token expires after a short period and is shown only once to the person installing Consize. It is not written to application logs or committed to configuration files.
3. The installer does not need a public address or ingress before entering this token. They use `kubectl port-forward` from their own workstation to forward the Consize UI service to a local port, then open the local URL, such as `http://127.0.0.1:3030/setup`. The exact service and port should be printed by the install command and documented by the Helm chart. The forward binds only to `127.0.0.1`, not every network interface, and the installer closes it after setup.
4. If the operator already configured an HTTPS ingress, they can open the HTTPS URL instead. If neither local forwarding nor a trusted HTTPS route is available, setup waits until one is available; the token is not sent over a public plain-HTTP address.

### 2. Create the first administrator

1. The installer enters the setup token.
2. Consize verifies that the token is valid, unused, and unexpired.
3. The installer creates the first administrator account with a username, email address, and password. The account is a local Consize account, so first-admin setup does not depend on an identity provider, public ingress, or email service being ready. Creating the account consumes the setup token and opens the sign-in page. The administrator signs in, and Consize forces MFA enrolment before anything else is available. Setup runs over a port-forward at `http://127.0.0.1:3030`, and WebAuthn does not accept an IP address as a relying-party ID, so setup uses TOTP from an authenticator app. Passkeys become available on the configured HTTPS address, because a passkey registered on `localhost` would not work there.

   After MFA setup, Consize can show the administrator a set of backup recovery codes once. The administrator saves them in a password manager or prints them and stores them somewhere locked. A code is for one specific situation: the administrator knows their password but cannot use their passkey or authenticator app. They enter the password, then use one recovery code instead of the usual MFA check. The code works once and is then invalid. It does **not** replace a forgotten password. Consize stores only salted hashes, limits failed attempts, and never emails or logs these codes. If the codes may have been exposed, the administrator replaces the set. If the administrator has forgotten the password and also cannot use MFA or a recovery code, they follow the audited local operator recovery procedure.
4. Consize consumes the token in the same transaction that creates the account, then opens the sign-in page. The setup page and setup endpoint are permanently disabled once the first administrator exists.

There is no default username or password, no public self-registration, and no reusable setup link. If the first administrator loses access, recovery uses a deliberate local operator command with an audit record; it does not reopen public setup.

### Verify the email address and send security notices

When email sending is configured, Consize automatically sends a short-lived, one-use verification link to the first administrator’s address. The administrator clicks the link; Consize marks the address verified and takes them to the login page. The setup token proves access to the setup flow, but it does **not** prove control of the email address. OIDC identities can use the provider’s `email_verified` claim when Consize has validated it.

Without email sending configured, the account and local sign-in still work, but the address stays unverified and Consize cannot send invitations, email-based password resets, or security notices. The settings page should show that email is not connected and which email features are unavailable; Consize must not imply an email was sent. Once connected, Consize sends security notices for events such as a password reset or MFA recovery. These notices tell the administrator what happened; they do not prove identity or replace MFA.

If email sending is configured and the administrator has verified their address, they can request a short-lived, one-use password-reset link. The administrator chooses a new password, then must still pass their normal MFA check to sign in. Email alone cannot sign them in or remove MFA. If email is unavailable, or they have lost both the password and every MFA method and recovery code, they use the audited local operator recovery procedure.

### 3. Sign in

The login page offers local sign-in and, when configured, an SSO button. For local sign-in, the user enters their username or email address and password. Consize verifies the password and creates a server-side session. The browser receives only a secure, HTTP-only cookie; it does not store a session token in browser storage. The session expires, can be revoked, and is protected against cross-site request forgery.

OIDC uses the Authorization Code flow with PKCE. In plain terms, Consize sends the browser to the organization’s identity provider to sign in, receives a short-lived one-time code back, and exchanges that code directly with the provider. The browser does not receive the provider’s access token.

The flow should work like this:

1. An instance administrator registers Consize with the identity provider and configures the issuer URL, client ID, callback URL, and client secret (stored as a secret, not ordinary settings). The callback must exactly match the registered address. Keycloak can be the provider; Consize uses its OIDC endpoints. Configure a stable HTTPS ingress first; the local setup port-forward is for first-admin setup and is not the production OIDC callback.
2. The user chooses **Sign in with [provider]**. The Consize server creates a one-time `state`, `nonce`, and PKCE verifier, keeps them for this sign-in attempt, and redirects the browser to the provider over HTTPS. PKCE binds the returned code to this particular attempt.
3. The provider authenticates the person and applies its own MFA rules. It redirects the browser to Consize’s exact callback URL with a short-lived authorization code.
4. Consize checks that the callback’s `state` matches the one it created. The server exchanges the code directly with the provider using the saved PKCE verifier and client credentials.
5. Consize validates the signed identity token: trusted issuer, signature, audience/client ID, expiry, and the same `nonce` it sent. If any check fails, sign-in stops. The provider’s email, display name, or role text alone is not proof of identity.
6. Consize identifies the SSO account by the provider plus its stable subject ID (`issuer` + `sub`), not by email alone. It must not silently link an SSO identity to an existing local account just because the email strings match. Account linking requires an explicit, authenticated flow. Consize maps only explicitly configured, verified provider groups to Consize roles and scopes. Unknown or unmapped groups get no privilege; a configured safe default can be Viewer, but never administrator. If the identity is not invited or allowed by the configured access rule, sign-in is denied.
7. Consize creates its own server-side session and secure HTTP-only cookie. API requests use that session, and the server checks Consize permissions on each request. The browser never chooses or sends its own trusted role.

For the MVP, an administrator can configure one OIDC provider per installation. Group-to-role mapping must be explicit and visible in Settings. Local sign-in and SSO are separate, deliberate choices on the login page; an SSO outage must never automatically turn an SSO attempt into a local session. The local first-admin account remains available as an explicitly chosen recovery route, protected by MFA and audit logging. An administrator can disable local sign-in only after an administrator has signed in successfully through SSO. The audited local operator recovery procedure always remains, so an identity provider outage cannot lock out the installation. When a person is removed from the identity provider, Consize should revoke or expire their sessions and remove their mapped access; until SCIM or another deprovisioning feed exists, this needs a documented admin action and short, bounded session lifetime.

### 4. Connect infrastructure and run discovery

After the first administrator signs in, Consize should guide them through connecting their metrics source and the infrastructure they want to observe. The first connection should use read-only credentials wherever possible. The administrator reviews the selected account, cluster, and namespace scope before starting discovery.

### Human permissions and provider permissions are separate

A Consize role answers: **what may this person ask Consize to do?** AWS IAM, Kubernetes RBAC, or a database account answers: **what may Consize’s running service actually do to that provider?** These are two different permission checks. Changing a person from Viewer to Operator changes only the first one. It does not edit an AWS policy, Kubernetes RoleBinding, database grant, or provider credential.

When Consize makes a provider request, it normally uses the service identity configured for that integration: for example, an AWS role attached to the Consize workload, a Kubernetes ServiceAccount, or a scoped database account. The API must first check the signed-in person’s Consize permission. Consize then checks its policy and required approval. Finally, the provider checks whether Consize’s service identity may perform that exact operation on that resource. The action succeeds only if every required check allows it. A denial at any layer stops the action and is recorded; it must not trigger a broader-privilege fallback.

| Connection | What Consize’s service identity can do | What that means for a Consize user |
|---|---|---|
| **AWS** | Start with read-only discovery and metrics permissions. If Consize later needs to change a supported resource, configure a separate write-capable role with only the exact API actions and resource ARNs required. | A Viewer cannot gain write access by changing a browser field or URL. An Operator can request a change only if Consize policy and approval allow it, and AWS still accepts the request only if the configured Consize role is allowed to change that specific resource. |
| **Kubernetes** | Start with a read-only ServiceAccount. If direct changes are enabled, use a separate writer identity limited to explicitly enabled namespaces and required resource verbs. It should not read Secrets or administer RBAC. | An Operator cannot change a Deployment just because they have the Operator role. The server must authorize the action, policy and approval must pass, and Kubernetes RBAC must allow the Consize writer identity to patch that Deployment in that namespace. |
| **Database or warehouse** | Use a separate, narrowly scoped account. Grant read access only to the required metrics or metadata. Grant write access only if a supported action needs it, and only to its target objects. | A Consize role cannot expand SQL grants. The user’s requested operation must pass Consize authorization and policy, then the database must accept the service account’s statement under its own grants. |

This also means Consize does not control what a person can do directly in their own AWS console, Kubernetes account, or database client. Those systems must enforce their own access policies too. Consize controls actions that pass through Consize; it is not a replacement for cloud IAM or cluster RBAC. A Consize administrator may configure provider connections, but that does not make the administrator’s browser a provider credential or bypass the provider’s permission checks.

For example, an Operator requests a workload change. Consize checks the Operator’s server-side permission, the policy for that environment, and the required approval. If those checks pass, the backend asks Kubernetes to patch the Deployment using Consize’s configured writer identity. Kubernetes still rejects the request if that identity has no patch permission in the target namespace. The Operator never receives or chooses the ServiceAccount credential, and changing the request to name `production` does not grant production scope. If Consize has only a read-only identity, the change cannot run at all.

### 5. Invite another person

1. An administrator opens **Settings → Users** and selects **Invite user**.
2. The administrator enters an email, chooses the lowest role that fits the person’s work, and selects the access scope if the installation supports more than one.
3. If email sending is configured, Consize emails a one-use invitation link that expires after 24 hours. The administrator can cancel or resend it. If email is not configured, Consize clearly disables email invitations and can offer a one-time link for the administrator to copy and deliver through a secure channel. A link delivered by hand does not prove control of the email address, so the account is created but its address stays unverified.
4. The invited person opens the link and verifies the address. A local user sets a Consize password; an SSO user signs in through the configured identity provider and Consize links the identity only through the verified invitation flow. They enroll MFA if their assigned role requires it. The invitation is consumed.
5. The person signs in and sees only the pages and actions their role allows.

Invitations never contain a password. A person cannot choose or increase their own role. An inviter cannot grant a role higher than their own access-management authority. Consize must prevent removal or demotion of the last instance administrator.

## Roles and boundaries

These are the decided MVP roles. Only `viewer`, `operator` and `admin` exist in code today, and the permissions below are proposed. They are enforced as named permissions on every API request. “Administrator” must not automatically mean “may change production infrastructure.”

| Role | Can do | Cannot do |
|---|---|---|
| **Viewer** | Read resources, recommendations, evidence, job status, policies, and audit history in the allowed scope. | Start infrastructure changes, change settings, invite users, edit policies, or manage credentials. |
| **Operator** | Run approved discovery and evidence tasks; review recommendations; request or execute changes when policy and approval requirements are satisfied. | Invite users, change identity settings, edit policy rules, or change integration credentials. |
| **Action approver permission** | Approve or reject a proposed infrastructure change and see its plan and evidence. An instance administrator can have this permission. | Change the proposed action, edit the policy that governs it, or approve a request they submitted. |
| **Policy manager** | Create and edit policies, thresholds, and policy scope; review policy-change history. | Apply infrastructure changes, approve their own policy changes, invite users, or manage identity and secret settings. |
| **Instance administrator** | Manage users, invitations, roles, sessions, authentication settings, integrations, plugins, and instance-wide configuration. This role holds the action-approval permission, so an administrator can approve requests made by operators. | Change infrastructure solely because they administer the Consize instance, or approve an action request they submitted themselves. |

The MVP has **Viewer, Operator and Instance administrator**, with action approval as a separate permission held by instance administrators. Operators request changes and administrators approve them, with no separate approver role. Policy manager is not a separate role in the MVP: policy editing stays with Instance administrator until policy editing is a real workflow, and the split is deferred (CON-119).

Policy decides which changes need a second person. The shipped default policy requires one for production. Whenever approval is required, the requester and approver must be different people. If only one administrator is available, the action stays pending until another authorized person is available, and the first administrator must not approve their own request.

When approvals are required, the person who requested a change must not approve that same change. The backend must check the requester, approver, current policy, resource scope, and approval state again when execution begins. A visual badge or hidden button is not an authorization check.

## Scope: what access applies to

For the MVP, one Consize installation is one security boundary and roles are instance-wide. The environment and infrastructure selectors in the UI are filters; they are not access controls unless the backend checks them for every read and write.

Environment and resource scopes are deferred (CON-118). The intended future hierarchy is:

1. **Instance** — authentication, global integrations, plugin availability, and instance-wide settings.
2. **Environment or infrastructure scope** — a named set such as production, staging, a cloud account, or a Kubernetes cluster.
3. **Resource** — an individual workload or database when finer access is needed.

Users and roles can later be assigned to one or more scopes. A user assigned to staging must not gain production access by changing a URL, filter, or request body. Until the backend implements scope checks, roles are instance-wide.

## Lifetimes and limits

These defaults were accepted in CON-77. CON-79 and the tickets that follow it use them.

| Setting | Default |
|---|---|
| Setup token lifetime | 60 minutes |
| Invitation lifetime | 24 hours |
| Email verification link | 60 minutes |
| Password-reset link | 30 minutes |
| Session idle expiry | 1 hour |
| Session absolute expiry | 12 hours |
| Recent-authentication window for sensitive changes | 10 minutes |
| Password length | 15 characters minimum, at least 128 accepted |
| Recovery codes | 10 per set |

## Security rules required before production use

- Use a slow password hash such as Argon2id, not plain text or a fast general-purpose hash.
- Require MFA for administrators and approvers at minimum; prefer the identity provider’s MFA when using OIDC. Provide audited recovery codes or an operator recovery process.
- Use secure, HTTP-only session cookies, short-lived sessions, idle and absolute expiry, session revocation, CSRF protection, and TLS.
- Rate-limit sign-in, setup-token, invitation, and recovery attempts. Do not reveal whether an email address already has an account on public-facing forms.
- Store only a hash of setup and invitation tokens. Make them random, single-use, expiring, and revocable.
- Check permissions on the server for every request and deny by default. Record sign-ins, role changes, invitation events, approvals, and privileged actions in the audit history.
- Keep human accounts separate from service credentials used by integrations. Give service credentials narrow permissions, expiry, rotation, and no browser login.

These recommendations follow OWASP guidance on password storage, sessions, MFA, and deny-by-default authorization.

## Terms

- **Authentication** answers “who is signing in?” **Authorization** answers “what may this person do?” A person can sign in successfully and still be denied an action.
- **OIDC** (OpenID Connect) lets Consize use an existing sign-in service such as an organization’s identity provider. It does not decide Consize permissions by itself; Consize still maps verified users or groups to roles.
- An OIDC **authorization code** is a short-lived, one-use value returned through the browser. Consize exchanges it directly with the identity provider; it is not the user’s session or provider password.
- **PKCE** adds a one-time secret to the sign-in attempt so a stolen authorization code cannot be exchanged by someone else. `state` ties the return visit to the sign-in attempt Consize started. `nonce` ties the signed identity token to that same attempt.
- The token’s **issuer** says which identity provider created it; its **audience** says which application it was meant for. Consize checks both, along with signature and expiry, before accepting the identity.
- **MFA** (multi-factor authentication) asks for another proof in addition to a password, such as an authenticator-app code or passkey.
- A **session cookie** is a browser-managed reference to a signed-in session. It should be unreadable to page scripts and sent only over HTTPS.
- A **scope** is the set of Consize resources that an identity can see or change. A UI filter is not a scope unless the server enforces it.
- **RBAC** (role-based access control) means the server checks a person’s assigned role before allowing an action.

## Decisions

Recorded in [ADR 0005](adr-0005-authentication-and-access.md), with reasons, consequences and rejected alternatives.

1. OIDC is the only SSO protocol. Local password sign-in stays. SAML and LDAP connect through an identity provider such as Keycloak.
2. Administrators can disable local sign-in only after a successful SSO administrator sign-in, and the local operator recovery path stays.
3. Policy decides whether a change needs a second person. The shipped default requires one for production.
4. One installation is the only MVP scope. Roles are instance-wide, and environment and resource scopes are deferred.
5. Policy manager is not a separate role in the MVP.

## Research notes

- **Grafana** separates server-wide administration from organization roles, supports user invitations, and distinguishes read, edit, and admin responsibilities. This is a useful model for keeping Consize instance administration separate from operations. [Grafana roles and permissions](https://grafana.com/docs/grafana/latest/administration/roles-and-permissions/), [Grafana server user management](https://grafana.com/docs/grafana/latest/administration/user-management/server-user-management/)
- **Argo CD** starts with a built-in administrator, recommends using that account only for initial setup, and then using local accounts or SSO. It maps external identities and groups to local roles. [Argo CD user management](https://argo-cd.readthedocs.io/en/stable/operator-manual/user-management/), [Argo CD RBAC](https://argo-cd.readthedocs.io/en/stable/operator-manual/rbac/)
- **Keycloak** is an identity and access management server that can authenticate users and provide OIDC to applications such as Consize. Consize should integrate with Keycloak as an OIDC client; Consize local accounts remain separate. [Keycloak documentation](https://www.keycloak.org/documentation)
- **GitLab** applies roles at group and project levels, supports invitations with expiry, and prevents lower-level membership from removing inherited higher-level access. This is a useful reference for a later Consize scope hierarchy. [GitLab roles and permissions](https://docs.gitlab.com/user/permissions/), [GitLab group invitations](https://docs.gitlab.com/user/group/)
- **OIDC/OAuth standards** define the redirect-and-code exchange flow and the checks Consize must make before trusting an identity token. Current guidance recommends PKCE for binding a code to the sign-in attempt. [OpenID Connect Core](https://openid.net/specs/openid-connect-core-1_0.html), [OAuth 2.0 Security Best Current Practice (RFC 9700)](https://www.rfc-editor.org/rfc/rfc9700.html)
- **OWASP** recommends strong password hashing, protected session cookies, MFA for privileged users, least privilege, deny-by-default behavior, and checking permissions on each request. [Password storage](https://cheatsheetseries.owasp.org/cheatsheets/Password_Storage_Cheat_Sheet.html), [Session management](https://cheatsheetseries.owasp.org/cheatsheets/Session_Management_Cheat_Sheet.html), [MFA](https://cheatsheetseries.owasp.org/cheatsheets/Multifactor_Authentication_Cheat_Sheet.html), [Authorization](https://cheatsheetseries.owasp.org/cheatsheets/Authorization_Cheat_Sheet.html)
- **Recovery codes** are secrets and need similar protection: NIST says saved codes should be stored offline by the user and hashed by the service; OWASP recommends single-use codes, secure storage, and per-account rate limits. [NIST account recovery](https://pages.nist.gov/800-63-4/sp800-63b.html), [OWASP MFA](https://cheatsheetseries.owasp.org/cheatsheets/Multifactor_Authentication_Cheat_Sheet.html)
- **Email** can verify an address and deliver security notices, but it should not replace MFA. NIST does not accept email as an out-of-band authentication factor. [NIST SP 800-63B](https://pages.nist.gov/800-63-4/sp800-63b.html), [OWASP email verification](https://cheatsheetseries.owasp.org/cheatsheets/Email_Validation_and_Verification_Cheat_Sheet.html)
- **Self-hosted email setup** varies by product, but the reviewed tools do not bundle a mail service: Grafana documents SMTP as a separately configured feature with sending disabled by default, and Gitea's mailer is disabled by default. Keycloak asks the administrator to provide SMTP settings when they want Keycloak to send verification and password-reset emails. This supports making Consize email optional and clearly showing which features need it. [Grafana SMTP](https://grafana.com/docs/grafana/latest/setup-grafana/configure-grafana/configure-smtp/), [Gitea email setup](https://docs.gitea.com/1.23/administration/email-setup/), [Keycloak email settings](https://www.keycloak.org/docs/latest/server_admin/index.html#_email)
