# ADR 0005: Authentication and access

## Status

Accepted for CON-77 on 2027-01-01. Decision owner: Raphael Adesegun.

This record settles the open decisions in the [authentication and access design](authentication-and-access-draft.md). The design says which parts are implemented and which are proposed. Nothing in this record is implemented yet.

## Decisions

### 1. OIDC is the only SSO protocol

**Answer.** Consize supports OpenID Connect for SSO. Local password sign-in is still included. An organization that uses SAML or LDAP connects that system to an identity provider such as Keycloak, and Consize connects to the provider over OIDC.

**Reason.** One protocol means one integration to build, test and secure. OIDC is the protocol Keycloak and most hosted providers expose.

**Consequences.** There is no SAML or LDAP code path in Consize. Organizations without an identity provider that speaks OIDC must run a broker. The SSO guide (CON-125) documents this.

**Rejected.** Native SAML and LDAP support. Each adds a separate trust surface and test matrix for the MVP.

### 2. Local sign-in can be disabled after SSO is verified

**Answer.** An administrator can disable local sign-in only after an administrator has signed in successfully through SSO. The audited local operator recovery procedure always remains available.

**Reason.** Disabling local sign-in before SSO works would lock everyone out. Keeping the operator recovery path means an identity provider outage cannot lock out the installation.

**Consequences.** The setting needs a server-side check for a prior successful SSO administrator sign-in. The recovery command (CON-115) must work with local sign-in disabled.

**Rejected.** Never allowing local sign-in to be disabled, which leaves a password login on instances that want SSO only. Allowing it with no precondition, which risks lockout.

### 3. Policy decides whether a change needs a second person

**Answer.** Policy decides. The shipped default policy requires a different approver for production changes.

**Reason.** Small or non-production installations should not be forced into two-person approval, and production should be safe without configuration.

**Consequences.** Whenever approval is required, the requester and approver must be different people, and the backend checks this again when execution starts. If only one administrator exists, the action stays pending. CON-97 implements the rule.

**Rejected.** Requiring a second person for every change, which makes a one-person installation unusable. Leaving production approval to policy with no default, which is unsafe until someone writes a policy.

### 4. One installation is the only MVP scope

**Answer.** One installation is one security boundary. Roles are instance-wide. Environment and resource-level scopes are deferred (CON-118).

**Reason.** The backend does not check scopes today. A UI filter is not an access control.

**Consequences.** The environment and infrastructure selectors stay filters. A user with a role has it everywhere in the installation.

**Rejected.** Shipping scope fields before the backend enforces them, which would look like access control without being one.

### 5. Policy manager is not a separate role in the MVP

**Answer.** Policy editing stays with Instance administrator until policy editing is a real workflow. The split is deferred (CON-119).

**Reason.** There is no policy-editing workflow to protect yet. A role with no workflow is a permission to get wrong.

**Consequences.** The MVP roles are Viewer, Operator and Instance administrator. Action approval is a separate permission held by instance administrators.

**Rejected.** Adding the role now. It can be added later without changing the permission model, because checks are by named permission.

## Conflicts resolved

### Approval model

CON-28 described a single-owner review model and put separation of duties out of scope. The authentication milestone requires a different requester and approver. **The milestone wins.** Consistent with the earlier decision that the authentication design takes precedence where older tickets conflict. CON-28 is updated to match.

### Passkeys during setup

First setup runs over a port-forward at `http://127.0.0.1:3030`. WebAuthn does not accept an IP address as a relying-party ID, and a passkey registered on `localhost` does not work on the later HTTPS hostname. **Setup uses TOTP. Passkeys become available on the configured HTTPS address.**

### Order of MFA enrolment

The draft described enrolment both before and after the sign-in page opens. **Creating the account consumes the setup token, the person signs in, and MFA enrolment is forced before anything else is available.**

### Copied invitation links

A link delivered by hand does not prove control of the email address. **The account is created, but its address stays unverified.**

## Values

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

Only the invitation lifetime came from the original draft. The rest were proposed in CON-77 and accepted as written.

## Consequences

- CON-79 and the tickets behind it can start. They use the values above.
- A change to any answer here changes the tickets that assume it. Update those tickets in the same change.
- A Consize role never grants provider permissions. AWS IAM, Kubernetes RBAC and database grants are a separate boundary, described in the design.
