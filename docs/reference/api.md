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
off, every request is treated as an administrator named `local-operator`, and the
server refuses to listen on anything but a loopback address.

When it is on, send a static bearer token:

```sh
curl -H "Authorization: Bearer $TOKEN" http://127.0.0.1:8080/api/jobs
```

See [Authentication](configuration.md#authentication) for how tokens are
configured and the current limits. There is no sign-in route, session, cookie,
user account or OIDC support, and the bundled UI does not send a token.

A missing or unknown token gets `401`; a role that is too low gets `403`. Roles
are ranked `viewer` < `operator` < `admin`, and a higher role can do everything a
lower one can.

The server does not terminate TLS and does not rate limit. Put a TLS-terminating
proxy in front of any listener that leaves the machine. Browser requests are
accepted only from allowed origins (`allowed_origins`; by default the local UI
ports). A request without an `Origin` header is accepted and `Host` is not
checked, so enable authentication even on loopback.

## Health and overview

| Method | Route | Role | Purpose |
| --- | --- | --- | --- |
| GET | `/api/health` | public | Health, plugin and storage diagnostics |
| GET | `/api/dashboard` | viewer | Summary for the UI |
| GET | `/api/plugins` | viewer | Installed plugins and their health |

## Resources, discovery and evidence

| Method | Route | Role | Purpose |
| --- | --- | --- | --- |
| GET | `/api/resources` | viewer | List registered resources |
| POST | `/api/resources` | admin | Register a resource |
| GET | `/api/resources/inventory` | viewer | Paged inventory |
| GET | `/api/discovery/runs` | admin | Discovery run history |
| POST | `/api/discovery/runs` | admin | Queue a rescan |
| POST | `/api/discovery` | admin | Run discovery |
| GET | `/api/evidence/collections` | operator | Evidence collection tasks |
| POST | `/api/evidence/collections` | operator | Queue evidence collection |
| GET | `/api/evidence/quality` | operator | Evidence quality assessment |

## Recommendations and safety

| Method | Route | Role | Purpose |
| --- | --- | --- | --- |
| GET | `/api/recommendations` | viewer | List recommendations |
| POST | `/api/recommendations/generate` | operator | Generate recommendations |
| GET | `/api/recommendations/{recommendation_id}` | viewer | One recommendation |
| POST | `/api/recommendations/{recommendation_id}/accept` | operator | Accept a recommendation |
| POST | `/api/recommendations/{recommendation_id}/reject` | operator | Reject a recommendation |
| POST | `/api/recommendations/{recommendation_id}/regenerate` | operator | Replace it from current evidence |
| GET | `/api/evaluation-runs` | viewer | Evaluation run history |
| POST | `/api/evaluation-runs` | operator | Start an evaluation run |
| GET | `/api/evaluation-runs/{run_id}` | viewer | One evaluation run |
| GET | `/api/recommendations/{recommendation_id}/safety` | viewer | Policy and preflight state |
| POST | `/api/recommendations/{recommendation_id}/evaluate` | operator | Evaluate policy |
| POST | `/api/recommendations/{recommendation_id}/preflight` | operator | Start a preflight |
| GET | `/api/recommendations/{recommendation_id}/preflights` | viewer | Preflight history |
| GET | `/api/preflights/{preflight_id}` | viewer | One preflight |
| POST | `/api/preflights/{preflight_id}/cancel` | operator | Cancel a preflight |
| GET | `/api/policies` | viewer | Active policies |
| GET | `/api/policies/{policy_id}` | viewer | One policy |
| POST | `/api/policies/validate` | admin | Validate a policy file |
| POST | `/api/policies/reload` | admin | Reload policies |

## Actions

| Method | Route | Role | Purpose |
| --- | --- | --- | --- |
| POST | `/api/recommendations/{recommendation_id}/plan` | operator | Plan without changing anything |
| POST | `/api/recommendations/{recommendation_id}/execute` | operator | Request a change |
| POST | `/api/recommendations/{recommendation_id}/cancel` | operator | Cancel a job that has not been dispatched |
| POST | `/api/recommendations/{recommendation_id}/reconcile` | operator | Compare a job with live state |
| POST | `/api/recommendations/{recommendation_id}/recover` | admin | Retry restoring the captured previous state |
| GET | `/api/actions` | viewer | Action attempts |
| GET | `/api/action-records` | viewer | Durable action records |
| GET | `/api/jobs` | viewer | Worker jobs |

On the `cancel`, `reconcile` and `recover` routes the identifier in the path is the
job ID.

The person who calls `execute` is recorded as both requester and approver.
**Consize does not yet require a second person to approve a change.**

## Verification

| Method | Route | Role | Purpose |
| --- | --- | --- | --- |
| GET | `/api/verifications` | viewer | Verification state of each job |
| GET | `/api/verifications/{job_id}` | viewer | Rules, baseline, checks and commands of one job |
| GET | `/api/verifications/{job_id}/attempts` | viewer | Observation history |
| GET | `/api/verifications/outcomes` | viewer | Completed change counts by scope and time |
| GET | `/api/verifications/health` | viewer | Verifier state and backlog |

See the [Verification API](verification-api.md).

## Audit

| Method | Route | Role | Purpose |
| --- | --- | --- | --- |
| GET | `/api/audit` | viewer | Query audit events |
| GET | `/api/audit/export` | viewer | Export as NDJSON |
| GET | `/api/audit/health` | viewer | Audit persistence health |
| GET | `/api/audit/integrity` | viewer | Consistency checks |

## Next steps

* [Configuration](configuration.md)
* [Policy and preflight API](safety-api.md)
