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
| `403` | `permission_denied` | The caller lacks the permission named in `error` |

A `403` changes nothing and is recorded in the audit history as `access.denied`.
